package downloader

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	wiiudownloader "github.com/Xpl0itU/WiiUDownloader"
	"github.com/tylermiranda/wiiu-downloader-web/internal/catalog"
	"github.com/tylermiranda/wiiu-downloader-web/internal/naming"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

// DownloadFunc allows tests to inject a fake downloader instead of hitting Nintendo NUS.
type DownloadFunc func(titleID, outputDir string, version int, doDecrypt bool, reporter wiiudownloader.ProgressReporter, deleteEncrypted bool, client *http.Client, decryptOutputDir string) error

// DecryptFunc allows tests to inject a fake decryptor.
type DecryptFunc func(path string, reporter wiiudownloader.ProgressReporter, deleteEncrypted bool, decryptOutputPath string) error

// FileItem is a lightweight API view of a file inside a Wii U title's FST.
type FileItem struct {
	Path string `json:"path"`
	Size uint64 `json:"size"`
}

type cachedFileTree struct {
	tree      *wiiudownloader.TitleFileTree
	files     []FileItem
	totalSize uint64
	expiresAt time.Time
}

// Manager coordinates sequential NUS downloads, on-demand decryption, size lookups, and specific-file extraction.
type Manager struct {
	store        *store.Store
	catalog      *catalog.Catalog
	downloadsDir string
	serverName   string
	httpClient   *http.Client
	downloadFn   DownloadFunc
	decryptFn    DecryptFunc

	mu             sync.Mutex
	activeJobID    int64
	activeReporter *WebProgressReporter
	paused         bool

	treeMu    sync.Mutex
	fileTrees map[string]*cachedFileTree

	notifyCh chan struct{}
	onChange func()
}

func NewManager(st *store.Store, cat *catalog.Catalog, downloadsDir string, onChange func()) *Manager {
	tr := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
	}
	return &Manager{
		store:        st,
		catalog:      cat,
		downloadsDir: downloadsDir,
		serverName:   "Server",
		httpClient: &http.Client{
			Transport: tr,
		},
		downloadFn: wiiudownloader.DownloadTitle,
		decryptFn:  wiiudownloader.DecryptContents,
		fileTrees:  make(map[string]*cachedFileTree),
		notifyCh:   make(chan struct{}, 1),
		onChange:   onChange,
	}
}

// SetServerName configures the display name used in download completion notifications.
func (m *Manager) SetServerName(name string) {
	if name != "" {
		m.serverName = name
	}
}

// Start resets any interrupted jobs from a previous run and launches the sequential download loop.
func (m *Manager) Start(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Join(m.downloadsDir, "wup"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(m.downloadsDir, "decrypted"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(m.downloadsDir, "files"), 0o755); err != nil {
		return err
	}
	if err := m.store.ResetInterruptedDownloads(); err != nil {
		return err
	}

	go m.loop(ctx)
	go m.cleanupTreeCacheLoop(ctx)
	m.Notify()
	return nil
}

func (m *Manager) Notify() {
	select {
	case m.notifyCh <- struct{}{}:
	default:
	}
}

func (m *Manager) triggerChange() {
	if m.onChange != nil {
		m.onChange()
	}
}

func (m *Manager) loop(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		m.processNext(ctx)
		select {
		case <-ctx.Done():
			m.CancelActive()
			return
		case <-m.notifyCh:
		case <-ticker.C:
		}
	}
}

