package ftpworker

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

// miniFTPServer is an in-process passive-mode FTP server modeling Aroma FTPiiU Everywhere
// (USER/PASS, TYPE, SYST, PWD, CWD, MKD, SIZE, PASV, STOR, QUIT) plus fault injection.
type miniFTPServer struct {
	ln             net.Listener
	root           string
	mu             sync.Mutex
	storCount      int
	failAfterN     int // if > 0, forcibly drop connection after N STOR commands
	ftpiiuQuirks   bool // emulate wiiu-env/ftpiiu_plugin: CWD->200 OK, MKD->250 OK, read-only /fs
	failBusyOnce   bool // emulate transient 450 "Device or resource busy" on next STOR
	storChunkDelay time.Duration
	onStorStart    func()
	closed         bool
}

func startMiniFTP(t *testing.T, root string) *miniFTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock ftp: %v", err)
	}
	s := &miniFTPServer{ln: ln, root: root}
	go s.serve()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *miniFTPServer) Addr() (string, int) {
	addr := s.ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

func (s *miniFTPServer) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.ln.Close()
}

func (s *miniFTPServer) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(c)
	}
}

func (s *miniFTPServer) handleConn(c net.Conn) {
	defer c.Close()
	w := bufio.NewWriter(c)
	r := bufio.NewReader(c)
	send := func(line string) {
		_, _ = w.WriteString(line + "\r\n")
		_ = w.Flush()
	}

	cwd := "/"
	var pasvLn net.Listener
	defer func() {
		if pasvLn != nil {
			_ = pasvLn.Close()
		}
	}()

	resolve := func(arg string) string {
		if strings.HasPrefix(arg, "/") {
			return path.Clean(arg)
		}
		return path.Clean(path.Join(cwd, arg))
	}
	toDisk := func(ftpPath string) string {
		return filepath.Join(s.root, filepath.FromSlash(strings.TrimPrefix(ftpPath, "/")))
	}

	send("220 Wii U FTPiiU Mock Ready")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		cmd, arg, _ := strings.Cut(line, " ")
		cmd = strings.ToUpper(cmd)

		switch cmd {
		case "USER":
			send("331 OK")
		case "PASS":
			send("230 Logged in")
		case "SYST":
			send("215 UNIX Type: L8")
		case "FEAT":
			send("211-Features:\r\n SIZE\r\n PASV\r\n211 End")
		case "TYPE":
			send("200 Type set")
		case "PWD":
			send(fmt.Sprintf("257 \"%s\"", cwd))
		case "CWD":
			target := resolve(arg)
			if st, err := os.Stat(toDisk(target)); err == nil && st.IsDir() {
				cwd = target
				if s.ftpiiuQuirks {
					send("200 OK")
				} else {
					send("250 OK")
				}
			} else {
				send("550 Not found")
			}
		case "MKD":
			target := resolve(arg)
			if s.ftpiiuQuirks && (target == "/fs" || target == "/fs/vol" || target == "/fs/vol/external01") {
				send("550 No such file or directory")
				continue
			}
			if err := os.MkdirAll(toDisk(target), 0o755); err != nil {
				send("550 Mkdir failed")
			} else if s.ftpiiuQuirks {
				send("250 OK")
			} else {
				send(fmt.Sprintf("257 \"%s\" created", target))
			}
		case "SIZE":
			target := resolve(arg)
			if st, err := os.Stat(toDisk(target)); err == nil && !st.IsDir() {
				send(fmt.Sprintf("213 %d", st.Size()))
			} else {
				send("550 Not found")
			}
		case "PASV":
			if pasvLn != nil {
				_ = pasvLn.Close()
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				send("425 Can't open passive")
				continue
			}
			pasvLn = ln
			port := ln.Addr().(*net.TCPAddr).Port
			send(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", port/256, port%256))
		case "STOR":
			if pasvLn == nil {
				send("425 Use PASV first")
				continue
			}
			s.mu.Lock()
			s.storCount++
			shouldDrop := s.failAfterN > 0 && s.storCount == s.failAfterN
			shouldBusy := s.failBusyOnce
			if shouldBusy {
				s.failBusyOnce = false
			}
			chunkDelay := s.storChunkDelay
			onStorStart := s.onStorStart
			s.mu.Unlock()

			if shouldDrop {
				// Simulate sudden Wii U power-off mid-transfer.
				_ = pasvLn.Close()
				pasvLn = nil
				return
			}
			if shouldBusy {
				_ = pasvLn.Close()
				pasvLn = nil
				send(`450 "Device or resource busy"`)
				continue
			}

			target := resolve(arg)
			diskPath := toDisk(target)
			_ = os.MkdirAll(filepath.Dir(diskPath), 0o755)
			send("150 Opening binary data connection")
			dc, err := pasvLn.Accept()
			_ = pasvLn.Close()
			pasvLn = nil
			if err != nil {
				send("425 Data conn failed")
				continue
			}
			f, err := os.Create(diskPath)
			if err != nil {
				dc.Close()
				send("550 Create failed")
				continue
			}
			if onStorStart != nil {
				onStorStart()
			}
			var copyErr error
			if chunkDelay > 0 {
				buf := make([]byte, 4096)
				for {
					n, rerr := dc.Read(buf)
					if n > 0 {
						if _, werr := f.Write(buf[:n]); werr != nil {
							copyErr = werr
							break
						}
						time.Sleep(chunkDelay)
					}
					if rerr != nil {
						if rerr != io.EOF {
							copyErr = rerr
						}
						break
					}
				}
			} else {
				_, copyErr = io.Copy(f, dc)
			}
			_ = f.Close()
			_ = dc.Close()
			if copyErr != nil {
				send("426 Transfer aborted")
				continue
			}
			send("226 Transfer complete")
		case "LIST":
			if pasvLn == nil {
				send("425 Use PASV first")
				continue
			}
			target := cwd
			if strings.TrimSpace(arg) != "" && !strings.HasPrefix(strings.TrimSpace(arg), "-") {
				target = resolve(strings.TrimSpace(arg))
			}
			entries, err := os.ReadDir(toDisk(target))
			if err != nil {
				_ = pasvLn.Close()
				pasvLn = nil
				send("550 Not found")
				continue
			}
			send("150 Ready")
			dc, err := pasvLn.Accept()
			_ = pasvLn.Close()
			pasvLn = nil
			if err != nil {
				send("425 Data conn failed")
				continue
			}
			for _, e := range entries {
				info, _ := e.Info()
				mode := "-r--------"
				var sz int64
				if e.IsDir() {
					mode = "dr--------"
				} else if info != nil {
					sz = info.Size()
				}
				_, _ = fmt.Fprintf(dc, "%s 1 WiiU WiiU %d Mar 25 2025 %s\r\n", mode, sz, e.Name())
			}
			if s.ftpiiuQuirks {
				// Real Aroma ftpiiu_plugin includes a self-path entry (e.g. /fs/vol/external01/install) in LIST output.
				_, _ = fmt.Fprintf(dc, "drwxr-xr-x 1 WiiU WiiU 0 Mar 25 2025 %s\r\n", target)
			}
			_ = dc.Close()
			send("226 OK")
		case "RETR":
			if pasvLn == nil {
				send("425 Use PASV first")
				continue
			}
			target := resolve(arg)
			diskPath := toDisk(target)
			f, err := os.Open(diskPath)
			if err != nil {
				_ = pasvLn.Close()
				pasvLn = nil
				send("550 Not found")
				continue
			}
			send("150 Ready")
			dc, err := pasvLn.Accept()
			_ = pasvLn.Close()
			pasvLn = nil
			if err != nil {
				_ = f.Close()
				send("425 Data conn failed")
				continue
			}
			_, _ = io.Copy(dc, f)
			_ = f.Close()
			_ = dc.Close()
			send("226 OK")
		case "DELE":
			target := resolve(arg)
			if err := os.Remove(toDisk(target)); err != nil {
				send("550 Not found")
			} else {
				send("250 OK")
			}
		case "RMD":
			target := resolve(arg)
			if err := os.Remove(toDisk(target)); err != nil {
				send("550 RMD failed")
			} else {
				send("250 OK")
			}
		case "NOOP":
			send("200 OK")
		case "QUIT":
			send("221 Bye")
			return
		default:
			send("502 Command not implemented")
		}
	}
}

