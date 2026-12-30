package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/tylermiranda/wiiu-downloader-web/internal/catalog"
	"github.com/tylermiranda/wiiu-downloader-web/internal/downloader"
	"github.com/tylermiranda/wiiu-downloader-web/internal/naming"
	"github.com/tylermiranda/wiiu-downloader-web/internal/push"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
	webassets "github.com/tylermiranda/wiiu-downloader-web/web"
)

var validGameTDBIDRe = regexp.MustCompile(`^[A-Za-z0-9]{4,8}$`)

// RuntimeConfig holds non-secret deployment display settings loaded from environment variables.
type RuntimeConfig struct {
	ServerName           string `json:"server_name"`
	PublicHTTPSURL       string `json:"public_https_url,omitempty"`
	DownloadsDisplayPath string `json:"downloads_display_path"`
	DefaultCallbackURL   string `json:"default_callback_url,omitempty"`
	Version              string `json:"version"`
}

type Server struct {
	store        *store.Store
	catalog      *catalog.Catalog
	manager      *downloader.Manager
	pushSvc      *push.Service
	dataDir      string
	downloadsDir string
	runtimeCfg   RuntimeConfig
	coverClient  *http.Client
	mux          *http.ServeMux

	sseMu      sync.Mutex
	sseClients map[chan []byte]struct{}
}

type LiveState struct {
	Queue             []store.DownloadJob `json:"queue"`
	Library           []store.LibraryItem `json:"library"`
	FTPJobs           []store.FTPJob      `json:"ftp_jobs"`
	Worker            store.WorkerState   `json:"worker"`
	InstalledTitleIDs []string            `json:"installed_title_ids"`
	Paused            bool                `json:"paused"`
	CatalogCount      int                 `json:"catalog_count"`
	PushSubscriptions int                 `json:"push_subscriptions"`
	ServerTime        string              `json:"server_time"`
}

func NewServer(st *store.Store, cat *catalog.Catalog, mgr *downloader.Manager, pushSvc *push.Service, dataDir, downloadsDir string, rt ...RuntimeConfig) *Server {
	cfg := RuntimeConfig{
		ServerName:           "Server",
		DownloadsDisplayPath: "/downloads/wup",
		Version:              "1.0.0",
	}
	if len(rt) > 0 {
		if strings.TrimSpace(rt[0].ServerName) != "" {
			cfg.ServerName = strings.TrimSpace(rt[0].ServerName)
		}
		cfg.PublicHTTPSURL = strings.TrimRight(strings.TrimSpace(rt[0].PublicHTTPSURL), "/")
		if strings.TrimSpace(rt[0].DownloadsDisplayPath) != "" {
			cfg.DownloadsDisplayPath = strings.TrimSpace(rt[0].DownloadsDisplayPath)
		}
		cfg.DefaultCallbackURL = strings.TrimRight(strings.TrimSpace(rt[0].DefaultCallbackURL), "/")
		if strings.TrimSpace(rt[0].Version) != "" {
			cfg.Version = strings.TrimSpace(rt[0].Version)
		}
	}
	s := &Server{
		store:        st,
		catalog:      cat,
		manager:      mgr,
		pushSvc:      pushSvc,
		dataDir:      dataDir,
		downloadsDir: downloadsDir,
		runtimeCfg:   cfg,
		coverClient:  &http.Client{Timeout: 6 * time.Second},
		mux:          http.NewServeMux(),
		sseClients:   make(map[chan []byte]struct{}),
	}
	s.registerRoutes()
	return s
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

// StartBroadcaster periodically pushes state snapshots to connected SSE clients
// so updates written by the separate wiiu-ftp-worker process stream live to browsers.
func (s *Server) StartBroadcaster(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(800 * time.Millisecond)
		defer ticker.Stop()
		var lastPayload string
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.sseMu.Lock()
				hasClients := len(s.sseClients) > 0
				s.sseMu.Unlock()
				if !hasClients {
					continue
				}
				data, err := s.buildLivePayload()
				if err != nil {
					continue
				}
				// Always push when state changes (strip ServerTime from change detection by comparing structural hash or just push diff).
				if string(data) != lastPayload {
					lastPayload = string(data)
					s.publishRaw(data)
				}
			}
		}
	}()
}

// BroadcastNow pushes an immediate state update to all connected SSE listeners.
func (s *Server) BroadcastNow() {
	s.sseMu.Lock()
	hasClients := len(s.sseClients) > 0
	s.sseMu.Unlock()
	if !hasClients {
		return
	}
	if data, err := s.buildLivePayload(); err == nil {
		s.publishRaw(data)
	}
}

func (s *Server) publishRaw(data []byte) {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	for ch := range s.sseClients {
		select {
		case ch <- data:
		default:
		}
	}
}

func (s *Server) buildLivePayload() ([]byte, error) {
	queue, err := s.store.ListQueueJobs()
	if err != nil {
		return nil, err
	}
	library, err := s.store.ListLibrary()
	if err != nil {
		return nil, err
	}
	ftpJobs, err := s.store.ListFTPJobs()
	if err != nil {
		return nil, err
	}
	ws, err := s.store.GetWorkerState()
	if err != nil {
		return nil, err
	}
	pushCount, _ := s.store.CountPushSubscriptions()
	installedIDs, _ := s.store.ListInstalledTitleIDs()
	state := LiveState{
		Queue:             queue,
		Library:           library,
		FTPJobs:           ftpJobs,
		Worker:            ws,
		InstalledTitleIDs: installedIDs,
		Paused:            s.manager.IsPaused(),
		CatalogCount:      s.catalog.Count(),
		PushSubscriptions: pushCount,
	}
	return json.Marshal(state)
}