func (m *Manager) processNext(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	if m.paused {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	job, ok, err := m.store.ClaimNextDownloadJob()
	if err != nil {
		log.Printf("[downloader] claim job error: %v", err)
		return
	}
	if !ok {
		return
	}

	m.triggerChange()
	m.runJob(ctx, job)
	m.triggerChange()
}

func (m *Manager) runJob(ctx context.Context, job store.DownloadJob) {
	folderName := naming.SanitizeFAT32Folder(job.Name, job.TitleIDNum)
	wupDir := filepath.Join(m.downloadsDir, "wup", folderName)
	decParent := filepath.Join(m.downloadsDir, "decrypted")
	decFinal := ""
	if job.DecryptAlso {
		decFinal = filepath.Join(decParent, folderName)
	}

	reporter := NewWebProgressReporter(job.ID, func(snap ProgressSnapshot) {
		status := store.DownloadStatusDownloading
		switch snap.Phase {
		case "paused":
			status = store.DownloadStatusPaused
		case "decrypting":
			status = store.DownloadStatusDecrypting
		}
		_ = m.store.UpdateDownloadProgress(job.ID, status, snap.BytesDone, snap.BytesTotal, snap.SpeedBPS, snap.CurrentFile, snap.DecryptPct)
		m.triggerChange()
	})

	m.mu.Lock()
	m.activeJobID = job.ID
	m.activeReporter = reporter
	if m.paused {
		reporter.SetPaused(true)
	}
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.activeJobID = 0
		m.activeReporter = nil
		m.mu.Unlock()
	}()

	// Propagate server shutdown context cancellation to reporter.
	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			reporter.SetCancelled()
		case <-stopWatch:
		}
	}()

	var decArg string
	if job.DecryptAlso {
		decArg = decParent
	}

	log.Printf("[downloader] starting job #%d: %s (%s) -> %s (decrypt=%v)", job.ID, job.Name, job.TitleID, wupDir, job.DecryptAlso)
	err := m.downloadFn(job.TitleID, wupDir, job.Version, job.DecryptAlso, reporter, job.DeleteEncrypted, m.httpClient, decArg)
	close(stopWatch)

	if reporter.Cancelled() {
		if ctx.Err() != nil {
			// Server shutting down: re-queue cleanly so next boot resumes.
			_ = m.store.RetryDownloadJob(job.ID)
		} else {
			_ = m.store.CancelDownloadJob(job.ID)
		}
		log.Printf("[downloader] job #%d cancelled", job.ID)
		return
	}

	if err != nil {
		log.Printf("[downloader] job #%d failed: %v", job.ID, err)
		_ = m.store.FailDownloadJob(job.ID, err.Error())
		_ = m.store.EnqueueNotification("error", "Download Failed", fmt.Sprintf("%s: %s", job.Name, err.Error()), fmt.Sprintf("dl-err-%d", job.ID), "/#queue")
		return
	}

	// Calculate resulting folder size and file count.
	var finalWUPPath string
	var totalBytes int64
	var fileCount int

	if !job.DeleteEncrypted {
		finalWUPPath = wupDir
		totalBytes, fileCount, _ = dirStats(wupDir)
	} else if decFinal != "" {
		totalBytes, fileCount, _ = dirStats(decFinal)
	}
	if totalBytes == 0 {
		totalBytes = reporter.Snapshot().BytesTotal
	}

	if err := m.store.CompleteDownloadJob(job.ID, totalBytes, finalWUPPath, decFinal); err != nil {
		log.Printf("[downloader] complete job #%d db error: %v", job.ID, err)
		return
	}
	log.Printf("[downloader] completed job #%d: %s (%d files, %d bytes)", job.ID, job.Name, fileCount, totalBytes)

	// Auto-queue for Wii U FTP worker if enabled and WUP encrypted package exists.
	cfg, cfgErr := m.store.GetSettings()
	queuedFTP := false
	if cfgErr == nil && cfg.FTPAutoQueue && finalWUPPath != "" && fileCount > 0 {
		if _, err := m.store.EnqueueFTPJob(store.EnqueueFTPInput{
			DownloadJobID: job.ID,
			TitleID:       job.TitleID,
			TitleName:     job.Name,
			LocalPath:     finalWUPPath,
			RemoteFolder:  folderName,
			BytesTotal:    totalBytes,
			FilesTotal:    fileCount,
		}); err != nil {
			log.Printf("[downloader] failed auto-queuing FTP job for #%d: %v", job.ID, err)
		} else {
			queuedFTP = true
		}
	}
	srvLabel := m.serverName
	if srvLabel == "" {
		srvLabel = "Server"
	}
	msg := fmt.Sprintf("%s finished downloading to %s.", job.Name, srvLabel)
	if queuedFTP {
		msg = fmt.Sprintf("%s downloaded to %s and queued for Wii U FTP.", job.Name, srvLabel)
	}
	_ = m.store.EnqueueNotification("download_done", "Download Complete", msg, fmt.Sprintf("dl-%d", job.ID), "/#library")
}