func TestFTPWorkerUploadResumeVerifyAndProbe(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/install"), 0o755)

	srv := startMiniFTP(t, sdRoot)
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.FTPPollIntervalSec = 5
	cfg.FTPDeleteAfterTransfer = false // keep archive on server
	if err := st.SaveSettings(cfg); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	// Prepare local WUP package on server.
	dlDir := filepath.Join(tmp, "downloads")
	gameDir := filepath.Join(dlDir, "wup", "Mario Kart 8 [000500001010EC00]")
	_ = os.MkdirAll(gameDir, 0o755)
	_ = os.WriteFile(filepath.Join(gameDir, "title.tmd"), []byte("TMD-DATA-123456"), 0o644)
	_ = os.WriteFile(filepath.Join(gameDir, "title.tik"), []byte("TIK-DATA-987654"), 0o644)
	_ = os.WriteFile(filepath.Join(gameDir, "title.cert"), []byte("CERT-DATA"), 0o644)
	_ = os.WriteFile(filepath.Join(gameDir, "00000000.app"), []byte("APP-CONTENT-PAYLOAD-0001"), 0o644)

	// 1. Test Probe detection of Aroma SD path.
	w := New(st, dlDir)
	probe := w.Probe(context.Background(), "req-1", cfg)
	if !probe.Success || probe.DetectedPath != "/fs/vol/external01/install" {
		t.Fatalf("Probe failed: %+v", probe)
	}

	// 2. Inject mid-transfer Wii U disconnect on 3rd file, verify automatic re-queue & resume skipping first 2 files!
	srv.failAfterN = 3

	job, err := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 1,
		TitleID:       "000500001010EC00",
		TitleName:     "Mario Kart 8",
		LocalPath:     gameDir,
		RemoteFolder:  "Mario Kart 8 [000500001010EC00]",
		FilesTotal:    4,
	})
	if err != nil {
		t.Fatalf("EnqueueFTPJob: %v", err)
	}

	// First pass hits simulated Wii U power-off on 3rd file -> should cleanly re-queue.
	online := w.runTransferBatch(context.Background(), cfg)
	if online {
		t.Fatalf("expected online=false after mid-transfer disconnect")
	}
	afterDrop, _ := st.GetFTPJob(job.ID)
	if afterDrop.Status != store.FTPStatusQueued {
		t.Fatalf("expected job re-queued after disconnect, got status=%s err=%s", afterDrop.Status, afterDrop.LastError)
	}

	// Second pass (Wii U comes back online): first 2 files skipped via SIZE, remaining 2 uploaded & verified!
	srv.mu.Lock()
	srv.failAfterN = 0
	storBefore := srv.storCount
	srv.mu.Unlock()
	online = w.runTransferBatch(context.Background(), cfg)
	if !online {
		t.Fatalf("expected online=true on resume pass")
	}
	srv.mu.Lock()
	storUsedOnResume := srv.storCount - storBefore
	srv.mu.Unlock()
	if storUsedOnResume != 2 {
		t.Fatalf("expected skip-verified resume to upload only 2 remaining files, uploaded %d", storUsedOnResume)
	}

	doneJob, _ := st.GetFTPJob(job.ID)
	if doneJob.Status != store.FTPStatusTransferred || doneJob.FilesDone != 4 {
		t.Fatalf("expected transferred with 4 files, got %+v", doneJob)
	}

	// Verify local server archive was KEPT (FTPDeleteAfterTransfer=false).
	if _, err := os.Stat(filepath.Join(gameDir, "00000000.app")); err != nil {
		t.Fatalf("expected server archive preserved, stat err=%v", err)
	}

	// Verify file landed on Wii U SD card at exact path.
	sdFile := filepath.Join(sdRoot, "fs/vol/external01/install/Mario Kart 8 [000500001010EC00]/00000000.app")
	got, err := os.ReadFile(sdFile)
	if err != nil || string(got) != "APP-CONTENT-PAYLOAD-0001" {
		t.Fatalf("SD file mismatch: got=%q err=%v", string(got), err)
	}
}

