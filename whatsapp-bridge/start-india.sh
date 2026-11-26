#!/bin/bash
cd /Users/temp/Documents/ClaudeCode/WhatsApp/whatsapp-mcp/whatsapp-bridge
export WHATSAPP_STORE_DIR=store-india
export WHATSAPP_PORT=8081
exec ./whatsapp-client
