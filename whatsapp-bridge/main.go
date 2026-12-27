package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mdp/qrterminal"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// buildCommit is injected at build time via -ldflags "-X main.buildCommit=...".
var buildCommit = "dev"

var storeDir = "store"

func waitForShutdown(srv *http.Server) {
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)
	<-exitChan
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

func main() {
	if v := os.Getenv("WHATSAPP_STORE_DIR"); v != "" {
		storeDir = v
	}
	port := 8080
	if v := os.Getenv("WHATSAPP_PORT"); v != "" {
		if p, err := fmt.Sscanf(v, "%d", &port); p != 1 || err != nil || port < 0 {
			port = 8080
		}
	}

	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	if os.Getenv("WHATSAPP_OFFLINE") == "1" || strings.EqualFold(os.Getenv("WHATSAPP_OFFLINE"), "true") {
		messageStore, err := NewMessageStore()
		if err != nil {
			logger.Errorf("Failed to initialize message store: %v", err)
			os.Exit(1)
		}
		defer messageStore.Close()

		srv, ln, err := startRESTServer(nil, messageStore, port)
		if err != nil {
			logger.Errorf("Failed to start REST API server: %v", err)
			os.Exit(1)
		}

		fmt.Printf("Offline REST server is running on http://%s. Press Ctrl+C to exit.\n", ln.Addr().String())
		waitForShutdown(srv)
		return
	}

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	container, err := openWhatsAppSessionStore(context.Background(), storeDir, dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	client.EmitAppStateEventsOnFullSync = true
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.AppState:
			if len(v.Index) >= 2 && v.Index[0] == "lock" {
				chatJID := v.Index[1]
				action := v.GetLockChatAction()
				if action != nil {
					locked := action.GetLocked()
					resolvedJID := chatJID
					parsedJID, err := types.ParseJID(chatJID)
					if err == nil {
						resolvedJID = resolveToPN(client, parsedJID).String()
					}
					logger.Infof("Chat %s (resolved: %s) lock status changed to: %v", chatJID, resolvedJID, locked)
					if err := messageStore.SetChatLocked(resolvedJID, locked); err != nil {
						logger.Warnf("Failed to update lock status for %s: %v", resolvedJID, err)
					}
					if resolvedJID != chatJID {
						if err := messageStore.SetChatLocked(chatJID, locked); err != nil {
							logger.Warnf("Failed to update lock status for %s: %v", chatJID, err)
						}
					}
				}
			}

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
			if client.IsLoggedIn() || (client.Store != nil && client.Store.ID != nil) {
				if err := removePairingQR(storeDir); err != nil {
					logger.Warnf("Failed to remove pairing QR file: %v", err)
				}
			}
			// Migrate any @lid JIDs from previous syncs to @s.whatsapp.net
			go migrateLidJIDs(client, messageStore, logger)
			// Request history sync to backfill chats with few stored messages
			go requestHistorySync(client, messageStore)
			go syncContactNames(client, messageStore, logger)
			// Fetch app state to get current lock status for all chats
			go func() {
				time.Sleep(3 * time.Second)
				logger.Infof("Fetching app state for lock status...")
				err := client.FetchAppState(context.Background(), appstate.WAPatchRegularLow, true, false)
				if err != nil {
					logger.Warnf("Failed to fetch app state for lock status: %v", err)
				} else {
					logger.Infof("App state fetch complete")
				}
			}()

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone; ensure last-qr.txt is removed once pairing finishes or exits.
		if consumePairingQR(
			storeDir,
			qrChan,
			func(code string) {
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(code, qrterminal.L, os.Stdout)
			},
			func(op string, err error) {
				logger.Warnf("Failed to %s pairing QR file: %v", op, err)
			},
		) {
			connected <- true
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			_ = removePairingQR(storeDir)
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, remove any stale pairing QR and connect
		if err := removePairingQR(storeDir); err != nil {
			logger.Warnf("Failed to remove stale pairing QR file: %v", err)
		}
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// Start REST API server. In production (non-offline) mode, keep WhatsApp
	// event ingestion running even if the REST listener fails to bind.
	srv, _, err := startRESTServer(client, messageStore, port)
	if err != nil {
		logger.Errorf("Failed to start REST API server on 127.0.0.1:%d (WhatsApp ingestion will continue): %v", port, err)
	}

	if srv != nil {
		fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")
	} else {
		fmt.Println("WhatsApp client is running without REST server. Press Ctrl+C to disconnect and exit.")
	}

	waitForShutdown(srv)
	fmt.Println("Disconnecting...")
	client.Disconnect()
}