func TestFTPWorkerOfflineAndDeleteAfterTransfer(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Offline console probe returns false cleanly without hanging.
	cfg := store.DefaultSettings()
	cfg.FTPHost = "127.0.0.1"
	cfg.FTPPort = 1 // refused immediately
	_ = st.SaveSettings(cfg)

	w := New(st, filepath.Join(tmp, "dl"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	online, _ := w.quickCheck(ctx, cfg)
	if online {
		t.Fatalf("expected offline check to return false")
	}

	// Test optional FTPDeleteAfterTransfer=true deletes local WUP folder ONLY after verified upload.
	sdRoot := filepath.Join(tmp, "sd2")
	_ = os.MkdirAll(filepath.Join(sdRoot, "sd/install"), 0o755)
	srv := startMiniFTP(t, sdRoot)
	cfg.FTPHost, cfg.FTPPort = srv.Addr()
	cfg.FTPRemoteDir = "/sd/install"
	cfg.FTPDeleteAfterTransfer = true
	_ = st.SaveSettings(cfg)

	dlDir := filepath.Join(tmp, "dl")
	gameDir := filepath.Join(dlDir, "wup", "Test Update [0005000E1010EC00]")
	_ = os.MkdirAll(gameDir, 0o755)
	_ = os.WriteFile(filepath.Join(gameDir, "title.tmd"), []byte("TMD"), 0o644)

	_, err = st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 2,
		TitleID:       "0005000E1010EC00",
		TitleName:     "Test Update",
		LocalPath:     gameDir,
		RemoteFolder:  "Test Update [0005000E1010EC00]",
		FilesTotal:    1,
	})
	if err != nil {
		t.Fatalf("EnqueueFTPJob: %v", err)
	}

	if ok := w.runTransferBatch(context.Background(), cfg); !ok {
		t.Fatalf("expected successful transfer")
	}
	if _, err := os.Stat(gameDir); !os.IsNotExist(err) {
		t.Fatalf("expected local server copy deleted when FTPDeleteAfterTransfer=true, stat err=%v", err)
	}
}

func TestFTPWorkerWithFTPiiUPluginReplyCodes(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/install"), 0o755)

	srv := startMiniFTP(t, sdRoot)
	srv.ftpiiuQuirks = true // Emulate real Aroma ftpiiu_plugin: CWD -> 200 OK, MKD -> 250 OK, MKD /fs -> 550
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.FTPRemoteDir = "/fs/vol/external01/install"
	_ = st.SaveSettings(cfg)

	dlDir := filepath.Join(tmp, "dl")
	gameDir := filepath.Join(dlDir, "wup", "ACT IT OUT! A Game of Charades [00050000101EC500]")
	_ = os.MkdirAll(gameDir, 0o755)
	_ = os.WriteFile(filepath.Join(gameDir, "title.tmd"), []byte("TMD"), 0o644)
	_ = os.WriteFile(filepath.Join(gameDir, "00000000.app"), []byte("PAYLOAD"), 0o644)

	w := New(st, dlDir)
	probe := w.Probe(context.Background(), "probe-ftpiiu", cfg)
	if !probe.Success || probe.DetectedPath != "/fs/vol/external01/install" || !strings.Contains(probe.Message, "Found /fs/vol/external01/install") {
		t.Fatalf("Probe failed with ftpiiu quirks: %+v", probe)
	}

	job, err := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 1,
		TitleID:       "00050000101EC500",
		TitleName:     "ACT IT OUT! A Game of Charades",
		LocalPath:     gameDir,
		RemoteFolder:  "ACT IT OUT! A Game of Charades [00050000101EC500]",
		FilesTotal:    2,
	})
	if err != nil {
		t.Fatalf("EnqueueFTPJob: %v", err)
	}

	if ok := w.runTransferBatch(context.Background(), cfg); !ok {
		t.Fatalf("expected runTransferBatch online=true")
	}
	gotJob, _ := st.GetFTPJob(job.ID)
	if gotJob.Status != store.FTPStatusTransferred || gotJob.FilesDone != 2 {
		t.Fatalf("expected transferred with ftpiiu 200/250 codes, got status=%s err=%q", gotJob.Status, gotJob.LastError)
	}
}

func TestFTPWorkerAutoInstallUSBGuardAndWiiloadTrigger(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/install"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/apps"), 0o755)

	srv := startMiniFTP(t, sdRoot)
	srv.ftpiiuQuirks = true
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.AutoInstallEnabled = true
	cfg.AutoInstallOnlyOnMenu = true
	cfg.AutoInstallMenuIdleSec = 0
	cfg.AutoInstallDeleteSD = true
	cfg.CallbackURL = "http://192.0.2.10:8840"
	_ = st.SaveSettings(cfg)

	w := New(st, filepath.Join(tmp, "dl"))
	var launchedBytes []byte
	w.sendWiiloadFn = func(ctx context.Context, h string, p int, payload []byte) error {
		launchedBytes = append([]byte(nil), payload...)
		return nil
	}

	// 1. Install wiiload.wps + WiiUAutoInstaller.wuhb via FTPiiU.
	res := w.InstallWiiloadPlugin(context.Background(), "wl-1", cfg)
	if !res.Success {
		t.Fatalf("InstallWiiloadPlugin failed: %+v", res)
	}
	wsAfterInst, _ := st.GetWorkerState()
	if !wsAfterInst.WiiloadInstalled || !wsAfterInst.AutoInstallerInstalled || !wsAfterInst.AutoInstallerUpToDate {
		t.Fatalf("expected wiiload + WiiUAutoInstaller detected as up-to-date after 1-click install, got %+v", wsAfterInst)
	}

	// 2. Create a transferred FTP job ready for USB install.
	job, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 10,
		TitleID:       "00050000101EC500",
		TitleName:     "ACT IT OUT! A Game of Charades",
		LocalPath:     "/tmp/dummy",
		RemoteFolder:  "ACT IT OUT! A Game of Charades [00050000101EC500]",
		FilesTotal:    1,
		BytesTotal:    1024,
	})
	_ = st.CompleteFTPJob(job.ID, 1, 1024, true)

	// 3. Without Men.pack (playing a game), worker MUST wait and NOT launch wiiload.
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); launched {
		t.Fatalf("should NOT launch wiiload while not on Wii U Menu")
	}
	got, _ := st.GetFTPJob(job.ID)
	if got.InstallStatus != store.InstallStatusWaitingMenu {
		t.Fatalf("expected waiting_menu, got %s", got.InstallStatus)
	}

	// 4. Add Wii U Menu marker Men.pack -> worker uploads manifest & pushes WUHB via wiiload!
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/content/Common/Package"), 0o755)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/content/Common/Package/Men.pack"), []byte("MENU"), 0o644)

	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); !launched {
		t.Fatalf("expected wiiload launch when on Wii U Menu")
	}
	if len(launchedBytes) < 1000 || string(launchedBytes[:4]) != "WUHB" {
		t.Fatalf("expected valid WUHB payload sent over wiiload, got %d bytes", len(launchedBytes))
	}
	manifestData, err := os.ReadFile(filepath.Join(sdRoot, "fs/vol/external01/install/.wiiu-autoinstall.cfg"))
	if err != nil || !strings.Contains(string(manifestData), "callback_host=192.0.2.10") || !strings.Contains(string(manifestData), "delete_sd=1") {
		t.Fatalf("unexpected manifest content: %q err=%v", string(manifestData), err)
	}

	// 5. Fallback SD result file reconciliation marks job installed & removes result file.
	resFile := filepath.Join(sdRoot, "fs/vol/external01/install/.wiiu-autoinstall-result.cfg")
	_ = os.WriteFile(resFile, []byte("1|ACT IT OUT! A Game of Charades [00050000101EC500]|installed|\n"), 0o644)
	online, _ := w.quickCheck(context.Background(), cfg)
	if !online {
		t.Fatalf("quickCheck expected online=true")
	}
	got2, _ := st.GetFTPJob(job.ID)
	if got2.InstallStatus != store.InstallStatusInstalled {
		t.Fatalf("expected reconciled status=installed, got %s", got2.InstallStatus)
	}
	if _, err := os.Stat(resFile); !os.IsNotExist(err) {
		t.Fatalf("expected result file cleaned up after reconciliation")
	}
}