func (s *Server) registerRoutes() {
	// Health, runtime config & live SSE
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/config", s.handleConfig)
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)

	// Catalog & Covers
	s.mux.HandleFunc("GET /api/titles", s.handleTitles)
	s.mux.HandleFunc("GET /api/titles/{tid}/related", s.handleTitleRelated)
	s.mux.HandleFunc("GET /api/titles/{tid}/size", s.handleTitleSize)
	s.mux.HandleFunc("GET /api/titles/{tid}/files", s.handleTitleFiles)
	s.mux.HandleFunc("POST /api/titles/{tid}/files/download", s.handleDownloadSpecificFiles)
	s.mux.HandleFunc("GET /api/covers/{id}", s.handleCoverArt)
	s.mux.HandleFunc("POST /api/db/refresh", s.handleRefreshDB)
	s.mux.HandleFunc("POST /api/db/import", s.handleImportDB)

	// Download Queue
	s.mux.HandleFunc("GET /api/queue", s.handleListQueue)
	s.mux.HandleFunc("POST /api/queue", s.handleEnqueueDownloads)
	s.mux.HandleFunc("POST /api/queue/pause", s.handlePauseQueue)
	s.mux.HandleFunc("POST /api/queue/resume", s.handleResumeQueue)
	s.mux.HandleFunc("DELETE /api/queue/{id}", s.handleCancelOrDeleteQueueItem)
	s.mux.HandleFunc("POST /api/queue/{id}/retry", s.handleRetryDownload)

	// Library & Actions
	s.mux.HandleFunc("GET /api/library", s.handleListLibrary)
	s.mux.HandleFunc("POST /api/library/{id}/decrypt", s.handleDecryptLibraryItem)
	s.mux.HandleFunc("POST /api/library/{id}/ftp", s.handleSendLibraryToFTP)
	s.mux.HandleFunc("POST /api/library/{id}/install", s.handleTriggerUSBInstall)
	s.mux.HandleFunc("DELETE /api/library/{id}", s.handleDeleteLibraryItem)

	// FTP Worker Jobs, Probe & Wii U Auto-Install
	s.mux.HandleFunc("GET /api/ftp/status", s.handleFTPStatus)
	s.mux.HandleFunc("GET /api/ftp/jobs", s.handleListFTPJobs)
	s.mux.HandleFunc("POST /api/ftp/jobs/{id}/retry", s.handleRetryFTPJob)
	s.mux.HandleFunc("DELETE /api/ftp/jobs/{id}", s.handleCancelFTPJob)
	s.mux.HandleFunc("POST /api/ftp/test", s.handleTestFTP)
	s.mux.HandleFunc("POST /api/install/report", s.handleInstallReport)
	s.mux.HandleFunc("POST /api/wiiu/install-wiiload", s.handleInstallWiiloadPlugin)
	s.mux.HandleFunc("POST /api/wiiu/install-sd", s.handleInstallSDFolders)
	s.mux.HandleFunc("POST /api/wiiu/clean-sd-junk", s.handleCleanSDJunk)

	// Direct HTTP Pull Sync (Keep-Awake Sync Mode — bypasses ftpiiu_plugin)
	s.mux.HandleFunc("GET /api/sync/next", s.handleSyncNext)
	s.mux.HandleFunc("GET /api/sync/jobs/{id}/file", s.handleSyncJobFile)
	s.mux.HandleFunc("POST /api/sync/jobs/{id}/progress", s.handleSyncJobProgress)

	// 3-Tier Storage Tracking & Management
	s.mux.HandleFunc("GET /api/storage", s.handleGetStorage)
	s.mux.HandleFunc("GET /api/storage/history", s.handleGetStorageHistory)
	s.mux.HandleFunc("POST /api/storage/report", s.handleStorageReport)
	s.mux.HandleFunc("POST /api/storage/scan", s.handleStorageScan)
	s.mux.HandleFunc("POST /api/storage/uninstall", s.handleStorageUninstall)
	s.mux.HandleFunc("POST /api/storage/sd/delete", s.handleStorageSDDelete)
	s.mux.HandleFunc("POST /api/storage/server/prune", s.handleStorageServerPrune)
	s.mux.HandleFunc("POST /api/storage/tower/prune", s.handleStorageServerPrune) // legacy alias

	// Web Push Notifications
	s.mux.HandleFunc("GET /api/push/vapid-key", s.handleGetVAPIDKey)
	s.mux.HandleFunc("POST /api/push/subscribe", s.handlePushSubscribe)
	s.mux.HandleFunc("DELETE /api/push/subscribe", s.handlePushUnsubscribe)
	s.mux.HandleFunc("POST /api/push/test", s.handlePushTest)

	// Settings
	s.mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	s.mux.HandleFunc("PUT /api/settings", s.handleSaveSettings)

	// Static embedded SPA
	staticSub, err := fs.Sub(webassets.StaticFS, "static")
	if err != nil {
		log.Fatalf("embedded static fs: %v", err)
	}
	fileServer := http.FileServer(http.FS(staticSub))
	s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "endpoint not found")
			return
		}
		if r.URL.Path != "/" {
			clean := strings.TrimPrefix(filepath.Clean(r.URL.Path), "/")
			if _, err := fs.Stat(staticSub, clean); err == nil {
				switch clean {
				case "sw.js", "manifest.webmanifest", "app.js", "styles.css":
					w.Header().Set("Cache-Control", "no-cache")
				}
				if clean == "manifest.webmanifest" {
					w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
				}
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		data, err := fs.ReadFile(staticSub, "index.html")
		if err != nil {
			http.Error(w, "UI unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(data)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.runtimeCfg)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	count, source, updatedAt := s.catalog.Meta()
	ws, _ := s.store.GetWorkerState()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"server_name":        s.runtimeCfg.ServerName,
		"version":            s.runtimeCfg.Version,
		"catalog_count":      count,
		"catalog_source":     source,
		"catalog_updated_at": updatedAt.Format(time.RFC3339),
		"ftp_worker_alive":   ws.WorkerAlive,
		"wiiu_online":        ws.WiiUOnline,
		"server_time":        time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildLivePayload()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(data)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan []byte, 8)
	s.sseMu.Lock()
	s.sseClients[ch] = struct{}{}
	s.sseMu.Unlock()
	defer func() {
		s.sseMu.Lock()
		delete(s.sseClients, ch)
		s.sseMu.Unlock()
	}()

	// Send initial snapshot immediately.
	if data, err := s.buildLivePayload(); err == nil {
		_, _ = fmt.Fprintf(w, "event: state\ndata: %s\n\n", data)
		flusher.Flush()
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case data := <-ch:
			_, _ = fmt.Fprintf(w, "event: state\ndata: %s\n\n", data)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) handleTitles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	var excludeIDs map[string]struct{}
	if ho := strings.ToLower(strings.TrimSpace(q.Get("hide_owned"))); ho == "1" || ho == "true" {
		if owned, err := s.store.ListOwnedTitleIDs(); err == nil {
			excludeIDs = owned
		}
	}
	res := s.catalog.Search(catalog.SearchParams{
		Query:           q.Get("q"),
		Region:          q.Get("region"),
		Category:        q.Get("category"),
		VCPlatform:      q.Get("vc"),
		Multiplayer:     q.Get("multiplayer"),
		Sort:            q.Get("sort"),
		Dir:             q.Get("dir"),
		ExcludeTitleIDs: excludeIDs,
		Page:            page,
		Limit:           limit,
	})
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCoverArt(w http.ResponseWriter, r *http.Request) {
	id := strings.ToUpper(strings.TrimSpace(r.PathValue("id")))
	if !validGameTDBIDRe.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	cacheDir := filepath.Join(s.dataDir, "covers")
	_ = os.MkdirAll(cacheDir, 0o755)
	cacheFile := filepath.Join(cacheDir, id+".img")
	missFile := filepath.Join(cacheDir, id+".404")

	if data, err := os.ReadFile(cacheFile); err == nil && len(data) > 100 {
		w.Header().Set("Content-Type", detectImageContentType(data))
		w.Header().Set("Cache-Control", "public, max-age=604800")
		_, _ = w.Write(data)
		return
	}
	if st, err := os.Stat(missFile); err == nil && time.Since(st.ModTime()) < 24*time.Hour {
		http.NotFound(w, r)
		return
	}

	candidates := []string{
		fmt.Sprintf("https://art.gametdb.com/wiiu/cover/US/%s.jpg", id),
		fmt.Sprintf("https://art.gametdb.com/wiiu/cover3D/US/%s.png", id),
		fmt.Sprintf("https://art.gametdb.com/wiiu/cover/EN/%s.jpg", id),
		fmt.Sprintf("https://art.gametdb.com/wiiu/cover3D/EN/%s.png", id),
		fmt.Sprintf("https://art.gametdb.com/wiiu/cover/JA/%s.jpg", id),
	}
	for _, u := range candidates {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "WiiUDownloaderWeb/2.0")
		resp, err := s.coverClient.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr == nil && resp.StatusCode == http.StatusOK && isValidImageBytes(body) {
			tmp := cacheFile + ".tmp"
			if os.WriteFile(tmp, body, 0o644) == nil {
				_ = os.Rename(tmp, cacheFile)
			}
			_ = os.Remove(missFile)
			w.Header().Set("Content-Type", detectImageContentType(body))
			w.Header().Set("Cache-Control", "public, max-age=604800")
			_, _ = w.Write(body)
			return
		}
	}
	_ = os.WriteFile(missFile, []byte("404"), 0o644)
	http.NotFound(w, r)
}

func isValidImageBytes(b []byte) bool {
	if len(b) < 16 {
		return false
	}
	// PNG magic or JPEG magic
	return (b[0] == 0x89 && b[1] == 0x50 && b[2] == 0x4E && b[3] == 0x47) ||
		(b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF)
}

func detectImageContentType(b []byte) string {
	if len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF {
		return "image/jpeg"
	}
	return "image/png"
}

func (s *Server) handleTitleRelated(w http.ResponseWriter, r *http.Request) {
	tidHex := r.PathValue("tid")
	tid, err := catalog.ParseTitleIDHex(tidHex)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	related := s.catalog.Related(tid)
	if related == nil {
		related = []catalog.TitleDTO{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": related})
}

func (s *Server) handleTitleSize(w http.ResponseWriter, r *http.Request) {
	tidHex := r.PathValue("tid")
	version := -1
	if v := r.URL.Query().Get("version"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			version = parsed
		}
	}
	sz, err := s.manager.FetchTitleSize(tidHex, version)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("could not fetch title size from NUS: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"title_id":   strings.ToUpper(tidHex),
		"size_bytes": sz,
	})
}

func (s *Server) handleTitleFiles(w http.ResponseWriter, r *http.Request) {
	tidHex := r.PathValue("tid")
	version := -1
	if v := r.URL.Query().Get("version"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			version = parsed
		}
	}
	files, total, err := s.manager.FetchTitleFiles(tidHex, version)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("could not read file list from NUS: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"title_id":   strings.ToUpper(tidHex),
		"total_size": total,
		"files":      files,
	})
}

