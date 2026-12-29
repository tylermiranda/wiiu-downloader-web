package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/tylermiranda/wiiu-downloader-web/internal/ftpworker"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	dataDir := envOr("DATA_DIR", "/data")
	downloadsDir := envOr("DOWNLOADS_DIR", "/downloads")
	serverName := envOr("SERVER_NAME", "Server")

	dbPath := filepath.Join(dataDir, "wiiu-downloader.db")
	st, err := store.Open(dbPath)
	if err != nil {
		log.Fatalf("[wiiu-ftp-worker] open store %s: %v", dbPath, err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Printf("[wiiu-ftp-worker] started (db=%s downloads=%s server=%s)", dbPath, downloadsDir, serverName)
	w := ftpworker.New(st, downloadsDir)
	w.SetServerName(serverName)
	if err := w.Run(ctx); err != nil {
		log.Fatalf("[wiiu-ftp-worker] exited with error: %v", err)
	}
	log.Printf("[wiiu-ftp-worker] stopped cleanly")
}