func TestFTPWorkerInstallPerGameSDScanAndActions(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	installDir := filepath.Join(sdRoot, "fs/vol/external01/install")
	_ = os.MkdirAll(installDir, 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/content/Common/Package"), 0o755)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins/wiiload.wps"), []byte("WPS"), 0o644)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/content/Common/Package/Men.pack"), []byte("MENU"), 0o644)

	// Pre-existing SD folder + macOS AppleDouble junk file
	_ = os.MkdirAll(filepath.Join(installDir, "Legacy Game [0005000010101D00]"), 0o755)
	_ = os.WriteFile(filepath.Join(installDir, "._Planes Fire Rescue"), []byte("JUNK"), 0o644)

	srv := startMiniFTP(t, sdRoot)
	srv.ftpiiuQuirks = true
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.AutoInstallEnabled = true
	cfg.AutoInstallPerGame = true
	cfg.AutoInstallOnlyOnMenu = true
	_ = st.SaveSettings(cfg)

	dlDir := filepath.Join(tmp, "dl")
	g1 := filepath.Join(dlDir, "wup", "Game One [0005000010111100]")
	g2 := filepath.Join(dlDir, "wup", "Game Two [0005000010222200]")
	_ = os.MkdirAll(g1, 0o755)
	_ = os.MkdirAll(g2, 0o755)
	_ = os.WriteFile(filepath.Join(g1, "title.tmd"), []byte("TMD1"), 0o644)
	_ = os.WriteFile(filepath.Join(g2, "title.tmd"), []byte("TMD2"), 0o644)

	j1, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{DownloadJobID: 1, TitleID: "0005000010111100", TitleName: "Game One", LocalPath: g1, RemoteFolder: "Game One [0005000010111100]", FilesTotal: 1})
	j2, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{DownloadJobID: 2, TitleID: "0005000010222200", TitleName: "Game Two", LocalPath: g2, RemoteFolder: "Game Two [0005000010222200]", FilesTotal: 1})

	w := New(st, dlDir)
	wiiloadCalls := 0
	w.sendWiiloadFn = func(ctx context.Context, h string, p int, payload []byte) error {
		wiiloadCalls++
		return nil
	}

	// 1. Install-after-each-game: runTransferBatch MUST stop after transferring only Game One!
	if ok := w.runTransferBatch(context.Background(), cfg); !ok {
		t.Fatalf("runTransferBatch expected online=true")
	}
	got1, _ := st.GetFTPJob(j1.ID)
	got2, _ := st.GetFTPJob(j2.ID)
	if got1.Status != store.FTPStatusTransferred || got2.Status != store.FTPStatusQueued {
		t.Fatalf("expected only Game One transferred before USB install; got j1=%s j2=%s", got1.Status, got2.Status)
	}

	// 2. SD scan captured both Game One and Legacy Game, plus the ._ junk file!
	ws, _ := st.GetWorkerState()
	if len(ws.SDStaged) != 2 || ws.SDJunkCount != 1 {
		t.Fatalf("expected 2 SD staged folders and 1 junk file, got staged=%+v junk=%v", ws.SDStaged, ws.SDJunkFiles)
	}

	// 3. Clean ._ junk action removes the AppleDouble file
	cleanRes, launched := w.HandleSDAction(context.Background(), "clean-1", store.SDActionPayload{Action: "clean_sd_junk"}, cfg)
	if !cleanRes.Success || launched {
		t.Fatalf("clean_sd_junk unexpected result: res=%+v launched=%v", cleanRes, launched)
	}
	ws2, _ := st.GetWorkerState()
	if ws2.SDJunkCount != 0 {
		t.Fatalf("expected 0 junk files after cleanup, got %d", ws2.SDJunkCount)
	}

	// 4. Direct SD install action launches wiiload for pre-existing Legacy Game folder!
	instRes, launched := w.HandleSDAction(context.Background(), "inst-1", store.SDActionPayload{
		Action:  "install_sd_folders",
		Folders: []string{"Legacy Game [0005000010101D00]"},
	}, cfg)
	if !instRes.Success || !launched || wiiloadCalls != 1 {
		t.Fatalf("install_sd_folders failed: res=%+v launched=%v wiiloadCalls=%d", instRes, launched, wiiloadCalls)
	}
	manifestData, err := os.ReadFile(filepath.Join(installDir, ".wiiu-autoinstall.cfg"))
	if err != nil || !strings.Contains(string(manifestData), "job=0|Legacy Game [0005000010101D00]|") {
		t.Fatalf("unexpected direct SD manifest: %q err=%v", string(manifestData), err)
	}
}