func (s *Server) handleDownloadSpecificFiles(w http.ResponseWriter, r *http.Request) {
	tidHex := r.PathValue("tid")
	var req struct {
		Version int      `json:"version"`
		Paths   []string `json:"paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	outDir, count, err := s.manager.DownloadSpecificFiles(tidHex, req.Version, req.Paths)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"output_dir": outDir,
		"count":      count,
	})
}

func (s *Server) handleRefreshDB(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	count, err := s.catalog.RefreshFromUpstream(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("refresh failed: %v", err))
		return
	}
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"count": count, "source": "remote"})
}

func (s *Server) handleImportDB(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed reading body")
		return
	}
	count, err := s.catalog.ImportRaw(data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"count": count, "source": "imported"})
}

func (s *Server) handleListQueue(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.store.ListQueueJobs()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":  jobs,
		"paused": s.manager.IsPaused(),
	})
}

func (s *Server) handleEnqueueDownloads(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Items []struct {
			TitleID         string `json:"title_id"`
			Version         *int   `json:"version,omitempty"`
			DecryptAlso     *bool  `json:"decrypt_also,omitempty"`
			DeleteEncrypted *bool  `json:"delete_encrypted,omitempty"`
		} `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if len(req.Items) == 0 {
		writeError(w, http.StatusBadRequest, "no titles specified")
		return
	}

	cfg, _ := s.store.GetSettings()
	created := make([]store.DownloadJob, 0, len(req.Items))
	for _, it := range req.Items {
		dto, _, ok := s.catalog.GetByHex(it.TitleID)
		var tidNum uint64
		var name, catName, region string
		var version int
		if ok {
			tidNum = dto.TitleIDNum
			name = dto.Name
			catName = dto.Category
			region = dto.Region
			version = dto.Version
		} else {
			parsed, err := catalog.ParseTitleIDHex(it.TitleID)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			tidNum = parsed
			name = naming.FormatTitleID(parsed)
			catName = "other"
			region = "Unknown"
			version = -1
		}
		if it.Version != nil {
			version = *it.Version
		}
		dec := cfg.DecryptAlso
		if it.DecryptAlso != nil {
			dec = *it.DecryptAlso
		}
		delEnc := cfg.DeleteEncrypted
		if it.DeleteEncrypted != nil {
			delEnc = *it.DeleteEncrypted
		}
		if !dec {
			delEnc = false
		}

		var cachedBytes int64
		if sz, found, err := s.store.GetCachedTitleSize(naming.FormatTitleID(tidNum), version); err == nil && found {
			cachedBytes = int64(sz)
		}

		job, err := s.store.EnqueueDownload(store.EnqueueDownloadInput{
			TitleID:         naming.FormatTitleID(tidNum),
			TitleIDNum:      tidNum,
			Name:            name,
			Category:        catName,
			Region:          region,
			Version:         version,
			DecryptAlso:     dec,
			DeleteEncrypted: delEnc,
			BytesTotal:      cachedBytes,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		created = append(created, job)
	}

	s.manager.Notify()
	s.BroadcastNow()
	writeJSON(w, http.StatusCreated, map[string]any{"items": created})
}

func (s *Server) handlePauseQueue(w http.ResponseWriter, r *http.Request) {
	s.manager.Pause()
	writeJSON(w, http.StatusOK, map[string]any{"paused": true})
}

func (s *Server) handleResumeQueue(w http.ResponseWriter, r *http.Request) {
	s.manager.Resume()
	writeJSON(w, http.StatusOK, map[string]any{"paused": false})
}

func (s *Server) handleCancelOrDeleteQueueItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := s.store.GetDownloadJob(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if job.Status == store.DownloadStatusDownloading || job.Status == store.DownloadStatusPaused || job.Status == store.DownloadStatusDecrypting {
		_ = s.manager.CancelJob(id)
	} else if job.Status == store.DownloadStatusQueued {
		_ = s.store.CancelDownloadJob(id)
	} else {
		_ = s.store.DeleteDownloadJob(id)
	}
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRetryDownload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	if err := s.store.RetryDownloadJob(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.manager.Notify()
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListLibrary(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListLibrary()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleDecryptLibraryItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	outPath, err := s.manager.DecryptLibraryJob(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"decrypted_path": outPath})
}

func (s *Server) handleSendLibraryToFTP(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := s.store.GetDownloadJob(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "library item not found")
		return
	}
	if job.WUPPath == "" {
		writeError(w, http.StatusBadRequest, "this title does not have encrypted WUP files on the server")
		return
	}
	if st, err := os.Stat(job.WUPPath); err != nil || !st.IsDir() {
		writeError(w, http.StatusBadRequest, "WUP folder missing from disk")
		return
	}

	var bytesTotal int64
	var filesTotal int
	_ = filepath.WalkDir(job.WUPPath, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				bytesTotal += info.Size()
				filesTotal++
			}
		}
		return nil
	})

	ftpJob, err := s.store.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: job.ID,
		TitleID:       job.TitleID,
		TitleName:     job.Name,
		LocalPath:     job.WUPPath,
		RemoteFolder:  filepath.Base(job.WUPPath),
		BytesTotal:    bytesTotal,
		FilesTotal:    filesTotal,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.BroadcastNow()
	writeJSON(w, http.StatusCreated, ftpJob)
}

