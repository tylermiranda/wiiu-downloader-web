package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/tylermiranda/wiiu-downloader-web/internal/catalog"
	"github.com/tylermiranda/wiiu-downloader-web/internal/downloader"
	"github.com/tylermiranda/wiiu-downloader-web/internal/push"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
	"github.com/tylermiranda/wiiu-downloader-web/internal/web"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	addr := envOr("LISTEN_ADDR", ":8840")
	dataDir := envOr("DATA_DIR", "/data")
	downloadsDir := envOr("DOWNLOADS_DIR", "/downloads")
	runtimeCfg := web.RuntimeConfig{
		ServerName:           envOr("SERVER_NAME", "Server"),
		PublicHTTPSURL:       os.Getenv("PUBLIC_HTTPS_URL"),
		DownloadsDisplayPath: envOr("DOWNLOADS_DISPLAY_PATH", "/downloads/wup"),
		DefaultCallbackURL:   os.Getenv("CALLBACK_URL"),
		Version:              envOr("APP_VERSION", "1.1.1"),
	}

	dbPath := filepath.Join(dataDir, "wiiu-downloader.db")
	st, err := store.Open(dbPath)
	if err != nil {
		log.Fatalf("[wiiu-web] open store %s: %v", dbPath, err)
	}
	defer st.Close()

	cat, err := catalog.New(dataDir)
	if err != nil {
		log.Fatalf("[wiiu-web] load catalog: %v", err)
	}
	count, src, _ := cat.Meta()
	log.Printf("[wiiu-web] catalog ready: %d titles (source=%s)", count, src)

	pushSvc, err := push.NewService(st)
	if err != nil {
		log.Fatalf("[wiiu-web] init push service: %v", err)
	}

	var srv *web.Server
	mgr := downloader.NewManager(st, cat, downloadsDir, func() {
		if srv != nil {
			srv.BroadcastNow()
		}
	})
	mgr.SetServerName(runtimeCfg.ServerName)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := mgr.Start(ctx); err != nil {
		log.Fatalf("[wiiu-web] start download manager: %v", err)
	}
	pushSvc.Start(ctx)

	srv = web.NewServer(st, cat, mgr, pushSvc, dataDir, downloadsDir, runtimeCfg)
	srv.StartBroadcaster(ctx)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	go func() {
		log.Printf("[wiiu-web] listening on %s (data=%s downloads=%s)", addr, dataDir, downloadsDir)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[wiiu-web] http listen: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("[wiiu-web] shutting down gracefully...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutCtx)
}