func TestFTPWorkerStorageScanUninstallGuardsAndSDDelete(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	installDir := filepath.Join(sdRoot, "fs/vol/external01/install")
	oldGameDir := filepath.Join(installDir, "Old Staged Game [0005000010101D00]")
	_ = os.MkdirAll(filepath.Join(oldGameDir, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(oldGameDir, "title.tmd"), []byte("TMD"), 0o644)
	_ = os.WriteFile(filepath.Join(oldGameDir, "sub", "00000000.app"), []byte("APP"), 0o644)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/content/Common/Package"), 0o755)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins/wiiload.wps"), []byte("WPS"), 0o644)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/content/Common/Package/Men.pack"), []byte("MENU"), 0o644)

	srv := startMiniFTP(t, sdRoot)
	srv.ftpiiuQuirks = true
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.CallbackURL = "http://192.0.2.10:8840"
	_ = st.SaveSettings(cfg)

	w := New(st, filepath.Join(tmp, "dl"))
	wiiloadCalls := 0
	w.sendWiiloadFn = func(ctx context.Context, h string, p int, payload []byte) error {
		wiiloadCalls++
		return nil
	}

	// 1. Recursive SD folder delete removes nested folder & updates sd_staged snapshot.
	delRes, launched := w.HandleSDAction(context.Background(), "del-1", store.SDActionPayload{
		Action:  "delete_sd_folder",
		Folders: []string{"Old Staged Game [0005000010101D00]", "../wiiu"},
	}, cfg)
	if !delRes.Success || launched {
		t.Fatalf("delete_sd_folder failed: res=%+v launched=%v", delRes, launched)
	}
	if _, err := os.Stat(oldGameDir); !os.IsNotExist(err) {
		t.Fatalf("expected SD folder deleted recursively, stat err=%v", err)
	}

	// 2. Scan storage writes mode=scan manifest and launches wiiload.
	scanRes, launched := w.HandleSDAction(context.Background(), "scan-1", store.SDActionPayload{
		Action:       "scan_storage",
		TriggerLabel: "Manual scan test",
	}, cfg)
	if !scanRes.Success || !launched || wiiloadCalls != 1 {
		t.Fatalf("scan_storage failed: res=%+v launched=%v calls=%d", scanRes, launched, wiiloadCalls)
	}
	mData, _ := os.ReadFile(filepath.Join(installDir, ".wiiu-autoinstall.cfg"))
	if !strings.Contains(string(mData), "mode=scan") || !strings.Contains(string(mData), "callback_host=192.0.2.10") {
		t.Fatalf("unexpected scan manifest: %q", string(mData))
	}

	// 3. Uninstall guard MUST reject NAND (/vol/storage_mlc01) and system titles (00050010).
	badRes, launched := w.HandleSDAction(context.Background(), "uninst-bad", store.SDActionPayload{
		Action: "uninstall_usb_titles",
		Uninstalls: []store.UninstallTarget{
			{TitleID: "000500001010EC00", Path: "/vol/storage_mlc01/usr/title/00050000/1010ec00", Name: "NAND Game"},
			{TitleID: "0005001010040100", Path: "/vol/storage_usb01/usr/title/00050010/10040100", Name: "System Menu"},
		},
	}, cfg)
	if badRes.Success || launched {
		t.Fatalf("expected NAND/system uninstall refused, got res=%+v launched=%v", badRes, launched)
	}

	// 4. Valid USB game uninstall succeeds and writes mode=uninstall manifest.
	okRes, launched := w.HandleSDAction(context.Background(), "uninst-ok", store.SDActionPayload{
		Action: "uninstall_usb_titles",
		Uninstalls: []store.UninstallTarget{
			{TitleID: "000500001010EC00", Path: "/vol/storage_usb01/usr/title/00050000/1010ec00", Name: "Mario Kart 8"},
		},
	}, cfg)
	if !okRes.Success || !launched || wiiloadCalls != 2 {
		t.Fatalf("expected valid USB uninstall launched, got res=%+v launched=%v calls=%d", okRes, launched, wiiloadCalls)
	}
	mData2, _ := os.ReadFile(filepath.Join(installDir, ".wiiu-autoinstall.cfg"))
	if !strings.Contains(string(mData2), "mode=uninstall") || !strings.Contains(string(mData2), "uninstall=000500001010EC00|/vol/storage_usb01/usr/title/00050000/1010ec00|Mario Kart 8") {
		t.Fatalf("unexpected uninstall manifest: %q", string(mData2))
	}
}

func TestFTPWorkerMenuIdleDwellGuardAndActiveInstallExclusion(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/install"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/content/Common/Package"), 0o755)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins/wiiload.wps"), []byte("WPS"), 0o644)
	menPack := filepath.Join(sdRoot, "fs/vol/content/Common/Package/Men.pack")
	_ = os.WriteFile(menPack, []byte("MENU"), 0o644)

	srv := startMiniFTP(t, sdRoot)
	srv.ftpiiuQuirks = true
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.AutoInstallEnabled = true
	cfg.AutoInstallOnlyOnMenu = true
	cfg.AutoInstallMenuIdleSec = 120 // require 2 minutes continuous idle on Wii U Menu!
	_ = st.SaveSettings(cfg)

	job, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 1,
		TitleID:       "000500001010EC00",
		TitleName:     "Mario Kart 8",
		LocalPath:     "/tmp/dummy",
		RemoteFolder:  "Mario Kart 8 [000500001010EC00]",
		FilesTotal:    1,
		BytesTotal:    1024,
	})
	_ = st.CompleteFTPJob(job.ID, 1, 1024, true)

	w := New(st, filepath.Join(tmp, "dl"))
	now := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	w.nowFn = func() time.Time { return now }
	wiiloadCalls := 0
	w.sendWiiloadFn = func(ctx context.Context, h string, p int, payload []byte) error {
		wiiloadCalls++
		return nil
	}

	// 1. First sighting of Wii U Menu (t=0s): MUST NOT hijack immediately (user might be switching games!).
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); launched || wiiloadCalls != 0 {
		t.Fatalf("must NOT auto-install on first menu sighting (t=0s); launched=%v calls=%d", launched, wiiloadCalls)
	}

	// 2. 60s on menu (t=60s): still below 120s idle dwell -> MUST NOT launch.
	now = now.Add(60 * time.Second)
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); launched || wiiloadCalls != 0 {
		t.Fatalf("must NOT auto-install before 120s dwell (t=60s)")
	}

	// 3. User launches a game (Men.pack disappears at t=70s) -> dwell timer MUST reset!
	_ = os.Remove(menPack)
	now = now.Add(10 * time.Second)
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); launched {
		t.Fatalf("must NOT auto-install while playing a game")
	}

	// 4. User returns to menu at t=80s -> timer starts fresh at t=80s, so at t=140s (60s elapsed) still MUST NOT launch!
	_ = os.WriteFile(menPack, []byte("MENU"), 0o644)
	now = now.Add(10 * time.Second)
	_ = w.maybeTriggerUSBInstall(context.Background(), cfg)
	now = now.Add(60 * time.Second)
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); launched || wiiloadCalls != 0 {
		t.Fatalf("dwell timer failed to reset after leaving menu; launched at 60s")
	}

	// 5. After full 120s continuous idle on Wii U Menu (t=205s -> 125s continuous) -> NOW allowed to launch!
	now = now.Add(65 * time.Second)
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); !launched || wiiloadCalls != 1 {
		t.Fatalf("expected launch after 125s continuous idle on Wii U Menu; launched=%v calls=%d", launched, wiiloadCalls)
	}

	// 6. While install_status='installing', HasActiveInstallJobs MUST return true so FTP doesn't thrash SD!
	active, err := st.HasActiveInstallJobs(3 * time.Minute)
	if err != nil || !active {
		t.Fatalf("expected HasActiveInstallJobs=true during active USB install, got active=%v err=%v", active, err)
	}
}