func (s *Server) handleDeleteLibraryItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := s.store.GetDownloadJob(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "library item not found")
		return
	}
	// Safety check: only delete directories strictly inside downloadsDir.
	deleteFiles := r.URL.Query().Get("delete_files") != "false"
	if deleteFiles {
		absBase, _ := filepath.Abs(s.downloadsDir)
		for _, target := range []string{job.WUPPath, job.DecryptedPath} {
			if target == "" {
				continue
			}
			absTarget, err := filepath.Abs(target)
			if err == nil && strings.HasPrefix(absTarget, absBase+string(os.PathSeparator)) {
				_ = os.RemoveAll(absTarget)
			}
		}
	}
	if err := s.store.DeleteDownloadJob(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleFTPStatus(w http.ResponseWriter, r *http.Request) {
	ws, err := s.store.GetWorkerState()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

func (s *Server) handleListFTPJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.store.ListFTPJobs()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": jobs})
}

func (s *Server) handleRetryFTPJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ftp job id")
		return
	}
	if err := s.store.RetryFTPJob(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleCancelFTPJob(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ftp job id")
		return
	}
	if err := s.store.CancelFTPJob(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleTestFTP triggers a live probe from the separate wiiu-ftp-worker process
// and waits up to 8 seconds for the probe result.
func (s *Server) handleTestFTP(w http.ResponseWriter, r *http.Request) {
	reqID := uuid.NewString()
	if err := s.store.RequestFTPProbe(reqID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		ws, err := s.store.GetWorkerState()
		if err == nil && ws.LastProbe != nil && ws.LastProbe.RequestID == reqID {
			writeJSON(w, http.StatusOK, ws.LastProbe)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}

	writeError(w, http.StatusGatewayTimeout, "FTP worker did not respond to probe in time (check that wiiu-ftp-worker container is running)")
}

// handleTriggerUSBInstall triggers USB install for a Library item currently staged on the Wii U SD card.
func (s *Server) handleTriggerUSBInstall(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid library item id")
		return
	}

	// Look up the library item to check live SD staging status.
	items, err := s.store.ListLibrary()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var target *store.LibraryItem
	for i := range items {
		if items[i].ID == id {
			target = &items[i]
			break
		}
	}
	if target == nil {
		writeError(w, http.StatusNotFound, "library item not found")
		return
	}

	// Prefer immediate direct SD install RPC when folder is confirmed staged on SD card.
	sdFolder := target.SDFolder
	if sdFolder == "" && target.FTPStatus == store.FTPStatusTransferred {
		sdFolder = target.FTPRemoteFolder
	}
	if sdFolder != "" {
		res, status, errMsg := s.dispatchSDAction(r.Context(), store.SDActionPayload{
			Action:  "install_sd_folders",
			Folders: []string{sdFolder},
		})
		if errMsg == "" {
			s.BroadcastNow()
			if !res.Success {
				writeError(w, http.StatusConflict, res.Message)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		if status != http.StatusGatewayTimeout {
			writeError(w, status, errMsg)
			return
		}
	}

	// Fallback: queue on FTP job row for worker pickup when console returns.
	ftpJob, err := s.store.QueueManualUSBInstall(id)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, ftpJob)
}

func (s *Server) dispatchSDAction(ctx context.Context, payload store.SDActionPayload) (store.ActionResult, int, string) {
	reqID := uuid.NewString()
	if err := s.store.RequestSDAction(reqID, payload); err != nil {
		return store.ActionResult{}, http.StatusInternalServerError, err.Error()
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		ws, err := s.store.GetWorkerState()
		if err == nil && ws.LastSDAction != nil && ws.LastSDAction.RequestID == reqID {
			return *ws.LastSDAction, http.StatusOK, ""
		}
		select {
		case <-ctx.Done():
			return store.ActionResult{}, http.StatusRequestTimeout, "request cancelled"
		case <-time.After(250 * time.Millisecond):
		}
	}
	return store.ActionResult{}, http.StatusGatewayTimeout, "FTP worker is currently busy or offline — try again in a moment"
}

func (s *Server) handleInstallSDFolders(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folders []string `json:"folders"`
		All     bool     `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if !req.All && len(req.Folders) == 0 {
		writeError(w, http.StatusBadRequest, "specify folders or all=true")
		return
	}
	res, status, errMsg := s.dispatchSDAction(r.Context(), store.SDActionPayload{
		Action:  "install_sd_folders",
		Folders: req.Folders,
		All:     req.All,
	})
	if errMsg != "" {
		writeError(w, status, errMsg)
		return
	}
	s.BroadcastNow()
	if !res.Success {
		writeError(w, http.StatusConflict, res.Message)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCleanSDJunk(w http.ResponseWriter, r *http.Request) {
	res, status, errMsg := s.dispatchSDAction(r.Context(), store.SDActionPayload{
		Action: "clean_sd_junk",
	})
	if errMsg != "" {
		writeError(w, status, errMsg)
		return
	}
	s.BroadcastNow()
	if !res.Success {
		writeError(w, http.StatusConflict, res.Message)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleInstallReport receives live USB installation progress/completion POSTs from WiiUAutoInstaller.wuhb on the Wii U.
func (s *Server) handleInstallReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FTPJobID     int64  `json:"ftp_job_id"`
		RemoteFolder string `json:"remote_folder"`
		Status       string `json:"status"`
		BytesDone    int64  `json:"bytes_done"`
		BytesTotal   int64  `json:"bytes_total"`
		USBFreeBytes uint64 `json:"usb_free_bytes"`
		Error        string `json:"error"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	switch req.Status {
	case store.InstallStatusInstalling, store.InstallStatusInstalled, store.InstallStatusFailed:
	default:
		writeError(w, http.StatusBadRequest, "invalid install status")
		return
	}
	if req.USBFreeBytes > 0 {
		_ = s.store.UpdateUSBFreeBytes(req.USBFreeBytes)
	}

	prevStatus := ""
	titleLabel := req.RemoteFolder
	if req.FTPJobID > 0 {
		if fj, err := s.store.GetFTPJob(req.FTPJobID); err == nil {
			prevStatus = fj.InstallStatus
			if fj.TitleName != "" {
				titleLabel = fj.TitleName
			}
		}
	}
	if titleLabel == "" {
		titleLabel = "Wii U title"
	}

	if err := s.store.ReportInstallProgress(req.FTPJobID, req.RemoteFolder, req.Status, req.BytesDone, req.BytesTotal, req.Error); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Keep Direct HTTP Sync heartbeat alive across multi-minute USB installs so wiiu-ftp-worker
	// never wakes up during the 1-2s gap between install completion and the next /api/sync/next poll.
	if s.store.IsSyncPullActive(2 * time.Minute) {
		syncMsg := fmt.Sprintf("Installing %s to Wii U USB (Direct HTTP Sync)...", titleLabel)
		if req.Status == store.InstallStatusInstalled {
			syncMsg = fmt.Sprintf("Installed %s to Wii U USB (Direct HTTP Sync)", titleLabel)
		} else if req.Status == store.InstallStatusFailed {
			syncMsg = fmt.Sprintf("USB install error on %s (Direct HTTP Sync)", titleLabel)
		}
		_ = s.store.TouchSyncPullHeartbeat(0, syncMsg)
	}

	if req.Status == store.InstallStatusInstalled && prevStatus != store.InstallStatusInstalled {
		_ = s.store.EnqueueNotification("install_done", "Installed to Wii U USB", fmt.Sprintf("%s is installed on your Wii U USB drive and ready to play.", titleLabel), fmt.Sprintf("inst-%d-%s", req.FTPJobID, req.RemoteFolder), "/#library")
		if s.pushSvc != nil {
			s.pushSvc.Notify()
		}
	} else if req.Status == store.InstallStatusFailed && prevStatus != store.InstallStatusFailed {
		_ = s.store.EnqueueNotification("error", "Wii U USB Install Failed", fmt.Sprintf("%s: %s", titleLabel, req.Error), fmt.Sprintf("inst-err-%d-%s", req.FTPJobID, req.RemoteFolder), "/#library")
		if s.pushSvc != nil {
			s.pushSvc.Notify()
		}
	}

	log.Printf("[wiiu-web] install report: job=%d folder=%q status=%s %d/%d usb_free=%d err=%q",
		req.FTPJobID, req.RemoteFolder, req.Status, req.BytesDone, req.BytesTotal, req.USBFreeBytes, req.Error)
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleGetVAPIDKey(w http.ResponseWriter, r *http.Request) {
	if s.pushSvc == nil {
		writeError(w, http.StatusServiceUnavailable, "push notifications unavailable")
		return
	}
	count, _ := s.store.CountPushSubscriptions()
	writeJSON(w, http.StatusOK, map[string]any{
		"public_key":       s.pushSvc.PublicKey(),
		"subscribed_count": count,
	})
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid subscription JSON")
		return
	}
	err := s.store.UpsertPushSubscription(store.PushSubscription{
		Endpoint:  strings.TrimSpace(req.Endpoint),
		P256DH:    strings.TrimSpace(req.Keys.P256DH),
		Auth:      strings.TrimSpace(req.Keys.Auth),
		UserAgent: r.UserAgent(),
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	count, _ := s.store.CountPushSubscriptions()
	s.BroadcastNow()
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "subscribed_count": count})
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	_ = s.store.DeletePushSubscription(strings.TrimSpace(req.Endpoint))
	count, _ := s.store.CountPushSubscriptions()
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "subscribed_count": count})
}

func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	if s.pushSvc == nil {
		writeError(w, http.StatusServiceUnavailable, "push notifications unavailable")
		return
	}
	sent, failed, err := s.pushSvc.SendTest(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"sent":    sent,
		"failed":  failed,
		"message": fmt.Sprintf("Sent test notification to %d device(s)", sent),
	})
}

