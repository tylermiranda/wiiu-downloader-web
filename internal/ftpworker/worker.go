package ftpworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/textproto"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jlaffaye/ftp"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
	"github.com/tylermiranda/wiiu-downloader-web/internal/wiiload"
)

var (
	errInteractivePreempt = errors.New("paused for interactive Wii U action")
	errTransferStalled    = errors.New("ftp transfer stalled")
)

const (
	dialTimeout              = 4 * time.Second
	defaultStallTimeout      = 45 * time.Second
	defaultBusyBackoffBase   = 8 * time.Second
	wiiloadPluginPath        = "/fs/vol/external01/wiiu/environments/aroma/plugins/wiiload.wps"
	autoInstallerAppPath     = "/fs/vol/external01/wiiu/apps/WiiUAutoInstaller.wuhb"
	legacyAutoInstallerPath  = "/fs/vol/external01/wiiu/apps/TowerAutoInstaller.wuhb"
	syncAwakeMarkerPath      = "/fs/vol/external01/wiiu/apps/.wiiu-sync-awake"
	serverConfigPath         = "/fs/vol/external01/wiiu/apps/.wiiu-downloader-server.cfg"
	wiiUMenuPackageDir       = "/fs/vol/content/Common/Package"
	wiiUMenuMarkerFile       = "Men.pack"
	manifestFilename         = ".wiiu-autoinstall.cfg"
	resultFilename           = ".wiiu-autoinstall-result.cfg"
	legacyResultFilename     = ".tower-autoinstall-result.cfg"
	maxBackgroundStagedJobs  = 3
	maxBackgroundStagedBytes = 12 * 1024 * 1024 * 1024 // 12 GiB max uninstalled backlog on SD while playing
	minSDFreeFloorBytes      = 10 * 1024 * 1024 * 1024 // Always keep >= 10 GiB free headroom on Wii U SD
)

var bracketTitleIDRe = regexp.MustCompile(`\[([0-9A-Fa-f]{16})\]`)

// SendWiiloadFunc allows unit tests to intercept wiiload TCP launches.
type SendWiiloadFunc func(ctx context.Context, host string, port int, payload []byte) error

// Worker runs as a standalone background process that monitors the Wii U's FTP server
// (Aroma FTPiiU Everywhere), uploads queued WUP Installer packages, and optionally
// launches Wii U Auto-Installer over wiiload to install them directly to USB.
type Worker struct {
	store               *store.Store
	downloadsDir        string
	serverName          string
	sendWiiloadFn       SendWiiloadFunc
	nowFn               func() time.Time
	stallTimeout        time.Duration
	busyBackoffBase     time.Duration
	consecutiveBusy     int
	backoffUntil        time.Time
	menuIdleSince       time.Time
	lastInstallLaunchAt time.Time
	lastStallCheckAt    time.Time
	installStalledUntil time.Time
}

func New(st *store.Store, downloadsDir string) *Worker {
	return &Worker{
		store:           st,
		downloadsDir:    downloadsDir,
		serverName:      "Server",
		sendWiiloadFn:   wiiload.SendBytes,
		nowFn:           time.Now,
		stallTimeout:    defaultStallTimeout,
		busyBackoffBase: defaultBusyBackoffBase,
	}
}

func (w *Worker) SetServerName(name string) {
	if s := strings.TrimSpace(name); s != "" {
		w.serverName = s
	}
}

func (w *Worker) now() time.Time {
	if w.nowFn != nil {
		return w.nowFn()
	}
	return time.Now()
}

// Run blocks until ctx is cancelled, continuously handling probes, plugin installs,
// presence checks, queued FTP transfers, and USB auto-install triggers.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.store.ResetInterruptedFTPJobs(); err != nil {
		return fmt.Errorf("reset interrupted ftp jobs: %w", err)
	}
	if n, err := w.store.RecoverStaleInstallingJobs(3*time.Minute, "Previous USB install did not complete — waiting for Wii U Menu"); err == nil && n > 0 {
		log.Printf("[ftp-worker] recovered %d stale 'installing' job(s) back to waiting_menu", n)
	}
	_ = w.store.UpdateWorkerHeartbeat(false, 0, "FTP worker started", false)

	var lastProbeAt time.Time
	var lastOnline bool

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return nil
		}

		cfg, err := w.store.GetSettings()
		if err != nil {
			log.Printf("[ftp-worker] read settings error: %v", err)
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				continue
			}
		}

		// 1. Handle interactive "Test Connection" probe requests from Web UI (<1s latency).
		if reqID, err := w.store.GetPendingProbeRequest(); err == nil && reqID != "" {
			res := w.Probe(ctx, reqID, cfg)
			_ = w.store.SaveFTPProbeResult(res)
			lastOnline = res.Success
			lastProbeAt = time.Now()
			msg := res.Message
			if res.Success {
				msg = fmt.Sprintf("Wii U online (%d ms)", res.LatencyMS)
			}
			_ = w.store.UpdateWorkerHeartbeat(res.Success, 0, msg, true)
		}

		// 2. Handle one-click "Install Wiiload Plugin to Wii U SD" request from Web UI.
		if reqID, err := w.store.GetPendingWiiloadInstallRequest(); err == nil && reqID != "" {
			res := w.InstallWiiloadPlugin(ctx, reqID, cfg)
			_ = w.store.SaveWiiloadInstallResult(res)
		}

		// 2b. Handle direct SD card actions ("Install SD folder(s) to USB", "Clean ._ junk files").
		// When Direct HTTP Pull (Keep-Awake Sync Mode) is active, wiiu-web dispatches scan/uninstall/install
		// straight over HTTP without touching ftpiiu_plugin!
		syncPullActive := w.store.IsSyncPullActive(35 * time.Second)
		if reqID, payload, err := w.store.GetPendingSDAction(); err == nil && reqID != "" {
			httpHandled := payload.Action == "scan_storage" || payload.Action == "uninstall_usb_titles" || payload.Action == "install_sd_folders"
			if !(syncPullActive && httpHandled) {
				res, launched := w.HandleSDAction(ctx, reqID, payload, cfg)
				_ = w.store.SaveSDActionResult(res)
				if launched {
					w.lastInstallLaunchAt = w.now()
					w.lastStallCheckAt = time.Time{}
					lastProbeAt = time.Now()
				}
			}
		}

		// Stand completely clear of ftpiiu_plugin while WiiUAutoInstaller is pulling directly over HTTP!
		if syncPullActive {
			ws, _ := w.store.GetWorkerState()
			msg := ws.StatusMessage
			if msg == "" {
				msg = "Keep-Awake Sync Mode (Direct HTTP Pull active)"
			}
			_ = w.store.UpdateWorkerHeartbeat(true, ws.ActiveFTPJobID, msg, false)
			lastOnline = true
			lastProbeAt = time.Now()
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				continue
			}
		} else {
			// If a Direct HTTP Pull dropped unexpectedly (e.g. console power loss) leaving a job in
			// 'transferring' with no active FTP worker upload, recover it once the heartbeat expires.
			if ws, err := w.store.GetWorkerState(); err == nil && ws.SyncPullSeenAt != "" {
				if seenAt, err := time.Parse(time.RFC3339, ws.SyncPullSeenAt); err == nil && time.Since(seenAt) > 50*time.Second {
					_ = w.store.ResetInterruptedFTPJobs()
				}
			}
		}

		// Respect post-stall / 450-busy backoff before re-dialing ftpiiu_plugin.
		if !w.backoffUntil.IsZero() && w.now().Before(w.backoffUntil) {
			ws, _ := w.store.GetWorkerState()
			_ = w.store.UpdateWorkerHeartbeat(ws.WiiUOnline, 0, ws.StatusMessage, false)
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				continue
			}
		}

		// 3. If FTP disabled or host unconfigured, stay alive and report cleanly.
		host := strings.TrimSpace(cfg.FTPHost)
		if !cfg.FTPEnabled {
			lastOnline = false
			_ = w.store.UpdateWorkerHeartbeat(false, 0, "FTP sync paused in Settings", false)
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				continue
			}
		}
		if host == "" {
			lastOnline = false
			_ = w.store.UpdateWorkerHeartbeat(false, 0, "Set your Wii U IP in Settings to enable auto-FTP", false)
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				continue
			}
		}

		pollInterval := time.Duration(cfg.FTPPollIntervalSec) * time.Second
		if pollInterval < 5*time.Second {
			pollInterval = 5 * time.Second
		}

		hasActiveInstall, _ := w.store.HasActiveInstallJobs(3 * time.Minute)
		if !hasActiveInstall {
			if n, err := w.store.RecoverStaleInstallingJobs(3*time.Minute, "Previous USB install did not finish — waiting for Wii U Menu"); err == nil && n > 0 {
				log.Printf("[ftp-worker] recovered %d timed-out 'installing' job(s) back to waiting_menu", n)
			}
		}
		hasJobs, _ := w.store.HasQueuedFTPJobs()
		hasPendingInstalls, _ := w.store.HasPendingInstallJobs()
		dueForCheck := lastProbeAt.IsZero() || time.Since(lastProbeAt) >= pollInterval
		inInstallCooldown := !w.lastInstallLaunchAt.IsZero() && w.now().Sub(w.lastInstallLaunchAt) < 20*time.Second

		// NEVER run concurrent FTP uploads or duplicate wiiload launches while WiiUAutoInstaller is actively installing!
		if hasActiveInstall {
			w.menuIdleSince = time.Time{}
			// Detect silent wiiload refusal (e.g. Wii U on User Select -> NO_ACTIVE_ACCOUNT) within ~45s
			// instead of leaving jobs stuck for 3 minutes and piling more games onto SD.
			if !w.lastInstallLaunchAt.IsZero() && w.now().Sub(w.lastInstallLaunchAt) >= 45*time.Second &&
				(w.lastStallCheckAt.IsZero() || w.now().Sub(w.lastStallCheckAt) >= 15*time.Second) {
				w.lastStallCheckAt = w.now()
				w.checkStalledInstallLaunch(ctx, cfg)
			} else {
				ws, _ := w.store.GetWorkerState()
				msg := ws.StatusMessage
				if !strings.Contains(strings.ToLower(msg), "install") {
					msg = "Wii U USB install in progress (FTP paused to protect SD card)"
				}
				_ = w.store.UpdateWorkerHeartbeat(true, 0, msg, false)
			}
		} else if hasPendingInstalls && cfg.AutoInstallEnabled && (lastOnline || dueForCheck) && !inInstallCooldown {
			launched := w.maybeTriggerUSBInstall(ctx, cfg)
			lastProbeAt = time.Now()
			if !launched && hasJobs && w.menuIdleSince.IsZero() && !w.now().Before(w.installStalledUntil) {
				// User is actively playing a game (not on Wii U Menu): safe to pre-stage up to SD cap.
				if blocked, reason := w.sdStagingBlockReason(cfg); blocked {
					_ = w.store.UpdateWorkerHeartbeat(lastOnline, 0, reason, false)
				} else {
					online := w.runTransferBatch(ctx, cfg)
					lastOnline = online
					lastProbeAt = time.Now()
					if w.hasPendingInteractiveRequest() {
						continue
					}
				}
			}
		} else if hasJobs && (lastOnline || dueForCheck) && !inInstallCooldown {
			if blocked, reason := w.sdStagingBlockReason(cfg); blocked {
				if dueForCheck {
					online, _ := w.quickCheck(ctx, cfg)
					lastOnline = online
					lastProbeAt = time.Now()
				}
				_ = w.store.UpdateWorkerHeartbeat(lastOnline, 0, reason, false)
			} else {
				online := w.runTransferBatch(ctx, cfg)
				lastOnline = online
				lastProbeAt = time.Now()
				if w.hasPendingInteractiveRequest() {
					continue
				}
				if online && cfg.AutoInstallEnabled {
					_ = w.maybeTriggerUSBInstall(ctx, cfg)
				}
			}
		} else if dueForCheck && !inInstallCooldown {
			online, msg := w.quickCheck(ctx, cfg)
			lastOnline = online
			lastProbeAt = time.Now()
			_ = w.store.UpdateWorkerHeartbeat(online, 0, msg, true)
		} else {
			// Refresh worker_alive_at without overwriting wiiu_online or status message.
			ws, _ := w.store.GetWorkerState()
			_ = w.store.UpdateWorkerHeartbeat(ws.WiiUOnline, 0, ws.StatusMessage, false)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

type ftpConnTracker struct {
	mu      sync.Mutex
	aborted bool
	conns   map[net.Conn]struct{}
}

func newFTPConnTracker() *ftpConnTracker {
	return &ftpConnTracker{conns: make(map[net.Conn]struct{})}
}

func (t *ftpConnTracker) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(dialCtx, network, address)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.aborted {
		t.mu.Unlock()
		_ = c.Close()
		return nil, errInteractivePreempt
	}
	t.conns[c] = struct{}{}
	t.mu.Unlock()
	return &trackedConn{Conn: c, tracker: t}, nil
}

