#!/bin/bash
set -e
BRIDGE=/Users/temp/Documents/ClaudeCode/WhatsApp/whatsapp-mcp/whatsapp-bridge
LOG=$BRIDGE/store/keepup.log
mkdir -p "$BRIDGE/store"
ts() { date '+%Y-%m-%d %H:%M:%S'; }
up() { curl -fsS -m 2 "http://127.0.0.1:$1/api/status" | grep -q '"ok":true'; }

if ! up 8080; then
  echo "$(ts) SG down, starting" >> "$LOG"
  pkill -f 'WHATSAPP_PORT=8080' 2>/dev/null || true
  /usr/bin/nohup "$BRIDGE/start-sg.sh" >> "$BRIDGE/store/sg-bridge.log" 2>&1 &
fi
if ! up 8081; then
  echo "$(ts) India down, starting" >> "$LOG"
  pkill -f 'WHATSAPP_PORT=8081' 2>/dev/null || true
  /usr/bin/nohup "$BRIDGE/start-india.sh" >> "$BRIDGE/store-india/india-bridge.log" 2>&1 &
fi
if up 8080 && up 8081; then
  echo "$(ts) both ok" >> "$LOG"
fi