// --- 3-Tier Storage Tracking & Management ---

type EnrichedInstalledTitle struct {
	store.WiiUInstalledTitle
	Name          string `json:"name"`
	Category      string `json:"category"`
	Kind          string `json:"kind"`
	Region        string `json:"region"`
	VCPlatform    string `json:"vc_platform,omitempty"`
	GameTDBID     string `json:"gametdb_id,omitempty"`
	Rating        int    `json:"rating,omitempty"`
	WUPArchived   bool   `json:"wup_archived"`
	LibraryID     int64  `json:"library_id,omitempty"`
	BaseTitleID   string `json:"base_title_id,omitempty"`
}

func computeServerDiskUsage(downloadsDir string) store.ServerDiskUsage {
	var u store.ServerDiskUsage
	dirSize := func(sub string) uint64 {
		var total uint64
		root := filepath.Join(downloadsDir, sub)
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if info, err := d.Info(); err == nil && info.Size() > 0 {
					total += uint64(info.Size())
				}
			}
			return nil
		})
		return total
	}
	u.WUPBytes = dirSize("wup")
	u.DecryptedBytes = dirSize("decrypted")
	u.FilesBytes = dirSize("files")
	u.TotalUsedBytes = u.WUPBytes + u.DecryptedBytes + u.FilesBytes

	var st syscall.Statfs_t
	if err := syscall.Statfs(downloadsDir, &st); err == nil && st.Bsize > 0 {
		u.DiskTotalBytes = st.Blocks * uint64(st.Bsize)
		u.DiskFreeBytes = st.Bavail * uint64(st.Bsize)
	}
	return u
}