func (t *ftpConnTracker) remove(c net.Conn) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

func (t *ftpConnTracker) AbortAll() {
	t.mu.Lock()
	t.aborted = true
	list := make([]net.Conn, 0, len(t.conns))
	for c := range t.conns {
		list = append(list, c)
	}
	t.conns = make(map[net.Conn]struct{})
	t.mu.Unlock()
	now := time.Now()
	for _, c := range list {
		_ = c.SetDeadline(now)
		_ = c.Close()
	}
}

func (t *ftpConnTracker) IsAborted() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.aborted
}

type trackedConn struct {
	net.Conn
	tracker *ftpConnTracker
}

func (tc *trackedConn) Close() error {
	tc.tracker.remove(tc.Conn)
	return tc.Conn.Close()
}

func (w *Worker) dialFTP(ctx context.Context, cfg store.Settings) (*ftp.ServerConn, error) {
	return w.dialFTPWithTracker(ctx, cfg, nil)
}

func (w *Worker) dialFTPWithTracker(ctx context.Context, cfg store.Settings, tracker *ftpConnTracker) (*ftp.ServerConn, error) {
	addr := net.JoinHostPort(strings.TrimSpace(cfg.FTPHost), fmt.Sprintf("%d", cfg.FTPPort))
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	// Disable EPSV so Aroma FTPiiU Everywhere uses classic IPv4 PASV reliably,
	// and allow generous data-close timeout for large .app flushes to SD FAT32.
	opts := []ftp.DialOption{
		ftp.DialWithContext(dialCtx),
		ftp.DialWithDisabledEPSV(true),
		ftp.DialWithShutTimeout(30 * time.Second),
	}
	if tracker != nil {
		opts = append(opts, ftp.DialWithDialFunc(func(network, address string) (net.Conn, error) {
			return tracker.Dial(ctx, network, address)
		}))
	}
	conn, err := ftp.Dial(addr, opts...)
	if err != nil {
		return nil, err
	}
	user := cfg.FTPUser
	if user == "" {
		user = "anonymous"
	}
	if err := conn.Login(user, cfg.FTPPass); err != nil {
		_ = conn.Quit()
		return nil, fmt.Errorf("ftp login failed: %w", err)
	}
	return conn, nil
}

func (w *Worker) detectCapabilities(conn *ftp.ServerConn) (wiiloadInstalled bool, autoInstallerInstalled bool, autoInstallerUpToDate bool, onWiiUMenu bool, syncAwakeActive bool) {
	wiiloadInstalled = fileExists(conn, wiiloadPluginPath)
	if sz, err := conn.FileSize(autoInstallerAppPath); err == nil && sz > 0 {
		autoInstallerInstalled = true
		autoInstallerUpToDate = sz == int64(len(embeddedAutoInstallerWUHB))
	}
	onWiiUMenu = checkOnWiiUMenu(conn)
	if onWiiUMenu {
		// Clean up any stale Keep-Awake Sync marker left behind by a hard power-off.
		if fileExists(conn, syncAwakeMarkerPath) {
			_ = deleteFile(conn, syncAwakeMarkerPath)
		}
		if w.menuIdleSince.IsZero() {
			w.menuIdleSince = w.now()
		}
	} else {
		w.menuIdleSince = time.Time{}
		syncAwakeActive = fileExists(conn, syncAwakeMarkerPath)
	}
	_ = w.store.UpdateWorkerCapabilities(wiiloadInstalled, autoInstallerInstalled, autoInstallerUpToDate, onWiiUMenu || syncAwakeActive)
	return wiiloadInstalled, autoInstallerInstalled, autoInstallerUpToDate, onWiiUMenu, syncAwakeActive
}

// checkOnWiiUMenu checks whether the active Wii U title's content mount contains
// /fs/vol/content/Common/Package/Men.pack. Uses CWD + LIST because ftpiiu_plugin
// returns 550 on SIZE for files under the virtual /fs/vol/content mount.
func checkOnWiiUMenu(conn *ftp.ServerConn) bool {
	if !dirExists(conn, wiiUMenuPackageDir) {
		return false
	}
	entries, err := conn.List(wiiUMenuPackageDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name == wiiUMenuMarkerFile {
			return true
		}
	}
	return false
}

func (w *Worker) reconcileResultFile(conn *ftp.ServerConn, remoteBase string) {
	base := strings.TrimRight(remoteBase, "/")
	for _, fn := range []string{resultFilename, legacyResultFilename} {
		w.reconcileSingleResultFile(conn, base+"/"+fn)
	}
}

func (w *Worker) reconcileSingleResultFile(conn *ftp.ServerConn, resPath string) {
	if !fileExists(conn, resPath) {
		return
	}
	resp, err := conn.Retr(resPath)
	if err != nil {
		return
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp, 1<<20))
	_ = resp.Close()
	if readErr != nil {
		return
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) < 3 {
			continue
		}
		jobID, _ := strconv.ParseInt(parts[0], 10, 64)
		folder := parts[1]
		status := parts[2]
		errMsg := ""
		if len(parts) >= 4 {
			errMsg = parts[3]
		}
		if status == store.InstallStatusInstalled || status == store.InstallStatusFailed {
			prevStatus := ""
			titleLabel := folder
			if jobID > 0 {
				if existing, err := w.store.GetFTPJob(jobID); err == nil {
					prevStatus = existing.InstallStatus
					if existing.TitleName != "" {
						titleLabel = existing.TitleName
					}
				}
			}
			_ = w.store.ReportInstallProgress(jobID, folder, status, 0, 0, errMsg)
			if status == store.InstallStatusInstalled && prevStatus != store.InstallStatusInstalled {
				_ = w.store.EnqueueNotification("install_done", "Installed to Wii U USB", fmt.Sprintf("%s is installed on your Wii U USB drive.", titleLabel), fmt.Sprintf("inst-%d-%s", jobID, folder), "/#library")
			} else if status == store.InstallStatusFailed && prevStatus != store.InstallStatusFailed {
				_ = w.store.EnqueueNotification("error", "Wii U USB Install Failed", fmt.Sprintf("%s: %s", titleLabel, errMsg), fmt.Sprintf("inst-err-%d-%s", jobID, folder), "/#library")
			}
			log.Printf("[ftp-worker] reconciled SD install result: job=%d folder=%q status=%s err=%q", jobID, folder, status, errMsg)
		}
	}
	_ = deleteFile(conn, resPath)
}

// scanStagedFolders lists the Wii U SD /install/ directory over FTP, records all real WUP
// folders (plus macOS ._ AppleDouble junk files), and persists the snapshot into worker_state.
func (w *Worker) scanStagedFolders(conn *ftp.ServerConn, remoteBase string) store.SDStagedSnapshot {
	snap := store.SDStagedSnapshot{
		Folders:   make([]store.SDStagedFolder, 0),
		JunkFiles: make([]string, 0),
		ScannedAt: time.Now().UTC().Format(time.RFC3339),
	}
	entries, err := conn.List(remoteBase)
	if err != nil {
		return snap
	}
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
			continue
		}
		if strings.HasPrefix(name, "._") {
			snap.JunkFiles = append(snap.JunkFiles, name)
			continue
		}
		if strings.HasPrefix(name, ".") {
			continue
		}
		if e.Type == ftp.EntryTypeFolder {
			tid := ""
			if m := bracketTitleIDRe.FindStringSubmatch(name); len(m) == 2 {
				tid = strings.ToUpper(m[1])
			}
			snap.Folders = append(snap.Folders, store.SDStagedFolder{
				Folder:  name,
				TitleID: tid,
			})
		}
	}
	sort.Slice(snap.Folders, func(i, j int) bool {
		return strings.ToLower(snap.Folders[i].Folder) < strings.ToLower(snap.Folders[j].Folder)
	})
	sort.Strings(snap.JunkFiles)
	_ = w.store.SaveSDStagedSnapshot(snap)
	return snap
}