func (m *Manager) Pause() {
	m.mu.Lock()
	m.paused = true
	rep := m.activeReporter
	m.mu.Unlock()
	if rep != nil {
		rep.SetPaused(true)
	}
	m.triggerChange()
}

func (m *Manager) Resume() {
	m.mu.Lock()
	m.paused = false
	rep := m.activeReporter
	m.mu.Unlock()
	if rep != nil {
		rep.SetPaused(false)
	}
	m.Notify()
	m.triggerChange()
}

func (m *Manager) IsPaused() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused
}

func (m *Manager) CancelActive() {
	m.mu.Lock()
	rep := m.activeReporter
	m.mu.Unlock()
	if rep != nil {
		rep.SetCancelled()
	}
}

func (m *Manager) CancelJob(id int64) error {
	m.mu.Lock()
	activeID := m.activeJobID
	rep := m.activeReporter
	m.mu.Unlock()

	if activeID == id && rep != nil {
		rep.SetCancelled()
		return nil
	}
	err := m.store.CancelDownloadJob(id)
	m.triggerChange()
	return err
}

// DecryptLibraryJob decrypts an existing WUP download folder into /downloads/decrypted/<folder>
// without deleting the encrypted WUP files.
func (m *Manager) DecryptLibraryJob(ctx context.Context, jobID int64) (string, error) {
	job, err := m.store.GetDownloadJob(jobID)
	if err != nil {
		return "", err
	}
	if job.WUPPath == "" {
		return "", errors.New("no WUP folder stored for this title")
	}
	if st, err := os.Stat(job.WUPPath); err != nil || !st.IsDir() {
		return "", fmt.Errorf("WUP folder not found on disk: %s", job.WUPPath)
	}

	folderName := filepath.Base(job.WUPPath)
	decOut := filepath.Join(m.downloadsDir, "decrypted", folderName)
	if err := os.MkdirAll(decOut, 0o755); err != nil {
		return "", err
	}

	rep := NewWebProgressReporter(job.ID, func(snap ProgressSnapshot) {
		_ = m.store.UpdateDownloadProgress(job.ID, store.DownloadStatusDecrypting, job.BytesTotal, job.BytesTotal, 0, "Decrypting...", snap.DecryptPct)
		m.triggerChange()
	})
	go func() {
		<-ctx.Done()
		rep.SetCancelled()
	}()

	if err := m.decryptFn(job.WUPPath, rep, false, decOut); err != nil {
		_ = m.store.UpdateDownloadProgress(job.ID, store.DownloadStatusCompleted, job.BytesTotal, job.BytesTotal, 0, "", 0)
		m.triggerChange()
		return "", err
	}
	_ = m.store.UpdateDownloadProgress(job.ID, store.DownloadStatusCompleted, job.BytesTotal, job.BytesTotal, 0, "", 100)
	if err := m.store.UpdateDownloadDecryptedPath(job.ID, decOut); err != nil {
		return "", err
	}
	m.triggerChange()
	return decOut, nil
}

// FetchTitleSize returns the total NUS download size for a title, caching results in SQLite.
func (m *Manager) FetchTitleSize(tidHex string, version int) (uint64, error) {
	if version == 0 {
		version = wiiudownloader.VersionLatest
	}
	tid, err := catalog.ParseTitleIDHex(tidHex)
	if err != nil {
		return 0, err
	}
	canonHex := naming.FormatTitleID(tid)
	if sz, ok, err := m.store.GetCachedTitleSize(canonHex, version); err == nil && ok {
		return sz, nil
	}
	sz, err := wiiudownloader.FetchTMDSize(tid, version, m.httpClient)
	if err != nil {
		return 0, err
	}
	_ = m.store.SaveCachedTitleSize(canonHex, version, sz)
	return sz, nil
}