func (s *Server) handleGetStorage(w http.ResponseWriter, r *http.Request) {
	days := 30
	if dStr := r.URL.Query().Get("days"); dStr != "" {
		if parsed, err := strconv.Atoi(dStr); err == nil {
			days = parsed
		}
	}

	ws, err := s.store.GetWorkerState()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	cfg, _ := s.store.GetSettings()
	installed, _ := s.store.ListWiiUInstalledTitles()
	library, _ := s.store.ListLibrary()
	snapshots, _ := s.store.ListStorageSnapshots(days)
	srvDisk := computeServerDiskUsage(s.downloadsDir)

	libByTID := make(map[string]store.LibraryItem, len(library))
	for _, it := range library {
		key := strings.ToUpper(it.TitleID)
		if _, exists := libByTID[key]; !exists {
			libByTID[key] = it
		}
	}

	enriched := make([]EnrichedInstalledTitle, 0, len(installed))
	var installedSumBytes uint64
	for _, t := range installed {
		installedSumBytes += t.SizeBytes
		et := EnrichedInstalledTitle{
			WiiUInstalledTitle: t,
			Name:               t.TitleID,
			Category:           categoryFromTitleID(t.TitleID),
			Kind:               kindFromTitleID(t.TitleID),
		}
		if len(t.TitleID) == 16 {
			et.BaseTitleID = "00050000" + t.TitleID[8:]
		}
		if dto, _, ok := s.catalog.GetByHex(t.TitleID); ok {
			et.Name = dto.Name
			et.Category = dto.Category
			et.Kind = dto.Kind
			et.Region = dto.Region
			et.VCPlatform = dto.VCPlatform
			et.GameTDBID = dto.GameTDBID
			et.Rating = dto.Rating
		} else if len(t.TitleID) == 16 && t.TitleID[:8] != "00050000" {
			// Fallback: resolve base game name for updates/DLC not directly matched.
			if baseDTO, _, ok := s.catalog.GetByHex("00050000" + t.TitleID[8:]); ok {
				et.Name = baseDTO.Name + " (" + et.Kind + ")"
				et.Region = baseDTO.Region
				et.GameTDBID = baseDTO.GameTDBID
			}
		}
		if lib, ok := libByTID[strings.ToUpper(t.TitleID)]; ok {
			et.WUPArchived = lib.WUPExists
			et.LibraryID = lib.ID
		}
		enriched = append(enriched, et)
	}

	// Compute server archive items reclaimable (WUP/decrypted copies whose title_id is installed on Wii U USB).
	installedMap := make(map[string]struct{}, len(installed))
	for _, t := range installed {
		installedMap[strings.ToUpper(t.TitleID)] = struct{}{}
	}
	type serverArchiveItem struct {
		ID              int64  `json:"id"`
		TitleID         string `json:"title_id"`
		Name            string `json:"name"`
		Category        string `json:"category"`
		BytesTotal      int64  `json:"bytes_total"`
		WUPExists       bool   `json:"wup_exists"`
		DecryptedExists bool   `json:"decrypted_exists"`
		InstalledOnWiiU bool   `json:"installed_on_wiiu"`
	}
	serverItems := make([]serverArchiveItem, 0, len(library))
	var reclaimableBytes int64
	reclaimableCount := 0
	for _, it := range library {
		if !it.WUPExists && !it.DecryptedExists {
			continue
		}
		_, onUSB := installedMap[strings.ToUpper(it.TitleID)]
		if !onUSB && it.InstallStatus == store.InstallStatusInstalled {
			onUSB = true
		}
		if onUSB && it.WUPExists {
			reclaimableBytes += it.BytesTotal
			reclaimableCount++
		}
		serverItems = append(serverItems, serverArchiveItem{
			ID:              it.ID,
			TitleID:         it.TitleID,
			Name:            it.Name,
			Category:        it.Category,
			BytesTotal:      it.BytesTotal,
			WUPExists:       it.WUPExists,
			DecryptedExists: it.DecryptedExists,
			InstalledOnWiiU: onUSB,
		})
	}

	var usbUsed, sdUsed uint64
	if ws.USBTotalBytes > ws.USBFreeBytes {
		usbUsed = ws.USBTotalBytes - ws.USBFreeBytes
	}
	if ws.SDTotalBytes > ws.SDFreeBytes {
		sdUsed = ws.SDTotalBytes - ws.SDFreeBytes
	}

	serverBlock := map[string]any{
		"usage":             srvDisk,
		"items":             serverItems,
		"reclaimable_bytes": reclaimableBytes,
		"reclaimable_count": reclaimableCount,
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"wiiu_usb": map[string]any{
			"total_bytes":         ws.USBTotalBytes,
			"free_bytes":          ws.USBFreeBytes,
			"used_bytes":          usbUsed,
			"installed_sum_bytes": installedSumBytes,
			"title_count":         len(enriched),
			"scanned_at":          ws.StorageScannedAt,
			"low_alert_gb":        cfg.LowUSBAlertGB,
		},
		"wiiu_sd": map[string]any{
			"total_bytes":  ws.SDTotalBytes,
			"free_bytes":   ws.SDFreeBytes,
			"used_bytes":   sdUsed,
			"staged":       ws.SDStaged,
			"junk_count":   ws.SDJunkCount,
			"scanned_at":   ws.SDScannedAt,
		},
		"server":           serverBlock,
		"installed_titles": enriched,
		"snapshots":        snapshots,
		"worker":           ws,
	})
}