func (w *Worker) quickCheck(ctx context.Context, cfg store.Settings) (bool, string) {
	start := time.Now()
	conn, err := w.dialFTP(ctx, cfg)
	if err != nil {
		w.menuIdleSince = time.Time{}
		return false, fmt.Sprintf("Wii U offline (%s:%d)", cfg.FTPHost, cfg.FTPPort)
	}
	defer conn.Quit()
	remoteBase := effectiveRemoteBase(cfg)
	w.detectCapabilities(conn)
	w.syncServerConfig(conn, cfg)
	w.reconcileResultFile(conn, remoteBase)
	w.scanStagedFolders(conn, remoteBase)
	return true, fmt.Sprintf("Wii U online (%d ms)", time.Since(start).Milliseconds())
}

// Probe performs an interactive connection & SD card path test against the configured Wii U FTP server.
func (w *Worker) Probe(ctx context.Context, reqID string, cfg store.Settings) store.FTPProbeResult {
	res := store.FTPProbeResult{
		RequestID: reqID,
		Host:      strings.TrimSpace(cfg.FTPHost),
		Port:      cfg.FTPPort,
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if res.Host == "" {
		res.Message = "No Wii U FTP host configured."
		return res
	}

	start := time.Now()
	conn, err := w.dialFTP(ctx, cfg)
	if err != nil {
		res.LatencyMS = time.Since(start).Milliseconds()
		res.Message = fmt.Sprintf("Could not reach %s:%d — %v", res.Host, res.Port, err)
		return res
	}
	defer conn.Quit()
	res.LatencyMS = time.Since(start).Milliseconds()

	wiiloadOK, autoInstOK, autoUpToDate, onMenu, syncAwake := w.detectCapabilities(conn)
	res.WiiloadInstalled = wiiloadOK
	res.AutoInstallerInstalled = autoInstOK
	res.AutoInstallerUpToDate = autoUpToDate
	res.OnWiiUMenu = onMenu || syncAwake
	remoteBase := effectiveRemoteBase(cfg)
	w.reconcileResultFile(conn, remoteBase)
	w.scanStagedFolders(conn, remoteBase)

	candidates := uniquePaths([]string{
		cfg.FTPRemoteDir,
		"/fs/vol/external01/install",
		"/sd/install",
	})
	res.CheckedPaths = candidates

	extra := ""
	if wiiloadOK && autoUpToDate {
		if syncAwake {
			extra = " · Keep-Awake Sync Mode active"
		} else if onMenu {
			extra = " · wiiload.wps & WiiUAutoInstaller ready (on Wii U Menu)"
		} else {
			extra = " · wiiload.wps & WiiUAutoInstaller ready"
		}
	} else if wiiloadOK {
		extra = " · wiiload.wps found (click 1-Click Install to install/update WiiUAutoInstaller.wuhb)"
	} else {
		extra = " · wiiload.wps & WiiUAutoInstaller not installed yet"
	}

	for _, cand := range candidates {
		if dirExists(conn, cand) {
			res.Success = true
			res.DetectedPath = cand
			res.Message = fmt.Sprintf("Connected to Wii U FTP (%d ms). Found %s%s", res.LatencyMS, cand, extra)
			return res
		}
		parent := path.Dir(strings.TrimRight(cand, "/"))
		if parent != "/" && parent != "." && dirExists(conn, parent) {
			res.Success = true
			res.DetectedPath = cand
			res.Message = fmt.Sprintf("Connected to Wii U FTP (%d ms). SD root %s is accessible; %s will be created automatically.%s", res.LatencyMS, parent, cand, extra)
			return res
		}
	}

	res.Success = true
	res.DetectedPath = cfg.FTPRemoteDir
	res.Message = fmt.Sprintf("Connected to Wii U FTP (%d ms), but standard SD roots were not listed. Verify your remote path (%s).%s", res.LatencyMS, cfg.FTPRemoteDir, extra)
	return res
}

// InstallWiiloadPlugin uploads official wiiload.wps v0.2.5 and WiiUAutoInstaller.wuhb onto the Wii U SD card over FTPiiU.
func (w *Worker) InstallWiiloadPlugin(ctx context.Context, reqID string, cfg store.Settings) store.ActionResult {
	res := store.ActionResult{
		RequestID: reqID,
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if strings.TrimSpace(cfg.FTPHost) == "" {
		res.Message = "Configure your Wii U IP first."
		return res
	}
	conn, err := w.dialFTP(ctx, cfg)
	if err != nil {
		res.Message = fmt.Sprintf("Wii U FTP unreachable (%s:%d): %v", cfg.FTPHost, cfg.FTPPort, err)
		return res
	}
	defer conn.Quit()

	wiiloadAlreadyPresent := fileExists(conn, wiiloadPluginPath)

	if err := ensureRemoteDir(conn, path.Dir(wiiloadPluginPath)); err != nil {
		res.Message = fmt.Sprintf("Could not access Aroma plugins directory: %v", err)
		return res
	}
	if err := conn.Stor(wiiloadPluginPath, bytes.NewReader(embeddedWiiloadWPS)); err != nil {
		res.Message = fmt.Sprintf("Failed uploading wiiload.wps: %v", err)
		return res
	}
	if sz, err := conn.FileSize(wiiloadPluginPath); err != nil || sz != int64(len(embeddedWiiloadWPS)) {
		res.Message = fmt.Sprintf("wiiload.wps size verification failed (got %d, want %d)", sz, len(embeddedWiiloadWPS))
		return res
	}

	// Upload and verify WiiUAutoInstaller.wuhb into /wiiu/apps/ so it appears on the Wii U Menu.
	if err := ensureRemoteDir(conn, path.Dir(autoInstallerAppPath)); err != nil {
		res.Message = fmt.Sprintf("Could not access Wii U apps directory: %v", err)
		return res
	}
	if err := conn.Stor(autoInstallerAppPath, bytes.NewReader(embeddedAutoInstallerWUHB)); err != nil {
		res.Message = fmt.Sprintf("Failed uploading WiiUAutoInstaller.wuhb: %v", err)
		return res
	}
	if sz, err := conn.FileSize(autoInstallerAppPath); err != nil || sz != int64(len(embeddedAutoInstallerWUHB)) {
		res.Message = fmt.Sprintf("WiiUAutoInstaller.wuhb size verification failed (got %d, want %d)", sz, len(embeddedAutoInstallerWUHB))
		return res
	}
	// Clean up legacy TowerAutoInstaller.wuhb if upgrading from an older installation.
	if fileExists(conn, legacyAutoInstallerPath) {
		_ = deleteFile(conn, legacyAutoInstallerPath)
	}
	w.syncServerConfig(conn, cfg)

	w.detectCapabilities(conn)
	res.Success = true
	if wiiloadAlreadyPresent {
		res.Message = "Updated WiiUAutoInstaller.wuhb & wiiload.wps on your Wii U SD card (verified). Ready to use immediately!"
	} else {
		res.Message = "Installed wiiload.wps + WiiUAutoInstaller.wuhb to your Wii U SD card (verified). Reboot your Wii U once so Aroma loads wiiload."
	}
	log.Printf("[ftp-worker] %s", res.Message)
	return res
}

func (w *Worker) hasPendingInteractiveRequest() bool {
	if reqID, _, err := w.store.GetPendingSDAction(); err == nil && reqID != "" {
		return true
	}
	if reqID, err := w.store.GetPendingProbeRequest(); err == nil && reqID != "" {
		return true
	}
	if reqID, err := w.store.GetPendingWiiloadInstallRequest(); err == nil && reqID != "" {
		return true
	}
	return false
}

// HandleSDAction executes interactive SD card requests from the Web UI:
// - "clean_sd_junk": removes macOS AppleDouble (._*) files from /fs/vol/external01/install/
// - "install_sd_folders": triggers Wii U Auto-Installer over wiiload for explicit SD folder(s)
// - "delete_sd_folder": recursively deletes staged SD folder(s) over FTP
// - "scan_storage": runs fast USB/SD storage & USB title inventory scan over wiiload
// - "uninstall_usb_titles": safely uninstalls USB-only game/update/DLC titles (saves preserved)
func (w *Worker) HandleSDAction(ctx context.Context, reqID string, payload store.SDActionPayload, cfg store.Settings) (store.ActionResult, bool) {
	res := store.ActionResult{
		RequestID: reqID,
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if payload.RequestedAt != "" {
		if reqAt, err := time.Parse(time.RFC3339, payload.RequestedAt); err == nil && time.Since(reqAt) > 30*time.Second {
			res.Message = "Request expired before worker could run it — please tap again."
			log.Printf("[ftp-worker] expired stale SD action %q (%s)", payload.Action, reqID)
			return res, false
		}
	}
	if strings.TrimSpace(cfg.FTPHost) == "" {
		res.Message = "Configure your Wii U IP in Settings first."
		return res, false
	}

	conn, err := w.dialFTP(ctx, cfg)
	if err != nil {
		res.Message = fmt.Sprintf("Wii U FTP unreachable (%s:%d): %v", cfg.FTPHost, cfg.FTPPort, err)
		return res, false
	}

	remoteBase := effectiveRemoteBase(cfg)
	wiiloadOK, _, _, onMenu, syncAwake := w.detectCapabilities(conn)
	w.reconcileResultFile(conn, remoteBase)
	snap := w.scanStagedFolders(conn, remoteBase)

	switch payload.Action {
	case "clean_sd_junk":
		defer conn.Quit()
		removed := 0
		for _, junk := range snap.JunkFiles {
			if !strings.HasPrefix(junk, "._") || strings.ContainsAny(junk, "/\\") {
				continue
			}
			if err := deleteFile(conn, remoteBase+"/"+junk); err == nil {
				removed++
			}
		}
		w.scanStagedFolders(conn, remoteBase)
		res.Success = true
		if removed == 0 {
			res.Message = "No macOS ._ junk files found on Wii U SD card."
		} else {
			res.Message = fmt.Sprintf("Cleaned %d macOS ._ junk file(s) from %s.", removed, remoteBase)
		}
		log.Printf("[ftp-worker] %s", res.Message)
		return res, false

	case "install_sd_folders":
		w.installStalledUntil = time.Time{}
		if !syncAwake && !wiiloadOK {
			_ = conn.Quit()
			res.Message = "wiiload.wps is not installed on your Wii U yet — install it from Settings first."
			return res, false
		}
		if cfg.AutoInstallOnlyOnMenu && !onMenu && !syncAwake {
			_ = conn.Quit()
			res.Message = "Your Wii U is not on the Wii U Home Menu or Keep-Awake Sync Mode. Return to the Home Menu, then tap Install to USB again."
			return res, false
		}

		// Match against existing FTP jobs so live progress/status updates in Library automatically,
		// and never try to install a folder that is actively mid-transfer over FTP.
		allFTPJobs, _ := w.store.ListFTPJobs()
		jobByFolder := make(map[string]store.FTPJob)
		transferringFolders := make(map[string]struct{})
		for _, fj := range allFTPJobs {
			key := strings.ToLower(fj.RemoteFolder)
			if _, exists := jobByFolder[key]; !exists {
				jobByFolder[key] = fj
			}
			if fj.Status == store.FTPStatusTransferring {
				transferringFolders[key] = struct{}{}
			}
		}

		// Verify target folders exist on SD and prevent path traversal.
		stagedSet := make(map[string]store.SDStagedFolder, len(snap.Folders))
		for _, sf := range snap.Folders {
			stagedSet[sf.Folder] = sf
		}
		var targets []string
		if payload.All {
			for _, sf := range snap.Folders {
				if _, busy := transferringFolders[strings.ToLower(sf.Folder)]; busy {
					continue
				}
				targets = append(targets, sf.Folder)
			}
		} else {
			seen := make(map[string]struct{})
			for _, f := range payload.Folders {
				f = strings.TrimSpace(f)
				if f == "" || strings.Contains(f, "/") || strings.Contains(f, "\\") || strings.Contains(f, "..") || strings.HasPrefix(f, ".") {
					continue
				}
				if _, ok := stagedSet[f]; !ok {
					continue
				}
				if _, busy := transferringFolders[strings.ToLower(f)]; busy {
					continue
				}
				if _, dup := seen[f]; dup {
					continue
				}
				seen[f] = struct{}{}
				targets = append(targets, f)
			}
		}
		if len(targets) == 0 {
			_ = conn.Quit()
			res.Message = "No ready-to-install folders found in " + remoteBase + " (folder may still be uploading)."
			return res, false
		}

		cbHost, cbPort := parseCallbackURL(cfg.CallbackURL)
		var mb strings.Builder
		if w.serverName != "" {
			fmt.Fprintf(&mb, "server_name=%s\n", strings.NewReplacer("\n", " ", "\r", " ").Replace(w.serverName))
		}
		if cbHost != "" && cbPort > 0 {
			fmt.Fprintf(&mb, "callback_host=%s\n", cbHost)
			fmt.Fprintf(&mb, "callback_port=%d\n", cbPort)
		}
		if cfg.AutoInstallDeleteSD {
			mb.WriteString("delete_sd=1\n")
		} else {
			mb.WriteString("delete_sd=0\n")
		}

		var matchedJobs []store.FTPJob
		for _, folder := range targets {
			var jid int64
			titleName := folder
			if fj, ok := jobByFolder[strings.ToLower(folder)]; ok {
				jid = fj.ID
				if fj.TitleName != "" {
					titleName = fj.TitleName
				}
				matchedJobs = append(matchedJobs, fj)
			}
			safeTitle := strings.NewReplacer("|", " ", "\n", " ", "\r", " ").Replace(titleName)
			fmt.Fprintf(&mb, "job=%d|%s|%s\n", jid, folder, safeTitle)
		}
		mb.WriteString("#END\n")

		manifestRemote := remoteBase + "/" + manifestFilename
		if err := conn.Stor(manifestRemote, strings.NewReader(mb.String())); err != nil {
			_ = conn.Quit()
			res.Message = fmt.Sprintf("Failed writing install manifest to Wii U SD: %v", err)
			return res, false
		}
		_ = conn.Quit()
		time.Sleep(250 * time.Millisecond)

		if syncAwake {
			log.Printf("[ftp-worker] dispatched direct SD install to Keep-Awake Sync Mode for %d folder(s)", len(targets))
		} else {
			log.Printf("[ftp-worker] direct SD install via wiiload (%s:%d) for %d folder(s)", cfg.FTPHost, cfg.WiiloadPort, len(targets))
			if err := w.sendWiiloadFn(ctx, strings.TrimSpace(cfg.FTPHost), cfg.WiiloadPort, embeddedAutoInstallerWUHB); err != nil {
				res.Message = fmt.Sprintf("Could not reach wiiload on port %d: %v", cfg.WiiloadPort, err)
				return res, false
			}
		}

		for _, fj := range matchedJobs {
			_ = w.store.UpdateInstallStatus(fj.ID, store.InstallStatusInstalling, 0, fj.BytesTotal, "")
		}
		_ = w.store.UpdateWorkerHeartbeat(true, 0, fmt.Sprintf("Installing %d SD title(s) to Wii U USB...", len(targets)), true)
		res.Success = true
		if len(targets) == 1 {
			res.Message = fmt.Sprintf("Launched USB install on Wii U for %s", targets[0])
		} else {
			res.Message = fmt.Sprintf("Launched USB install on Wii U for %d staged titles", len(targets))
		}
		return res, true

	case "delete_sd_folder":
		defer conn.Quit()
		allFTPJobs, _ := w.store.ListFTPJobs()
		transferringFolders := make(map[string]struct{})
		for _, fj := range allFTPJobs {
			if fj.Status == store.FTPStatusTransferring {
				transferringFolders[strings.ToLower(fj.RemoteFolder)] = struct{}{}
			}
		}
		stagedSet := make(map[string]struct{}, len(snap.Folders))
		for _, sf := range snap.Folders {
			stagedSet[sf.Folder] = struct{}{}
		}
		deleted := 0
		var failedFolders []string
		for _, f := range payload.Folders {
			f = strings.TrimSpace(f)
			if f == "" || strings.Contains(f, "/") || strings.Contains(f, "\\") || strings.Contains(f, "..") || strings.HasPrefix(f, ".") {
				continue
			}
			if _, ok := stagedSet[f]; !ok {
				continue
			}
			if _, busy := transferringFolders[strings.ToLower(f)]; busy {
				failedFolders = append(failedFolders, f+" (currently uploading)")
				continue
			}
			if err := removeRemoteDirRecursive(conn, remoteBase+"/"+f); err != nil {
				failedFolders = append(failedFolders, fmt.Sprintf("%s (%v)", f, err))
			} else {
				deleted++
			}
		}
		w.scanStagedFolders(conn, remoteBase)
		if deleted == 0 && len(failedFolders) > 0 {
			res.Message = "Failed deleting SD folder(s): " + strings.Join(failedFolders, "; ")
			return res, false
		}
		if deleted == 0 {
			res.Message = "Selected folder was not found in " + remoteBase + " on the Wii U SD card."
			return res, false
		}
		res.Success = true
		if len(failedFolders) > 0 {
			res.Message = fmt.Sprintf("Deleted %d folder(s) from Wii U SD card (%d skipped: %s)", deleted, len(failedFolders), strings.Join(failedFolders, "; "))
		} else {
			res.Message = fmt.Sprintf("Deleted %d folder(s) from Wii U SD card.", deleted)
		}
		log.Printf("[ftp-worker] %s", res.Message)
		return res, false

	case "scan_storage":
		if !syncAwake && !wiiloadOK {
			_ = conn.Quit()
			res.Message = "wiiload.wps is not installed on your Wii U yet — install it from Settings first."
			return res, false
		}
		if cfg.AutoInstallOnlyOnMenu && !onMenu && !syncAwake {
			_ = conn.Quit()
			res.Message = "Your Wii U is not on the Wii U Home Menu or Keep-Awake Sync Mode. Return to the Home Menu, then tap Scan Storage again."
			return res, false
		}
		cbHost, cbPort := parseCallbackURL(cfg.CallbackURL)
		var mb strings.Builder
		mb.WriteString("mode=scan\n")
		if w.serverName != "" {
			fmt.Fprintf(&mb, "server_name=%s\n", strings.NewReplacer("\n", " ", "\r", " ").Replace(w.serverName))
		}
		lbl := strings.TrimSpace(payload.TriggerLabel)
		if lbl == "" {
			lbl = "Manual storage scan"
		}
		fmt.Fprintf(&mb, "trigger_label=%s\n", strings.NewReplacer("\n", " ", "\r", " ").Replace(lbl))
		if cbHost != "" && cbPort > 0 {
			fmt.Fprintf(&mb, "callback_host=%s\n", cbHost)
			fmt.Fprintf(&mb, "callback_port=%d\n", cbPort)
		}
		mb.WriteString("#END\n")
		manifestRemote := remoteBase + "/" + manifestFilename
		if err := ensureRemoteDir(conn, remoteBase); err != nil {
			_ = conn.Quit()
			res.Message = fmt.Sprintf("Could not access %s: %v", remoteBase, err)
			return res, false
		}
		if err := conn.Stor(manifestRemote, strings.NewReader(mb.String())); err != nil {
			_ = conn.Quit()
			res.Message = fmt.Sprintf("Failed writing scan manifest to Wii U SD: %v", err)
			return res, false
		}
		_ = conn.Quit()
		time.Sleep(250 * time.Millisecond)

		if syncAwake {
			log.Printf("[ftp-worker] dispatched Wii U storage scan to Keep-Awake Sync Mode")
		} else {
			log.Printf("[ftp-worker] launching Wii U storage scan via wiiload (%s:%d)", cfg.FTPHost, cfg.WiiloadPort)
			if err := w.sendWiiloadFn(ctx, strings.TrimSpace(cfg.FTPHost), cfg.WiiloadPort, embeddedAutoInstallerWUHB); err != nil {
				res.Message = fmt.Sprintf("Could not reach wiiload on port %d: %v", cfg.WiiloadPort, err)
				return res, false
			}
		}
		_ = w.store.UpdateWorkerHeartbeat(true, 0, "Scanning Wii U USB & SD storage...", true)
		res.Success = true
		if syncAwake {
			res.Message = "Scanning Wii U USB & SD storage (~5s) inside Keep-Awake Sync Mode..."
		} else {
			res.Message = "Scanning Wii U USB & SD storage (~5s) — your console will return to the Wii U Menu automatically."
		}
		return res, true

	case "uninstall_usb_titles":
		if !syncAwake && !wiiloadOK {
			_ = conn.Quit()
			res.Message = "wiiload.wps is not installed on your Wii U yet — install it from Settings first."
			return res, false
		}
		if cfg.AutoInstallOnlyOnMenu && !onMenu && !syncAwake {
			_ = conn.Quit()
			res.Message = "Your Wii U is not on the Wii U Home Menu or Keep-Awake Sync Mode. Return to the Home Menu, then try uninstalling again."
			return res, false
		}
		var valid []store.UninstallTarget
		seenTID := make(map[string]struct{})
		for _, u := range payload.Uninstalls {
			u.TitleID = strings.ToUpper(strings.TrimSpace(u.TitleID))
			u.Path = strings.TrimSpace(u.Path)
			if !isAllowedUSBUninstall(u) {
				continue
			}
			if _, dup := seenTID[u.TitleID]; dup {
				continue
			}
			seenTID[u.TitleID] = struct{}{}
			valid = append(valid, u)
		}
		if len(valid) == 0 {
			_ = conn.Quit()
			res.Message = "Refused: no valid USB game, update, or DLC titles specified (internal NAND and system titles are blocked)."
			return res, false
		}

		cbHost, cbPort := parseCallbackURL(cfg.CallbackURL)
		var mb strings.Builder
		mb.WriteString("mode=uninstall\n")
		if w.serverName != "" {
			fmt.Fprintf(&mb, "server_name=%s\n", strings.NewReplacer("\n", " ", "\r", " ").Replace(w.serverName))
		}
		lbl := strings.TrimSpace(payload.TriggerLabel)
		if lbl != "" {
			fmt.Fprintf(&mb, "trigger_label=%s\n", strings.NewReplacer("\n", " ", "\r", " ").Replace(lbl))
		}
		if cbHost != "" && cbPort > 0 {
			fmt.Fprintf(&mb, "callback_host=%s\n", cbHost)
			fmt.Fprintf(&mb, "callback_port=%d\n", cbPort)
		}
		for _, u := range valid {
			name := u.Name
			if name == "" {
				name = u.TitleID
			}
			safeName := strings.NewReplacer("|", " ", "\n", " ", "\r", " ").Replace(name)
			fmt.Fprintf(&mb, "uninstall=%s|%s|%s\n", u.TitleID, u.Path, safeName)
		}
		mb.WriteString("#END\n")
		manifestRemote := remoteBase + "/" + manifestFilename
		if err := ensureRemoteDir(conn, remoteBase); err != nil {
			_ = conn.Quit()
			res.Message = fmt.Sprintf("Could not access %s: %v", remoteBase, err)
			return res, false
		}
		if err := conn.Stor(manifestRemote, strings.NewReader(mb.String())); err != nil {
			_ = conn.Quit()
			res.Message = fmt.Sprintf("Failed writing uninstall manifest to Wii U SD: %v", err)
			return res, false
		}
		_ = conn.Quit()
		time.Sleep(250 * time.Millisecond)

		if syncAwake {
			log.Printf("[ftp-worker] dispatched USB uninstall to Keep-Awake Sync Mode for %d title(s)", len(valid))
		} else {
			log.Printf("[ftp-worker] launching USB uninstall via wiiload (%s:%d) for %d title(s)", cfg.FTPHost, cfg.WiiloadPort, len(valid))
			if err := w.sendWiiloadFn(ctx, strings.TrimSpace(cfg.FTPHost), cfg.WiiloadPort, embeddedAutoInstallerWUHB); err != nil {
				res.Message = fmt.Sprintf("Could not reach wiiload on port %d: %v", cfg.WiiloadPort, err)
				return res, false
			}
		}
		_ = w.store.UpdateWorkerHeartbeat(true, 0, fmt.Sprintf("Uninstalling %d title(s) from Wii U USB...", len(valid)), true)
		res.Success = true
		if len(valid) == 1 {
			res.Message = fmt.Sprintf("Uninstalling %s from Wii U USB (save data preserved)...", valid[0].Name)
		} else {
			res.Message = fmt.Sprintf("Uninstalling %d titles from Wii U USB (save data preserved)...", len(valid))
		}
		return res, true

	default:
		_ = conn.Quit()
		res.Message = "Unknown SD action: " + payload.Action
		return res, false
	}
}

func (w *Worker) sdStagingBlockReason(cfg store.Settings) (bool, string) {
	pendingCount, pendingBytes, uploadedSinceScan, err := w.store.PendingInstallSummary()
	if err != nil {
		return false, ""
	}
	nextJob, hasNext, _ := w.store.PeekNextQueuedFTPJob()

	// 1. Hard SD card free-space floor: never let FTP push SD card below 10 GiB free headroom.
	if ws, err := w.store.GetWorkerState(); err == nil && ws.SDFreeBytes > 0 && hasNext {
		estFree := int64(ws.SDFreeBytes) - uploadedSinceScan
		if estFree < 0 {
			estFree = 0
		}
		if estFree-nextJob.BytesTotal < minSDFreeFloorBytes {
			return true, fmt.Sprintf(
				"SD safety pause: ~%.1f GiB free on SD, need %.1f GiB + 10 GiB headroom for %s — install or delete staged games first",
				float64(estFree)/(1024*1024*1024),
				float64(nextJob.BytesTotal)/(1024*1024*1024),
				nextJob.TitleName,
			)
		}
	}

	// 2. When install-after-each-game is enabled, cap uninstalled SD backlog so the SD card cannot fill up.
	if cfg.AutoInstallEnabled && cfg.AutoInstallPerGame && pendingCount > 0 {
		if w.now().Before(w.installStalledUntil) {
			return true, fmt.Sprintf(
				"Auto-install waiting on Wii U (%d staged title(s), %.1f GiB) — make sure a Mii user is signed in on Wii U Menu (FTP paused)",
				pendingCount, float64(pendingBytes)/(1024*1024*1024),
			)
		}
		if pendingCount >= maxBackgroundStagedJobs || pendingBytes >= maxBackgroundStagedBytes {
			return true, fmt.Sprintf(
				"SD staging buffer full (%d title(s), %.1f GiB waiting to install to USB) — FTP paused until installed",
				pendingCount, float64(pendingBytes)/(1024*1024*1024),
			)
		}
	}
	return false, ""
}

// checkStalledInstallLaunch detects when a wiiload launch silently failed to start on the Wii U
// (most commonly because the console is sitting on the User Select screen -> wiiload NO_ACTIVE_ACCOUNT),
// recovers the stuck 'installing' jobs back to 'waiting_menu', and backs off retries while pausing FTP.
func (w *Worker) checkStalledInstallLaunch(ctx context.Context, cfg store.Settings) bool {
	zeroProg, err := w.store.HasZeroProgressInstallingJobs()
	if err != nil || !zeroProg {
		return false
	}
	conn, err := w.dialFTP(ctx, cfg)
	if err != nil {
		return false
	}
	defer conn.Quit()

	remoteBase := effectiveRemoteBase(cfg)
	w.reconcileResultFile(conn, remoteBase)
	if stillZero, _ := w.store.HasZeroProgressInstallingJobs(); !stillZero {
		return false
	}

	// While WiiUAutoInstaller.wuhb is actually running, Men.pack is NOT mounted (onMenu == false).
	// If Men.pack is STILL mounted AND .wiiu-autoinstall.cfg is STILL untouched >=45s after launch,
	// wiiload refused to launch the app (typically User Select / no Mii profile signed in).
	onMenu := checkOnWiiUMenu(conn)
	manifestUntouched := fileExists(conn, remoteBase+"/"+manifestFilename)
	if !onMenu || !manifestUntouched {
		return false
	}

	n, err := w.store.RecoverStaleInstallingJobs(0, "Wii U did not launch auto-installer — sign in to a Mii user on the Wii U Home Menu")
	if err != nil || n == 0 {
		return false
	}
	w.installStalledUntil = w.now().Add(3 * time.Minute)
	w.lastInstallLaunchAt = time.Time{}
	msg := fmt.Sprintf("Wii U didn't launch installer (sign in to a Mii user on Home Menu?) — %d staged title(s) waiting, FTP paused", n)
	log.Printf("[ftp-worker] %s", msg)
	_ = w.store.UpdateWorkerHeartbeat(true, 0, msg, true)
	_ = w.store.EnqueueNotification(
		"error",
		"Wii U Auto-Install Needs Attention",
		fmt.Sprintf("%d staged game(s) are waiting on SD, but Wii U didn't launch the installer. Sign in to a Mii user on the Wii U Home Menu.", n),
		fmt.Sprintf("install-stalled-%d", w.now().Unix()/1800),
		"/#storage",
	)
	return true
}

func (w *Worker) maybeTriggerUSBInstall(ctx context.Context, cfg store.Settings) bool {
	if !cfg.AutoInstallEnabled {
		return false
	}
	if w.now().Before(w.installStalledUntil) {
		return false
	}
	if active, _ := w.store.HasActiveInstallJobs(3 * time.Minute); active {
		return false
	}
	jobs, err := w.store.ListPendingInstallJobs()
	if err != nil || len(jobs) == 0 {
		return false
	}

	conn, err := w.dialFTP(ctx, cfg)
	if err != nil {
		w.menuIdleSince = time.Time{}
		_ = w.store.UpdateWorkerHeartbeat(false, 0, fmt.Sprintf("Wii U offline (%s:%d) — %d title(s) waiting to install to USB", cfg.FTPHost, cfg.FTPPort, len(jobs)), true)
		return false
	}

	remoteBase := effectiveRemoteBase(cfg)
	wiiloadOK, _, _, onMenu, syncAwake := w.detectCapabilities(conn)
	w.reconcileResultFile(conn, remoteBase)
	w.scanStagedFolders(conn, remoteBase)

	// Reload pending jobs in case reconciling result file already completed them.
	jobs, err = w.store.ListPendingInstallJobs()
	if err != nil || len(jobs) == 0 {
		_ = conn.Quit()
		return false
	}

	if !syncAwake && !wiiloadOK {
		_ = conn.Quit()
		_ = w.store.UpdateWorkerHeartbeat(true, 0, "FTP synced — install wiiload.wps in Settings to auto-install to USB", true)
		return false
	}

	if cfg.AutoInstallOnlyOnMenu && !onMenu && !syncAwake {
		_ = conn.Quit()
		newlyWaiting := 0
		for _, j := range jobs {
			if j.InstallStatus != store.InstallStatusWaitingMenu {
				_ = w.store.UpdateInstallStatus(j.ID, store.InstallStatusWaitingMenu, 0, j.BytesTotal, "")
				newlyWaiting++
			}
		}
		if newlyWaiting > 0 {
			_ = w.store.EnqueueNotification(
				"ftp_done",
				"Ready to Install on Wii U",
				fmt.Sprintf("%s synced to SD card. Return to the Wii U Menu to auto-install to USB.", jobs[0].TitleName),
				fmt.Sprintf("ftp-wait-%d", jobs[0].ID),
				"/#library",
			)
		}
		_ = w.store.UpdateWorkerHeartbeat(true, 0, fmt.Sprintf("Waiting for Wii U Menu to auto-install %d title(s) to USB", len(jobs)), true)
		return false
	}

	// Menu idle dwell guard: require the console to stay continuously on the Wii U Home Menu
	// for AutoInstallMenuIdleSec so brief game-switching never hijacks the console!
	// Bypassed in Keep-Awake Sync Mode since the user explicitly opened WiiUAutoInstaller for syncing.
	if !syncAwake && cfg.AutoInstallOnlyOnMenu && cfg.AutoInstallMenuIdleSec > 0 {
		required := time.Duration(cfg.AutoInstallMenuIdleSec) * time.Second
		elapsed := w.now().Sub(w.menuIdleSince)
		if w.menuIdleSince.IsZero() || elapsed < required {
			_ = conn.Quit()
			for _, j := range jobs {
				if j.InstallStatus != store.InstallStatusWaitingMenu {
					_ = w.store.UpdateInstallStatus(j.ID, store.InstallStatusWaitingMenu, 0, j.BytesTotal, "")
				}
			}
			rem := int((required - elapsed).Seconds())
			if rem < 1 {
				rem = cfg.AutoInstallMenuIdleSec
			}
			_ = w.store.UpdateWorkerHeartbeat(true, 0, fmt.Sprintf("Wii U on Menu — waiting %ds idle before auto-installing %d title(s)", rem, len(jobs)), true)
			return false
		}
	}

	// Build manifest file listing every unique pending title folder for a single back-to-back USB install run.
	cbHost, cbPort := parseCallbackURL(cfg.CallbackURL)
	var mb strings.Builder
	if w.serverName != "" {
		fmt.Fprintf(&mb, "server_name=%s\n", strings.NewReplacer("\n", " ", "\r", " ").Replace(w.serverName))
	}
	if cbHost != "" && cbPort > 0 {
		fmt.Fprintf(&mb, "callback_host=%s\n", cbHost)
		fmt.Fprintf(&mb, "callback_port=%d\n", cbPort)
	}
	if cfg.AutoInstallDeleteSD {
		mb.WriteString("delete_sd=1\n")
	} else {
		mb.WriteString("delete_sd=0\n")
	}
	seenFolders := make(map[string]struct{}, len(jobs))
	uniqueCount := 0
	for _, j := range jobs {
		key := strings.ToLower(strings.TrimSpace(j.RemoteFolder))
		if key == "" {
			continue
		}
		if _, dup := seenFolders[key]; dup {
			continue
		}
		seenFolders[key] = struct{}{}
		uniqueCount++
		safeTitle := strings.NewReplacer("|", " ", "\n", " ", "\r", " ").Replace(j.TitleName)
		fmt.Fprintf(&mb, "job=%d|%s|%s\n", j.ID, j.RemoteFolder, safeTitle)
	}
	if uniqueCount == 0 {
		_ = conn.Quit()
		return false
	}
	mb.WriteString("#END\n")

	manifestRemote := remoteBase + "/" + manifestFilename
	if err := ensureRemoteDir(conn, remoteBase); err != nil {
		_ = conn.Quit()
		log.Printf("[ftp-worker] ensureRemoteDir for manifest failed: %v", err)
		return false
	}
	if err := conn.Stor(manifestRemote, strings.NewReader(mb.String())); err != nil {
		_ = conn.Quit()
		log.Printf("[ftp-worker] upload manifest failed: %v", err)
		return false
	}

	// Close FTP cleanly before launching homebrew via wiiload (or letting Keep-Awake Sync pick it up).
	_ = conn.Quit()
	time.Sleep(250 * time.Millisecond)

	if syncAwake {
		log.Printf("[ftp-worker] dispatched %d title(s) -> USB to active Keep-Awake Sync Mode (skipped wiiload)", len(jobs))
	} else {
		log.Printf("[ftp-worker] pushing Wii U Auto-Installer via wiiload (%s:%d) for %d title(s) -> USB", cfg.FTPHost, cfg.WiiloadPort, len(jobs))
		if err := w.sendWiiloadFn(ctx, strings.TrimSpace(cfg.FTPHost), cfg.WiiloadPort, embeddedAutoInstallerWUHB); err != nil {
			msg := fmt.Sprintf("wiiload port %d unreachable (reboot Wii U once if wiiload.wps was just installed): %v", cfg.WiiloadPort, err)
			log.Printf("[ftp-worker] %s", msg)
			for _, j := range jobs {
				_ = w.store.UpdateInstallStatus(j.ID, store.InstallStatusPending, 0, j.BytesTotal, msg)
			}
			_ = w.store.UpdateWorkerHeartbeat(true, 0, "wiiload port 4299 not active — reboot Wii U once to enable auto-install", true)
			return false
		}
	}

	w.menuIdleSince = time.Time{}
	w.lastInstallLaunchAt = w.now()
	w.lastStallCheckAt = time.Time{}
	for _, j := range jobs {
		_ = w.store.UpdateInstallStatus(j.ID, store.InstallStatusInstalling, 0, j.BytesTotal, "")
	}
	_ = w.store.UpdateWorkerHeartbeat(true, 0, fmt.Sprintf("Installing %s to Wii U USB...", jobs[0].TitleName), true)
	return true
}

func (w *Worker) runTransferBatch(ctx context.Context, cfg store.Settings) bool {
	tracker := newFTPConnTracker()
	conn, err := w.dialFTPWithTracker(ctx, cfg, tracker)
	if err != nil {
		_ = w.store.UpdateWorkerHeartbeat(false, 0, fmt.Sprintf("Wii U offline (%s:%d) — waiting to sync", cfg.FTPHost, cfg.FTPPort), true)
		return false
	}
	defer conn.Quit()

	remoteBase := effectiveRemoteBase(cfg)
	w.detectCapabilities(conn)
	w.syncServerConfig(conn, cfg)
	w.reconcileResultFile(conn, remoteBase)
	w.scanStagedFolders(conn, remoteBase)
	_ = w.store.UpdateWorkerHeartbeat(true, 0, "Wii U online — checking transfer queue", true)

	for {
		if ctx.Err() != nil || w.hasPendingInteractiveRequest() || w.store.IsSyncPullActive(35*time.Second) || tracker.IsAborted() {
			return true
		}

		latestCfg, err := w.store.GetSettings()
		if err == nil {
			cfg = latestCfg
		}
		if !cfg.FTPEnabled {
			return true
		}

		if blocked, reason := w.sdStagingBlockReason(cfg); blocked {
			_ = w.store.UpdateWorkerHeartbeat(true, 0, reason, true)
			log.Printf("[ftp-worker] %s", reason)
			return true
		}

		job, ok, err := w.store.ClaimNextFTPJob()
		if err != nil {
			log.Printf("[ftp-worker] claim ftp job error: %v", err)
			return true
		}
		if !ok {
			_ = w.store.UpdateWorkerHeartbeat(true, 0, "Wii U online — all queued titles synced", true)
			return true
		}

		stillOnline := w.transferSingleJob(ctx, conn, tracker, cfg, job)
		if !stillOnline {
			return false
		}
		if w.hasPendingInteractiveRequest() || w.store.IsSyncPullActive(35*time.Second) || tracker.IsAborted() {
			return true
		}
		w.scanStagedFolders(conn, effectiveRemoteBase(cfg))

		// Always end the FTP session after completing 1 title so ftpiiu_plugin frees session
		// buffers/sockets cleanly between multi-GB games (and lets auto-install run immediately).
		if done, err := w.store.GetFTPJob(job.ID); err == nil && done.Status == store.FTPStatusTransferred {
			return true
		}
	}
}

// syncServerConfig keeps sd:/wiiu/apps/.wiiu-downloader-server.cfg up to date so Keep-Awake Sync Mode
// can pull WUP files directly from wiiu-web over LAN HTTP without needing ftpiiu_plugin.
func (w *Worker) syncServerConfig(conn *ftp.ServerConn, cfg store.Settings) {
	cbHost, cbPort := parseCallbackURL(cfg.CallbackURL)
	if cbHost == "" || cbPort <= 0 {
		return
	}
	var sb strings.Builder
	if w.serverName != "" {
		fmt.Fprintf(&sb, "server_name=%s\n", strings.NewReplacer("\n", " ", "\r", " ").Replace(w.serverName))
	}
	fmt.Fprintf(&sb, "callback_host=%s\n", cbHost)
	fmt.Fprintf(&sb, "callback_port=%d\n", cbPort)
	payload := sb.String()
	if sz, err := conn.FileSize(serverConfigPath); err == nil && sz == int64(len(payload)) {
		return
	}
	if err := ensureRemoteDir(conn, path.Dir(serverConfigPath)); err != nil {
		return
	}
	_ = conn.Stor(serverConfigPath, strings.NewReader(payload))
}

type localFileEntry struct {
	relPath  string
	fullPath string
	size     int64
}

func (w *Worker) transferSingleJob(ctx context.Context, conn *ftp.ServerConn, tracker *ftpConnTracker, cfg store.Settings, job store.FTPJob) (stillOnline bool) {
	files, totalBytes, err := collectLocalFiles(job.LocalPath)
	if err != nil || len(files) == 0 {
		msg := "WUP folder missing or empty on server"
		if err != nil {
			msg = fmt.Sprintf("read local folder: %v", err)
		}
		log.Printf("[ftp-worker] job #%d local error: %s", job.ID, msg)
		_ = w.store.FailFTPJob(job.ID, msg)
		return true
	}

	remoteBase := effectiveRemoteBase(cfg)
	remoteTitleDir := remoteBase + "/" + strings.Trim(job.RemoteFolder, "/")

	log.Printf("[ftp-worker] job #%d: transferring %s (%d files, %d bytes) -> %s", job.ID, job.TitleName, len(files), totalBytes, remoteTitleDir)
	_ = w.store.UpdateWorkerHeartbeat(true, job.ID, fmt.Sprintf("Uploading %s", job.TitleName), true)
	_ = w.store.UpdateFTPProgress(job.ID, 0, len(files), "Preparing folder...", 0, totalBytes, 0)

	if err := ensureRemoteDir(conn, remoteTitleDir); err != nil {
		if tracker.IsAborted() || w.store.IsSyncPullActive(35*time.Second) {
			_ = w.store.RequeueFTPJob(job.ID, "")
			return true
		}
		if isConnectionError(err) {
			_ = w.store.RequeueFTPJob(job.ID, fmt.Sprintf("Wii U disconnected while creating folder: %v", err))
			_ = w.store.UpdateWorkerHeartbeat(false, 0, "Wii U disconnected — will auto-resume", true)
			return false
		}
		_ = w.store.FailFTPJob(job.ID, fmt.Sprintf("mkdir %s failed: %v", remoteTitleDir, err))
		return true
	}

	var completedBytes int64
	for idx, f := range files {
		if ctx.Err() != nil {
			_ = w.store.RequeueFTPJob(job.ID, "FTP worker restarting — will resume")
			return false
		}
		if w.store.IsSyncPullActive(35 * time.Second) {
			_ = w.store.RequeueFTPJob(job.ID, "")
			log.Printf("[ftp-worker] job #%d handed off to Direct HTTP Pull (%d/%d files done)", job.ID, idx, len(files))
			return true
		}
		if w.hasPendingInteractiveRequest() {
			_ = w.store.RequeueFTPJob(job.ID, "Paused for interactive Wii U action — will auto-resume")
			log.Printf("[ftp-worker] job #%d yielding to interactive request (%d/%d files done)", job.ID, idx, len(files))
			return true
		}

		if cur, err := w.store.GetFTPJob(job.ID); err == nil && cur.Status == store.FTPStatusCancelled {
			log.Printf("[ftp-worker] job #%d cancelled by user", job.ID)
			return true
		}

		remoteFile := remoteTitleDir + "/" + filepath.ToSlash(f.relPath)
		if parentDir := path.Dir(remoteFile); parentDir != remoteTitleDir {
			if err := ensureRemoteDir(conn, parentDir); err != nil {
				if tracker.IsAborted() || w.store.IsSyncPullActive(35*time.Second) {
					_ = w.store.RequeueFTPJob(job.ID, "")
					return true
				}
				if isConnectionError(err) {
					_ = w.store.RequeueFTPJob(job.ID, fmt.Sprintf("Wii U offline mid-transfer (%d/%d files) — will auto-resume", idx, len(files)))
					_ = w.store.UpdateWorkerHeartbeat(false, 0, "Wii U went offline — will auto-resume", true)
					return false
				}
				_ = w.store.FailFTPJob(job.ID, fmt.Sprintf("mkdir %s failed: %v", parentDir, err))
				return true
			}
		}

		if f.size > 0 {
			if rsz, err := conn.FileSize(remoteFile); err == nil && rsz == f.size {
				completedBytes += f.size
				_ = w.store.UpdateFTPProgress(job.ID, idx+1, len(files), f.relPath+" (verified)", completedBytes, totalBytes, 0)
				continue
			}
		}

		if err := w.uploadOneFile(ctx, conn, tracker, job, f, idx, len(files), completedBytes, totalBytes, remoteFile); err != nil {
			if errors.Is(err, errInteractivePreempt) {
				if w.store.IsSyncPullActive(35 * time.Second) {
					_ = w.store.RequeueFTPJob(job.ID, "")
					log.Printf("[ftp-worker] job #%d handed off mid-file (%s) to Direct HTTP Pull", job.ID, f.relPath)
				} else {
					_ = w.store.RequeueFTPJob(job.ID, "Paused for interactive Wii U action — will auto-resume")
					log.Printf("[ftp-worker] job #%d yielded mid-file (%s) for interactive request", job.ID, f.relPath)
				}
				return true
			}
			if errors.Is(err, errTransferStalled) {
				stallSec := int(w.effectiveStallTimeout().Seconds())
				w.backoffUntil = w.now().Add(10 * time.Second)
				msg := fmt.Sprintf("Wii U FTP stalled (%ds with no progress on %s) — reconnecting in 10s", stallSec, f.relPath)
				_ = w.store.RequeueFTPJob(job.ID, msg)
				_ = w.store.UpdateWorkerHeartbeat(true, 0, msg, true)
				log.Printf("[ftp-worker] job #%d %s", job.ID, msg)
				return false
			}
			if isConnectionError(err) || ctx.Err() != nil {
				_ = w.store.RequeueFTPJob(job.ID, fmt.Sprintf("Wii U went offline mid-transfer (%d/%d files done) — will auto-resume", idx, len(files)))
				_ = w.store.UpdateWorkerHeartbeat(false, 0, "Wii U went offline mid-transfer — will auto-resume", true)
				return false
			}
			if isTransientFTPError(err) {
				w.consecutiveBusy++
				delay := w.effectiveBusyBackoff(w.consecutiveBusy)
				w.backoffUntil = w.now().Add(delay)
				msg := fmt.Sprintf("Wii U SD briefly busy (%s: %v) — retrying cleanly in %ds", f.relPath, err, int(delay.Seconds()))
				_ = w.store.RequeueFTPJob(job.ID, msg)
				_ = w.store.UpdateWorkerHeartbeat(true, 0, msg, true)
				log.Printf("[ftp-worker] job #%d transient FTP error on %s (%v) — closing session & backing off %v", job.ID, f.relPath, err, delay)
				return false
			}
			_ = w.store.FailFTPJob(job.ID, fmt.Sprintf("upload %s failed: %v", f.relPath, err))
			_ = w.store.EnqueueNotification("error", "Wii U FTP Failed", fmt.Sprintf("%s: %v", job.TitleName, err), fmt.Sprintf("ftp-err-%d", job.ID), "/#library")
			return true
		}

		w.consecutiveBusy = 0
		completedBytes += f.size
		_ = w.store.UpdateFTPProgress(job.ID, idx+1, len(files), f.relPath, completedBytes, totalBytes, 0)
	}

	_ = w.store.UpdateWorkerHeartbeat(true, job.ID, fmt.Sprintf("Verifying %s on Wii U", job.TitleName), true)
	for _, f := range files {
		remoteFile := remoteTitleDir + "/" + filepath.ToSlash(f.relPath)
		rsz, err := conn.FileSize(remoteFile)
		if err != nil {
			if isConnectionError(err) {
				_ = w.store.RequeueFTPJob(job.ID, fmt.Sprintf("Wii U disconnected during verification (%s) — will resume", f.relPath))
				_ = w.store.UpdateWorkerHeartbeat(false, 0, "Wii U went offline during verification", true)
				return false
			}
			_ = w.store.RequeueFTPJob(job.ID, fmt.Sprintf("verification failed for %s: %v", f.relPath, err))
			return true
		}
		if rsz != f.size {
			_ = w.store.RequeueFTPJob(job.ID, fmt.Sprintf("size mismatch on Wii U for %s (got %d, want %d) — re-queued", f.relPath, rsz, f.size))
			return true
		}
	}

	if err := w.store.CompleteFTPJob(job.ID, len(files), totalBytes, cfg.AutoInstallEnabled); err != nil {
		log.Printf("[ftp-worker] complete ftp job #%d db error: %v", job.ID, err)
	}
	if !cfg.AutoInstallEnabled {
		_ = w.store.EnqueueNotification("ftp_done", "Synced to Wii U SD", fmt.Sprintf("%s finished uploading to your Wii U SD card.", job.TitleName), fmt.Sprintf("ftp-%d", job.ID), "/#library")
	}
	log.Printf("[ftp-worker] job #%d complete & verified: %s (%d files, auto_install=%v)", job.ID, job.TitleName, len(files), cfg.AutoInstallEnabled)

	if cfg.FTPDeleteAfterTransfer && job.LocalPath != "" && w.downloadsDir != "" {
		absBase, errBase := filepath.Abs(w.downloadsDir)
		absTarget, errTarget := filepath.Abs(job.LocalPath)
		if errBase == nil && errTarget == nil && strings.HasPrefix(absTarget, absBase+string(os.PathSeparator)) {
			if err := os.RemoveAll(absTarget); err != nil {
				log.Printf("[ftp-worker] post-transfer delete warning (%s): %v", absTarget, err)
			} else {
				log.Printf("[ftp-worker] deleted server copy after verified transfer: %s", absTarget)
			}
		}
	}

	_ = w.store.UpdateWorkerHeartbeat(true, 0, fmt.Sprintf("Synced %s to Wii U", job.TitleName), true)
	return true
}

func (w *Worker) effectiveStallTimeout() time.Duration {
	if w.stallTimeout > 0 {
		return w.stallTimeout
	}
	return defaultStallTimeout
}

func (w *Worker) effectiveBusyBackoff(attempt int) time.Duration {
	base := w.busyBackoffBase
	if base <= 0 {
		base = defaultBusyBackoffBase
	}
	if attempt < 1 {
		attempt = 1
	}
	d := time.Duration(attempt) * base
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func (w *Worker) uploadOneFile(
	ctx context.Context,
	conn *ftp.ServerConn,
	tracker *ftpConnTracker,
	job store.FTPJob,
	f localFileEntry,
	fileIdx int,
	filesTotal int,
	baseBytes int64,
	totalBytes int64,
	remoteFile string,
) error {
	fp, err := os.Open(f.fullPath)
	if err != nil {
		return err
	}
	defer fp.Close()

	var lastActivityNS atomic.Int64
	lastActivityNS.Store(time.Now().UnixNano())
	stallLimit := w.effectiveStallTimeout()

	preemptCtx, preemptCancel := context.WithCancelCause(ctx)
	doneWatch := make(chan struct{})
	go func() {
		t := time.NewTicker(350 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-doneWatch:
				return
			case <-ctx.Done():
				if tracker != nil {
					tracker.AbortAll()
				}
				return
			case <-t.C:
				if w.hasPendingInteractiveRequest() || w.store.IsSyncPullActive(35*time.Second) {
					preemptCancel(errInteractivePreempt)
					if tracker != nil {
						tracker.AbortAll()
					}
					return
				}
				if stallLimit > 0 && time.Since(time.Unix(0, lastActivityNS.Load())) >= stallLimit {
					preemptCancel(errTransferStalled)
					if tracker != nil {
						tracker.AbortAll()
					}
					return
				}
			}
		}
	}()
	defer func() {
		close(doneWatch)
		preemptCancel(nil)
	}()

	cr := &progressReader{
		ctx:            preemptCtx,
		r:              fp,
		startAt:        time.Now(),
		lastAt:         time.Now(),
		lastFlush:      time.Now(),
		lastActivityNS: &lastActivityNS,
		onProgress: func(fileBytes int64, speedBPS int64) {
			done := baseBytes + fileBytes
			if done > totalBytes {
				done = totalBytes
			}
			_ = w.store.UpdateFTPProgress(job.ID, fileIdx, filesTotal, f.relPath, done, totalBytes, speedBPS)
			_ = w.store.UpdateWorkerHeartbeat(true, job.ID, fmt.Sprintf("Uploading %s (%s)", job.TitleName, f.relPath), false)
		},
	}

	err = conn.Stor(remoteFile, cr)
	if cause := context.Cause(preemptCtx); errors.Is(cause, errInteractivePreempt) {
		return errInteractivePreempt
	} else if errors.Is(cause, errTransferStalled) {
		return errTransferStalled
	}
	return err
}

type progressReader struct {
	ctx            context.Context
	r              io.Reader
	readTotal      int64
	startAt        time.Time
	lastAt         time.Time
	lastBytes      int64
	emaSpeed       float64
	lastFlush      time.Time
	lastActivityNS *atomic.Int64
	onProgress     func(fileBytes int64, speedBPS int64)
}

func (p *progressReader) Read(buf []byte) (int, error) {
	if p.ctx.Err() != nil {
		if cause := context.Cause(p.ctx); cause != nil {
			return 0, cause
		}
		return 0, p.ctx.Err()
	}
	n, err := p.r.Read(buf)
	if n > 0 {
		now := time.Now()
		if p.lastActivityNS != nil {
			p.lastActivityNS.Store(now.UnixNano())
		}
		p.readTotal += int64(n)
		if dt := now.Sub(p.lastAt).Seconds(); dt >= 0.4 {
			inst := float64(p.readTotal-p.lastBytes) / dt
			if p.emaSpeed <= 0 {
				p.emaSpeed = inst
			} else {
				p.emaSpeed = 0.35*inst + 0.65*p.emaSpeed
			}
			p.lastAt = now
			p.lastBytes = p.readTotal
		}
		if now.Sub(p.lastFlush) >= 450*time.Millisecond {
			p.lastFlush = now
			if p.onProgress != nil {
				p.onProgress(p.readTotal, int64(p.emaSpeed))
			}
		}
	}
	return n, err
}

func effectiveRemoteBase(cfg store.Settings) string {
	b := strings.TrimRight(strings.TrimSpace(cfg.FTPRemoteDir), "/")
	if b == "" {
		return "/fs/vol/external01/install"
	}
	return b
}

func parseCallbackURL(raw string) (string, int) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", 0
	}
	h := u.Hostname()
	port := 80
	if p := u.Port(); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil {
			port = parsed
		}
	} else if u.Scheme == "https" {
		port = 443
	}
	return h, port
}