func TestFTPWorkerPreemptsActiveTransferForInteractiveStorageScanAndDropsStaleActions(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/install"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/content/Common/Package"), 0o755)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins/wiiload.wps"), []byte("WPS"), 0o644)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/content/Common/Package/Men.pack"), []byte("MENU"), 0o644)

	srv := startMiniFTP(t, sdRoot)
	srv.ftpiiuQuirks = true
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.AutoInstallOnlyOnMenu = true
	cfg.AutoInstallMenuIdleSec = 180
	_ = st.SaveSettings(cfg)

	// 1. Stale SD action (>30s old) MUST be expired cleanly and NOT executed!
	w := New(st, filepath.Join(tmp, "dl"))
	wiiloadCalls := 0
	w.sendWiiloadFn = func(ctx context.Context, h string, p int, payload []byte) error {
		wiiloadCalls++
		return nil
	}
	staleRes, launched := w.HandleSDAction(context.Background(), "stale-1", store.SDActionPayload{
		Action:      "scan_storage",
		RequestedAt: time.Now().UTC().Add(-60 * time.Second).Format(time.RFC3339),
	}, cfg)
	if staleRes.Success || launched || wiiloadCalls != 0 {
		t.Fatalf("expected stale action expired without launching wiiload, got res=%+v launched=%v calls=%d", staleRes, launched, wiiloadCalls)
	}

	// 2. While runTransferBatch is actively mid-STOR uploading a large slow .app file,
	// requesting scan_storage MUST preempt mid-file (<1.5s), cleanly re-queue the job,
	// and allow scan_storage to launch wiiload immediately!
	dlDir := filepath.Join(tmp, "dl")
	bigDir := filepath.Join(dlDir, "wup", "Cars 3 [0005000010209900]")
	_ = os.MkdirAll(bigDir, 0o755)
	// 2 MB single .app file with throttled 4KB chunks -> would take ~10s without mid-file preemption.
	_ = os.WriteFile(filepath.Join(bigDir, "0000000A.app"), make([]byte, 2*1024*1024), 0o644)
	job, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 10,
		TitleID:       "0005000010209900",
		TitleName:     "Cars 3",
		LocalPath:     bigDir,
		RemoteFolder:  "Cars 3 [0005000010209900]",
		FilesTotal:    1,
	})

	storStarted := make(chan struct{}, 1)
	srv.mu.Lock()
	srv.storChunkDelay = 20 * time.Millisecond
	srv.onStorStart = func() {
		select {
		case storStarted <- struct{}{}:
		default:
		}
	}
	srv.mu.Unlock()

	batchDone := make(chan bool, 1)
	startAt := time.Now()
	go func() {
		batchDone <- w.runTransferBatch(context.Background(), cfg)
	}()

	select {
	case <-storStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for STOR to start")
	}

	// Trigger interactive storage scan MID-UPLOAD of 0000000A.app!
	_ = st.RequestSDAction("scan-midfile", store.SDActionPayload{Action: "scan_storage"})

	select {
	case online := <-batchDone:
		if !online {
			t.Fatalf("expected runTransferBatch to stay online=true after interactive preemption")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("runTransferBatch failed to preempt mid-file STOR within 2s")
	}
	if elapsed := time.Since(startAt); elapsed > 2*time.Second {
		t.Fatalf("mid-file preemption took too long: %v", elapsed)
	}

	got, _ := st.GetFTPJob(job.ID)
	if got.Status != store.FTPStatusQueued {
		t.Fatalf("expected active FTP job cleanly paused/re-queued for pending interactive action, got status=%s", got.Status)
	}

	// Now disable chunk delay and confirm the pending scan_storage executes cleanly immediately afterward!
	srv.mu.Lock()
	srv.storChunkDelay = 0
	srv.onStorStart = nil
	srv.mu.Unlock()

	reqID, payload, err := st.GetPendingSDAction()
	if err != nil || reqID != "scan-midfile" {
		t.Fatalf("expected scan-midfile still pending after preemption, got reqID=%q err=%v", reqID, err)
	}
	scanRes, launched := w.HandleSDAction(context.Background(), reqID, payload, cfg)
	if !scanRes.Success || !launched || wiiloadCalls != 1 {
		t.Fatalf("expected scan_storage to launch wiiload right after preemption, got res=%+v launched=%v calls=%d", scanRes, launched, wiiloadCalls)
	}
}