func (s *Server) handleGetStorageHistory(w http.ResponseWriter, r *http.Request) {
	days := 30
	if dStr := r.URL.Query().Get("days"); dStr != "" {
		if parsed, err := strconv.Atoi(dStr); err == nil {
			days = parsed
		}
	}
	snaps, err := s.store.ListStorageSnapshots(days)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"snapshots": snaps})
}

func (s *Server) handleStorageReport(w http.ResponseWriter, r *http.Request) {
	var rep store.StorageReportInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&rep); err != nil {
		writeError(w, http.StatusBadRequest, "invalid storage report JSON")
		return
	}
	srvDisk := computeServerDiskUsage(s.downloadsDir)
	snap, lowAlerted, err := s.store.SaveWiiUStorageReport(rep, srvDisk)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if lowAlerted && s.pushSvc != nil {
		s.pushSvc.Notify()
	}
	if s.store.IsSyncPullActive(2 * time.Minute) {
		_ = s.store.TouchSyncPullHeartbeat(0, "Wii U storage synced (Direct HTTP Sync)")
	}
	log.Printf("[wiiu-web] storage report: trigger=%s usb_free=%d/%d sd_free=%d/%d usb_titles=%d",
		snap.Trigger, snap.USBFreeBytes, snap.USBTotalBytes, snap.SDFreeBytes, snap.SDTotalBytes, snap.USBTitleCount)
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": snap})
}