func collectLocalFiles(root string) ([]localFileEntry, int64, error) {
	var files []localFileEntry
	var total int64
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
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		files = append(files, localFileEntry{
			relPath:  rel,
			fullPath: p,
			size:     info.Size(),
		})
		total += info.Size()
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	sort.Slice(files, func(i, j int) bool {
		pi := filePriority(files[i].relPath)
		pj := filePriority(files[j].relPath)
		if pi != pj {
			return pi < pj
		}
		return files[i].relPath < files[j].relPath
	})
	return files, total, nil
}

func filePriority(rel string) int {
	switch strings.ToLower(rel) {
	case "title.tmd":
		return 0
	case "title.tik":
		return 1
	case "title.cert":
		return 2
	default:
		return 3
	}
}

// isFTP2xx returns true when err is a non-standard 2xx FTP success code.
// Aroma's ftpiiu_plugin returns 200 OK for CWD (instead of 250) and 250 OK for MKD (instead of 257).
func isFTP2xx(err error) bool {
	if err == nil {
		return true
	}
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) && tpErr.Code >= 200 && tpErr.Code < 300 {
		return true
	}
	return false
}

func changeDir(conn *ftp.ServerConn, p string) error {
	if err := conn.ChangeDir(p); !isFTP2xx(err) {
		return err
	}
	return nil
}