// FetchTitleFiles fetches and caches the decrypted FST file listing for a title.
func (m *Manager) FetchTitleFiles(tidHex string, version int) ([]FileItem, uint64, error) {
	if version == 0 {
		version = wiiudownloader.VersionLatest
	}
	tid, err := catalog.ParseTitleIDHex(tidHex)
	if err != nil {
		return nil, 0, err
	}
	key := fmt.Sprintf("%016X:%d", tid, version)

	m.treeMu.Lock()
	if cached, ok := m.fileTrees[key]; ok && time.Now().Before(cached.expiresAt) {
		cached.expiresAt = time.Now().Add(15 * time.Minute)
		files := cached.files
		total := cached.totalSize
		m.treeMu.Unlock()
		return files, total, nil
	}
	m.treeMu.Unlock()

	tree, err := wiiudownloader.FetchTitleFileTree(tid, version, m.httpClient)
	if err != nil {
		return nil, 0, err
	}

	files := make([]FileItem, 0, len(tree.Files))
	for _, f := range tree.Files {
		files = append(files, FileItem{
			Path: f.Path,
			Size: uint64(f.Size),
		})
	}
	total := tree.TotalSize()

	m.treeMu.Lock()
	if old, ok := m.fileTrees[key]; ok {
		_ = old.tree.Close()
	}
	m.fileTrees[key] = &cachedFileTree{
		tree:      tree,
		files:     files,
		totalSize: total,
		expiresAt: time.Now().Add(15 * time.Minute),
	}
	m.treeMu.Unlock()
	return files, total, nil
}

// DownloadSpecificFiles extracts only the requested file paths from a title into /downloads/files/<SafeFolder>/.
func (m *Manager) DownloadSpecificFiles(tidHex string, version int, paths []string) (string, int, error) {
	if len(paths) == 0 {
		return "", 0, errors.New("no file paths selected")
	}
	if version == 0 {
		version = wiiudownloader.VersionLatest
	}
	tid, err := catalog.ParseTitleIDHex(tidHex)
	if err != nil {
		return "", 0, err
	}

	dto, _, ok := m.catalog.GetByID(tid)
	name := tidHex
	if ok {
		name = dto.Name
	}

	key := fmt.Sprintf("%016X:%d", tid, version)
	m.treeMu.Lock()
	cached := m.fileTrees[key]
	m.treeMu.Unlock()

	var tree *wiiudownloader.TitleFileTree
	closeAfter := false
	if cached != nil && time.Now().Before(cached.expiresAt) {
		tree = cached.tree
	} else {
		tree, err = wiiudownloader.FetchTitleFileTree(tid, version, m.httpClient)
		if err != nil {
			return "", 0, err
		}
		closeAfter = true
	}
	if closeAfter {
		defer tree.Close()
	}

	outDir := filepath.Join(m.downloadsDir, "files", naming.SanitizeFAT32Folder(name, tid))
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", 0, err
	}
	count, err := tree.DownloadFiles(outDir, paths, nil)
	return outDir, count, err
}

func (m *Manager) cleanupTreeCacheLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			m.treeMu.Lock()
			for k, v := range m.fileTrees {
				_ = v.tree.Close()
				delete(m.fileTrees, k)
			}
			m.treeMu.Unlock()
			return
		case <-ticker.C:
			now := time.Now()
			m.treeMu.Lock()
			for k, v := range m.fileTrees {
				if now.After(v.expiresAt) {
					_ = v.tree.Close()
					delete(m.fileTrees, k)
				}
			}
			m.treeMu.Unlock()
		}
	}
}

func dirStats(root string) (int64, int, error) {
	var total int64
	var files int
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		files++
		return nil
	})
	return total, files, err
}