func (s *Server) handleStorageScan(w http.ResponseWriter, r *http.Request) {
	res, status, errMsg := s.dispatchSDAction(r.Context(), store.SDActionPayload{
		Action:       "scan_storage",
		TriggerLabel: "Manual storage scan",
	})
	if errMsg != "" {
		writeError(w, status, errMsg)
		return
	}
	s.BroadcastNow()
	if !res.Success {
		writeError(w, http.StatusConflict, res.Message)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStorageUninstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Titles       []store.UninstallTarget `json:"titles"`
		TriggerLabel string                  `json:"trigger_label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(req.Titles) == 0 {
		writeError(w, http.StatusBadRequest, "no titles selected for uninstall")
		return
	}
	for _, t := range req.Titles {
		tid := strings.ToUpper(strings.TrimSpace(t.TitleID))
		if len(tid) != 16 || (tid[:8] != "00050000" && tid[:8] != "0005000E" && tid[:8] != "0005000C" && tid[:8] != "00050002") {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("refused: title %q is not an allowlisted game/update/DLC/demo", t.TitleID))
			return
		}
		if !strings.HasPrefix(t.Path, "/vol/storage_usb") || strings.Contains(t.Path, "..") {
			writeError(w, http.StatusBadRequest, "refused: uninstalls are restricted strictly to Wii U USB storage")
			return
		}
	}
	res, status, errMsg := s.dispatchSDAction(r.Context(), store.SDActionPayload{
		Action:       "uninstall_usb_titles",
		Uninstalls:   req.Titles,
		TriggerLabel: req.TriggerLabel,
	})
	if errMsg != "" {
		writeError(w, status, errMsg)
		return
	}
	s.BroadcastNow()
	if !res.Success {
		writeError(w, http.StatusConflict, res.Message)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStorageSDDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Folder  string   `json:"folder"`
		Folders []string `json:"folders"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	folders := req.Folders
	if req.Folder != "" {
		folders = append(folders, req.Folder)
	}
	if len(folders) == 0 {
		writeError(w, http.StatusBadRequest, "specify folder(s) to delete")
		return
	}
	res, status, errMsg := s.dispatchSDAction(r.Context(), store.SDActionPayload{
		Action:  "delete_sd_folder",
		Folders: folders,
	})
	if errMsg != "" {
		writeError(w, status, errMsg)
		return
	}
	s.BroadcastNow()
	if !res.Success {
		writeError(w, http.StatusConflict, res.Message)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStorageServerPrune(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs              []int64 `json:"ids"`
		InstalledOnly    bool    `json:"installed_only"`
		IncludeDecrypted bool    `json:"include_decrypted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	library, err := s.store.ListLibrary()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	installedIDs, _ := s.store.ListInstalledTitleIDs()
	installedSet := make(map[string]struct{}, len(installedIDs))
	for _, tid := range installedIDs {
		installedSet[strings.ToUpper(tid)] = struct{}{}
	}
	idFilter := make(map[int64]struct{}, len(req.IDs))
	for _, id := range req.IDs {
		idFilter[id] = struct{}{}
	}

	absBase, err := filepath.Abs(s.downloadsDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	pruned := 0
	var reclaimed uint64
	dirSizeBytes := func(p string) uint64 {
		var sz uint64
		_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if info, err := d.Info(); err == nil && info.Size() > 0 {
					sz += uint64(info.Size())
				}
			}
			return nil
		})
		return sz
	}

	for _, item := range library {
		if len(idFilter) > 0 {
			if _, ok := idFilter[item.ID]; !ok {
				continue
			}
		} else if req.InstalledOnly {
			_, onUSB := installedSet[strings.ToUpper(item.TitleID)]
			if !onUSB && item.InstallStatus != store.InstallStatusInstalled {
				continue
			}
		} else {
			continue
		}

		clearedWUP := false
		clearedDec := false
		if item.WUPPath != "" && item.WUPExists {
			if absTarget, err := filepath.Abs(item.WUPPath); err == nil && strings.HasPrefix(absTarget, absBase+string(os.PathSeparator)) {
				reclaimed += dirSizeBytes(absTarget)
				if os.RemoveAll(absTarget) == nil {
					clearedWUP = true
				}
			}
		}
		if req.IncludeDecrypted && item.DecryptedPath != "" && item.DecryptedExists {
			if absTarget, err := filepath.Abs(item.DecryptedPath); err == nil && strings.HasPrefix(absTarget, absBase+string(os.PathSeparator)) {
				reclaimed += dirSizeBytes(absTarget)
				if os.RemoveAll(absTarget) == nil {
					clearedDec = true
				}
			}
		}
		if clearedWUP || clearedDec {
			_ = s.store.ClearDownloadLocalPaths(item.ID, clearedWUP, clearedDec)
			pruned++
		}
	}

	srvDisk := computeServerDiskUsage(s.downloadsDir)
	if pruned > 0 {
		_, _ = s.store.RecordServerStorageSnapshot(fmt.Sprintf("Pruned %d server archive(s)", pruned), srvDisk)
		s.BroadcastNow()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"pruned_count":    pruned,
		"reclaimed_bytes": reclaimed,
		"server":          srvDisk,
		"message":         fmt.Sprintf("Pruned %d server archive(s)", pruned),
	})
}

func categoryFromTitleID(tid string) string {
	if len(tid) < 8 {
		return "other"
	}
	switch strings.ToUpper(tid[:8]) {
	case "00050000":
		return "game"
	case "0005000E":
		return "update"
	case "0005000C":
		return "dlc"
	case "00050002":
		return "demo"
	default:
		return "other"
	}
}

func kindFromTitleID(tid string) string {
	if len(tid) < 8 {
		return "Other"
	}
	switch strings.ToUpper(tid[:8]) {
	case "00050000":
		return "Game"
	case "0005000E":
		return "Update"
	case "0005000C":
		return "DLC"
	case "00050002":
		return "Demo"
	default:
		return "Other"
	}
}

// handleInstallWiiloadPlugin asks wiiu-ftp-worker to upload wiiload.wps + WiiUAutoInstaller.wuhb to the Wii U SD card.
func (s *Server) handleInstallWiiloadPlugin(w http.ResponseWriter, r *http.Request) {
	reqID := uuid.NewString()
	if err := s.store.RequestWiiloadPluginInstall(reqID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		ws, err := s.store.GetWorkerState()
		if err == nil && ws.InstallWiiloadResult != nil && ws.InstallWiiloadResult.RequestID == reqID {
			s.BroadcastNow()
			writeJSON(w, http.StatusOK, ws.InstallWiiloadResult)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
	writeError(w, http.StatusGatewayTimeout, "FTP worker timed out installing wiiload.wps")
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.store.GetSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var cfg store.Settings
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, "invalid settings JSON")
		return
	}
	if err := s.store.SaveSettings(cfg); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	saved, _ := s.store.GetSettings()
	s.BroadcastNow()
	writeJSON(w, http.StatusOK, saved)
}