func makeDir(conn *ftp.ServerConn, p string) error {
	if err := conn.MakeDir(p); !isFTP2xx(err) {
		return err
	}
	return nil
}

func deleteFile(conn *ftp.ServerConn, p string) error {
	if err := conn.Delete(p); !isFTP2xx(err) {
		return err
	}
	return nil
}

func removeDir(conn *ftp.ServerConn, p string) error {
	if err := conn.RemoveDir(p); !isFTP2xx(err) {
		return err
	}
	return nil
}

func removeRemoteDirRecursive(conn *ftp.ServerConn, dirPath string) error {
	entries, err := conn.List(dirPath)
	if err == nil {
		for _, e := range entries {
			name := strings.TrimSpace(e.Name)
			if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
				continue
			}
			child := strings.TrimRight(dirPath, "/") + "/" + name
			if e.Type == ftp.EntryTypeFolder {
				if err := removeRemoteDirRecursive(conn, child); err != nil {
					return err
				}
			} else {
				if err := deleteFile(conn, child); err != nil {
					return err
				}
			}
		}
	}
	return removeDir(conn, dirPath)
}

func isAllowedUSBUninstall(u store.UninstallTarget) bool {
	if len(u.TitleID) != 16 {
		return false
	}
	hi := u.TitleID[:8]
	if hi != "00050000" && hi != "0005000E" && hi != "0005000C" && hi != "00050002" {
		return false
	}
	if _, err := strconv.ParseUint(u.TitleID, 16, 64); err != nil {
		return false
	}
	if !strings.HasPrefix(u.Path, "/vol/storage_usb") {
		return false
	}
	if strings.Contains(u.Path, "..") || strings.ContainsAny(u.Path, "|\r\n\\") {
		return false
	}
	return true
}