func TestFTPWorkerSDBackpressureStaleInstallRecoveryAnd450Retry(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	installDir := filepath.Join(sdRoot, "fs/vol/external01/install")
	_ = os.MkdirAll(installDir, 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/content/Common/Package"), 0o755)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/external01/wiiu/environments/aroma/plugins/wiiload.wps"), []byte("WPS"), 0o644)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/content/Common/Package/Men.pack"), []byte("MENU"), 0o644)

	srv := startMiniFTP(t, sdRoot)
	srv.ftpiiuQuirks = true
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.AutoInstallEnabled = true
	cfg.AutoInstallPerGame = true
	cfg.AutoInstallOnlyOnMenu = true
	cfg.AutoInstallMenuIdleSec = 0
	_ = st.SaveSettings(cfg)

	dlDir := filepath.Join(tmp, "dl")
	makeGame := func(folder string, size int) string {
		p := filepath.Join(dlDir, "wup", folder)
		_ = os.MkdirAll(p, 0o755)
		_ = os.WriteFile(filepath.Join(p, "title.tmd"), make([]byte, size), 0o644)
		return p
	}

	// 1. Transient 450 "Device or resource busy" MUST re-queue (NOT permanently fail)!
	busyDir := makeGame("FIFA 13 [000500001010D900]", 64)
	busyJob, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 1,
		TitleID:       "000500001010D900",
		TitleName:     "FIFA 13",
		LocalPath:     busyDir,
		RemoteFolder:  "FIFA 13 [000500001010D900]",
		FilesTotal:    1,
		BytesTotal:    64,
	})
	srv.mu.Lock()
	srv.failBusyOnce = true
	srv.mu.Unlock()

	w := New(st, dlDir)
	now := time.Date(2026, 12, 29, 7, 0, 0, 0, time.UTC)
	w.nowFn = func() time.Time { return now }
	wiiloadCalls := 0
	w.sendWiiloadFn = func(ctx context.Context, h string, p int, payload []byte) error {
		wiiloadCalls++
		return nil
	}

	_ = w.runTransferBatch(context.Background(), cfg)
	gotBusy, _ := st.GetFTPJob(busyJob.ID)
	if gotBusy.Status == store.FTPStatusFailed {
		t.Fatalf("450 Device or resource busy must NOT permanently fail job; got status=%s err=%q", gotBusy.Status, gotBusy.LastError)
	}

	// 2. Complete 3 staged games waiting to install -> 4th queued game MUST be paused by SD backpressure!
	for i := 1; i <= 3; i++ {
		j, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{
			DownloadJobID: int64(10 + i),
			TitleID:       fmt.Sprintf("000500001010000%d", i),
			TitleName:     fmt.Sprintf("Staged Game %d", i),
			LocalPath:     "/tmp/dummy",
			RemoteFolder:  fmt.Sprintf("Staged Game %d [000500001010000%d]", i, i),
			FilesTotal:    1,
			BytesTotal:    2 * 1024 * 1024 * 1024,
		})
		_ = st.CompleteFTPJob(j.ID, 1, 2*1024*1024*1024, true)
	}
	fourthDir := makeGame("Just Dance 4 [000500001010AE00]", 128)
	fourthJob, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 20,
		TitleID:       "000500001010AE00",
		TitleName:     "Just Dance 4",
		LocalPath:     fourthDir,
		RemoteFolder:  "Just Dance 4 [000500001010AE00]",
		FilesTotal:    1,
		BytesTotal:    128,
	})
	// Cancel busyJob so fourthJob is next up.
	_ = st.CancelFTPJob(busyJob.ID)

	_ = w.runTransferBatch(context.Background(), cfg)
	gotFourth, _ := st.GetFTPJob(fourthJob.ID)
	if gotFourth.Status != store.FTPStatusQueued {
		t.Fatalf("expected SD staging backpressure to pause 4th upload while 3 games wait for USB install, got status=%s", gotFourth.Status)
	}

	// 3. Stalled wiiload launch (e.g. Wii U stuck on User Select screen -> NO_ACTIVE_ACCOUNT):
	// launch marks jobs 'installing', leaves .wiiu-autoinstall.cfg untouched on SD while Men.pack remains present.
	// After 50s with zero progress, checkStalledInstallLaunch MUST recover them back to waiting_menu and block further uploads!
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); !launched || wiiloadCalls != 1 {
		t.Fatalf("expected initial wiiload launch; launched=%v calls=%d", launched, wiiloadCalls)
	}
	now = now.Add(50 * time.Second)
	recovered := w.checkStalledInstallLaunch(context.Background(), cfg)
	if !recovered {
		t.Fatalf("expected stalled launch detected & recovered when .wiiu-autoinstall.cfg remains untouched on Wii U Menu")
	}
	pending, _ := st.ListPendingInstallJobs()
	if len(pending) < 3 {
		t.Fatalf("expected stuck installing jobs recovered back to waiting_menu, got %d pending", len(pending))
	}
	// Backoff must prevent immediate re-spamming of wiiload.
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); launched {
		t.Fatalf("expected backoff to prevent immediate wiiload retry after stall")
	}

	// 4. Hard SD free-space safety floor: even with 0 pending games, if SD only has 12 GiB free
	// and next game is 4 GiB (leaving 8 GiB < 10 GiB safety floor), FTP MUST pause!
	for _, pj := range pending {
		_ = st.UpdateInstallStatus(pj.ID, store.InstallStatusInstalled, pj.BytesTotal, pj.BytesTotal, "")
	}
	now = now.Add(5 * time.Minute)
	_, _, _ = st.SaveWiiUStorageReport(store.StorageReportInput{
		Trigger:       "scan",
		USBTotalBytes: 500 * 1024 * 1024 * 1024,
		USBFreeBytes:  300 * 1024 * 1024 * 1024,
		SDTotalBytes:  128 * 1024 * 1024 * 1024,
		SDFreeBytes:   12 * 1024 * 1024 * 1024, // 12 GiB free on SD
	}, store.ServerDiskUsage{})
	_ = st.CancelFTPJob(fourthJob.ID)
	bigDir := makeGame("Big Game [000500001010BB00]", 64)
	bigJob, _ := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 21,
		TitleID:       "000500001010BB00",
		TitleName:     "Big Game",
		LocalPath:     bigDir,
		RemoteFolder:  "Big Game [000500001010BB00]",
		FilesTotal:    1,
		BytesTotal:    4 * 1024 * 1024 * 1024, // 4 GiB -> would drop SD below 10 GiB floor!
	})
	_ = w.runTransferBatch(context.Background(), cfg)
	gotBig, _ := st.GetFTPJob(bigJob.ID)
	if gotBig.Status != store.FTPStatusQueued {
		t.Fatalf("expected SD free-space safety floor (10 GiB) to pause 4 GiB upload on 12 GiB free SD, got status=%s", gotBig.Status)
	}
}

func TestKeepAwakeSyncModeDispatchesWithoutWiiload(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/install/Mario Kart 8 [000500001010EC00]"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/apps"), 0o755)
	markerPath := filepath.Join(sdRoot, "fs/vol/external01/wiiu/apps/.wiiu-sync-awake")
	_ = os.WriteFile(markerPath, []byte("sync_awake=1\n"), 0o644)

	srv := startMiniFTP(t, sdRoot)
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.AutoInstallEnabled = true
	cfg.AutoInstallOnlyOnMenu = true
	cfg.AutoInstallMenuIdleSec = 30
	_ = st.SaveSettings(cfg)

	job, err := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 1,
		TitleID:       "000500001010EC00",
		TitleName:     "Mario Kart 8",
		LocalPath:     filepath.Join(tmp, "dl"),
		RemoteFolder:  "Mario Kart 8 [000500001010EC00]",
		FilesTotal:    1,
		BytesTotal:    1024,
	})
	if err != nil {
		t.Fatalf("EnqueueFTPJob: %v", err)
	}
	_ = st.CompleteFTPJob(job.ID, 1, 1024, true)

	wiiloadCalls := 0
	w := New(st, tmp)
	w.sendWiiloadFn = func(ctx context.Context, h string, p int, payload []byte) error {
		wiiloadCalls++
		return nil
	}

	// 1. In Keep-Awake Sync Mode (no Men.pack, .wiiu-sync-awake present), worker writes manifest
	// ending with #END and dispatches immediately WITHOUT calling wiiload.
	if launched := w.maybeTriggerUSBInstall(context.Background(), cfg); !launched {
		t.Fatalf("expected Keep-Awake Sync Mode to dispatch pending USB install immediately")
	}
	if wiiloadCalls != 0 {
		t.Fatalf("expected 0 wiiload calls in Keep-Awake Sync Mode, got %d", wiiloadCalls)
	}
	raw, err := os.ReadFile(filepath.Join(sdRoot, "fs/vol/external01/install/.wiiu-autoinstall.cfg"))
	if err != nil {
		t.Fatalf("expected .wiiu-autoinstall.cfg on SD: %v", err)
	}
	if !strings.Contains(string(raw), "#END") {
		t.Fatalf("expected #END sentinel in manifest, got:\n%s", string(raw))
	}

	// 2. When Wii U returns to Home Menu (Men.pack mounted), detectCapabilities cleans up stale marker.
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/content/Common/Package"), 0o755)
	_ = os.WriteFile(filepath.Join(sdRoot, "fs/vol/content/Common/Package/Men.pack"), []byte("MENU"), 0o644)
	probe := w.Probe(context.Background(), "probe-cleanup", cfg)
	if !probe.Success || !probe.OnWiiUMenu {
		t.Fatalf("expected Probe on Wii U Menu to succeed, got %+v", probe)
	}
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale .wiiu-sync-awake marker deleted once back on Wii U Menu, err=%v", err)
	}
}

func TestFTPWorkerStallWatchdogAndBusyBackoff(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/install"), 0o755)
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/wiiu/apps"), 0o755)

	srv := startMiniFTP(t, sdRoot)
	host, port := srv.Addr()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	cfg.CallbackURL = "http://192.0.2.50:8840"
	_ = st.SaveSettings(cfg)

	dlDir := filepath.Join(tmp, "dl")
	gameDir := filepath.Join(dlDir, "wup", "Stall Test [0005000010990001]")
	_ = os.MkdirAll(gameDir, 0o755)
	_ = os.WriteFile(filepath.Join(gameDir, "00000000.app"), bytes.Repeat([]byte("A"), 2*1024*1024), 0o644)

	job, err := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 55,
		TitleID:       "0005000010990001",
		TitleName:     "Stall Test",
		LocalPath:     gameDir,
		RemoteFolder:  "Stall Test [0005000010990001]",
		FilesTotal:    1,
		BytesTotal:    2 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("EnqueueFTPJob: %v", err)
	}

	w := New(st, dlDir)
	w.stallTimeout = 800 * time.Millisecond
	w.busyBackoffBase = 5 * time.Second

	// 0. Probe / quickCheck auto-populates .wiiu-downloader-server.cfg on SD for Keep-Awake Direct HTTP Pull.
	if online, _ := w.quickCheck(context.Background(), cfg); !online {
		t.Fatalf("expected quickCheck online=true")
	}
	cfgRaw, err := os.ReadFile(filepath.Join(sdRoot, "fs/vol/external01/wiiu/apps/.wiiu-downloader-server.cfg"))
	if err != nil || !strings.Contains(string(cfgRaw), "callback_host=192.0.2.50") {
		t.Fatalf("expected .wiiu-downloader-server.cfg written on SD, err=%v raw=%q", err, string(cfgRaw))
	}

	// 1. 450 "Device or resource busy" on game file must close session (online=false), re-queue job, and set backoffUntil!
	srv.mu.Lock()
	srv.failBusyOnce = true
	srv.mu.Unlock()

	if online := w.runTransferBatch(context.Background(), cfg); online {
		t.Fatalf("expected 450 busy error to close FTP session cleanly (online=false)")
	}
	if w.consecutiveBusy != 1 || !w.backoffUntil.After(time.Now().Add(3*time.Second)) {
		t.Fatalf("expected backoffUntil set after 450 busy, got consecutive=%d backoff=%v", w.consecutiveBusy, time.Until(w.backoffUntil))
	}

	// 2. Stalled STOR (blocking TCP data socket) must abort cleanly via stall watchdog within ~2s!
	srv.mu.Lock()
	srv.storChunkDelay = 1500 * time.Millisecond
	srv.mu.Unlock()

	startAt := time.Now()
	online := w.runTransferBatch(context.Background(), cfg)
	elapsed := time.Since(startAt)
	if online {
		t.Fatalf("expected stalled STOR to close session cleanly (online=false)")
	}
	if elapsed > 4*time.Second {
		t.Fatalf("stall watchdog took too long: %v", elapsed)
	}
	got, _ := st.GetFTPJob(job.ID)
	if got.Status != store.FTPStatusQueued || !strings.Contains(got.LastError, "stalled") {
		t.Fatalf("expected stalled job cleanly re-queued with stall reason, got status=%s err=%q", got.Status, got.LastError)
	}
}

func TestFTPWorkerDoesNotReuseAbortedConnOnSyncPullHandoff(t *testing.T) {
	tmp := t.TempDir()
	sdRoot := filepath.Join(tmp, "wiiu_sd")
	_ = os.MkdirAll(filepath.Join(sdRoot, "fs/vol/external01/install"), 0o755)

	srv := startMiniFTP(t, sdRoot)
	host, port := srv.Addr()
	srv.mu.Lock()
	srv.storChunkDelay = 120 * time.Millisecond
	srv.mu.Unlock()

	st, err := store.Open(filepath.Join(tmp, "wiiu.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := store.DefaultSettings()
	cfg.FTPHost = host
	cfg.FTPPort = port
	_ = st.SaveSettings(cfg)

	dlDir := filepath.Join(tmp, "dl")
	gameDir := filepath.Join(dlDir, "wup", "Mario Luigi [00050000101A2200]")
	_ = os.MkdirAll(gameDir, 0o755)
	_ = os.WriteFile(filepath.Join(gameDir, "00000004.app"), bytes.Repeat([]byte("M"), 512*1024), 0o644)

	job, err := st.EnqueueFTPJob(store.EnqueueFTPInput{
		DownloadJobID: 32,
		TitleID:       "00050000101A2200",
		TitleName:     "Mario & Luigi: Partners in Time",
		LocalPath:     gameDir,
		RemoteFolder:  "Mario Luigi [00050000101A2200]",
		FilesTotal:    1,
		BytesTotal:    512 * 1024,
	})
	if err != nil {
		t.Fatalf("EnqueueFTPJob: %v", err)
	}

	// Simulate WiiUAutoInstaller resuming Direct HTTP Pull right after FTP started uploading.
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = st.TouchSyncPullHeartbeat(33, "HTTP Syncing Mario Sports Mix")
	}()

	w := New(st, dlDir)
	_ = w.runTransferBatch(context.Background(), cfg)

	got, err := st.GetFTPJob(job.ID)
	if err != nil {
		t.Fatalf("GetFTPJob: %v", err)
	}
	if got.Status != store.FTPStatusQueued {
		t.Fatalf("expected job cleanly re-queued for Direct HTTP Pull, got status=%s err=%q", got.Status, got.LastError)
	}
	if strings.Contains(got.LastError, "closed network connection") || strings.Contains(got.LastError, "creating folder") || got.LastError != "" {
		t.Fatalf("expected clean empty error on Direct HTTP Pull handoff (no reuse of aborted conn), got err=%q", got.LastError)
	}
}