func fileExists(conn *ftp.ServerConn, p string) bool {
	_, err := conn.FileSize(p)
	return err == nil
}

func dirExists(conn *ftp.ServerConn, p string) bool {
	if p == "" {
		return false
	}
	cur, err := conn.CurrentDir()
	if err != nil {
		cur = "/"
	}
	if err := changeDir(conn, p); err == nil {
		_ = changeDir(conn, cur)
		return true
	}
	return false
}

func ensureRemoteDir(conn *ftp.ServerConn, fullPath string) error {
	clean := path.Clean("/" + strings.TrimPrefix(fullPath, "/"))
	if dirExists(conn, clean) {
		return nil
	}
	parent := path.Dir(clean)
	if parent != "/" && dirExists(conn, parent) {
		if err := makeDir(conn, clean); err != nil {
			if !dirExists(conn, clean) {
				return err
			}
		}
		return nil
	}

	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	cur := ""
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		cur += "/" + seg
		if dirExists(conn, cur) {
			continue
		}
		if err := makeDir(conn, cur); err != nil {
			if !dirExists(conn, cur) {
				return err
			}
		}
	}
	return nil
}

func isTransientFTPError(err error) bool {
	if err == nil {
		return false
	}
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		switch tpErr.Code {
		case 421, 425, 426, 450, 451:
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "device or resource busy") || strings.Contains(msg, "450 ")
}

func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "eof") ||
		strings.Contains(msg, "use of closed") ||
		strings.Contains(msg, "timeout")
}

func uniquePaths(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		clean := strings.TrimRight(strings.TrimSpace(p), "/")
		if clean == "" {
			continue
		}
		if _, ok := seen[clean]; !ok {
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
	}
	return out
}
