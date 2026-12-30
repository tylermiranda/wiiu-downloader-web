package web

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

type syncFileEntry struct {
	relPath string
	size    int64
}

func sanitizeCfgValue(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ", "|", " ").Replace(strings.TrimSpace(s))
}

func writeCfgText(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

func isAllowedSyncUninstall(u store.UninstallTarget) bool {
	tid := strings.ToUpper(strings.TrimSpace(u.TitleID))
	if len(tid) != 16 {
		return false
	}
	for _, ch := range tid {
		if !((ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	high := tid[:8]
	if high != "00050000" && high != "0005000E" && high != "0005000C" && high != "00050002" {
		return false
	}
	p := strings.TrimSpace(u.Path)
	return strings.HasPrefix(p, "/vol/storage_usb") && !strings.Contains(p, "..") && !strings.ContainsAny(p, "\r\n|")
}

func collectSyncLocalFiles(localRoot string) ([]syncFileEntry, int64, error) {
	var out []syncFileEntry
	var total int64
	err := filepath.WalkDir(localRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), "._") || d.Name() == ".DS_Store" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(localRoot, p)
		if err != nil {
			return err
		}
		out = append(out, syncFileEntry{
			relPath: filepath.ToSlash(rel),
			size:    info.Size(),
		})
		total += info.Size()
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].relPath < out[j].relPath
	})
	return out, total, nil
}

// handleSyncNext lets WiiUAutoInstaller in Keep-Awake Sync Mode poll directly over LAN HTTP
// for interactive actions (scan/uninstall/install) or queued WUP transfers — completely bypassing
// Aroma's ftpiiu_plugin for multi-hour queues.
func (s *Server) handleSyncNext(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.store.GetSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	srvName := sanitizeCfgValue(s.runtimeCfg.ServerName)
	if srvName == "" {
		srvName = "Server"
	}

	// 1. Priority 1: Interactive Web UI actions (scan_storage, uninstall_usb_titles, install_sd_folders)
	if reqID, payload, err := s.store.GetPendingSDAction(); err == nil && reqID != "" {
		expired := false
		if payload.RequestedAt != "" {
			if t, parseErr := time.Parse(time.RFC3339, payload.RequestedAt); parseErr == nil && time.Since(t) > 30*time.Second {
				expired = true
			}
		}
		if expired {
			_ = s.store.SaveSDActionResult(store.ActionResult{
				RequestID: reqID,
				Success:   false,
				Message:   "Request expired before Wii U picked it up — please tap again.",
				CheckedAt: time.Now().UTC().Format(time.RFC3339),
			})
		} else {
			switch payload.Action {
			case "scan_storage":
				lbl := sanitizeCfgValue(payload.TriggerLabel)
				if lbl == "" {
					lbl = "Manual storage scan"
				}
				_ = s.store.TouchSyncPullHeartbeat(0, "Scanning Wii U storage (Direct HTTP Sync)...")
				_ = s.store.SaveSDActionResult(store.ActionResult{
					RequestID: reqID,
					Success:   true,
					Message:   "Scanning Wii U USB & SD storage (~5s) over Direct HTTP Sync...",
					CheckedAt: time.Now().UTC().Format(time.RFC3339),
				})
				s.BroadcastNow()
				var sb strings.Builder
				sb.WriteString("action=scan\n")
				fmt.Fprintf(&sb, "server_name=%s\n", srvName)
				fmt.Fprintf(&sb, "trigger_label=%s\n", lbl)
				sb.WriteString("#END\n")
				writeCfgText(w, sb.String())
				return

			case "uninstall_usb_titles":
				var valid []store.UninstallTarget
				seen := make(map[string]struct{})
				for _, u := range payload.Uninstalls {
					u.TitleID = strings.ToUpper(strings.TrimSpace(u.TitleID))
					u.Path = strings.TrimSpace(u.Path)
					if !isAllowedSyncUninstall(u) {
						continue
					}
					if _, dup := seen[u.TitleID]; dup {
						continue
					}
					seen[u.TitleID] = struct{}{}
					valid = append(valid, u)
				}
				if len(valid) == 0 {
					_ = s.store.SaveSDActionResult(store.ActionResult{
						RequestID: reqID,
						Success:   false,
						Message:   "Refused: no valid USB game, update, or DLC titles specified.",
						CheckedAt: time.Now().UTC().Format(time.RFC3339),
					})
					s.BroadcastNow()
				} else {
					_ = s.store.TouchSyncPullHeartbeat(0, fmt.Sprintf("Uninstalling %d title(s) (Direct HTTP Sync)...", len(valid)))
					msg := fmt.Sprintf("Uninstalling %d title(s) from Wii U USB (save data preserved)...", len(valid))
					if len(valid) == 1 && valid[0].Name != "" {
						msg = fmt.Sprintf("Uninstalling %s from Wii U USB (save data preserved)...", valid[0].Name)
					}
					_ = s.store.SaveSDActionResult(store.ActionResult{
						RequestID: reqID,
						Success:   true,
						Message:   msg,
						CheckedAt: time.Now().UTC().Format(time.RFC3339),
					})
					s.BroadcastNow()
					var sb strings.Builder
					sb.WriteString("action=uninstall\n")
					fmt.Fprintf(&sb, "server_name=%s\n", srvName)
					if lbl := sanitizeCfgValue(payload.TriggerLabel); lbl != "" {
						fmt.Fprintf(&sb, "trigger_label=%s\n", lbl)
					}
					for _, u := range valid {
						name := sanitizeCfgValue(u.Name)
						if name == "" {
							name = u.TitleID
						}
						fmt.Fprintf(&sb, "uninstall=%s|%s|%s\n", u.TitleID, u.Path, name)
					}
					sb.WriteString("#END\n")
					writeCfgText(w, sb.String())
					return
				}

			case "install_sd_folders":
				var targets []string
				for _, f := range payload.Folders {
					f = strings.TrimSpace(f)
					if f == "" || strings.Contains(f, "/") || strings.Contains(f, "\\") || strings.Contains(f, "..") || strings.HasPrefix(f, ".") {
						continue
					}
					targets = append(targets, f)
				}
				if len(targets) > 0 {
					allFTPJobs, _ := s.store.ListFTPJobs()
					jobByFolder := make(map[string]store.FTPJob)
					for _, fj := range allFTPJobs {
						key := strings.ToLower(fj.RemoteFolder)
						if _, ok := jobByFolder[key]; !ok {
							jobByFolder[key] = fj
						}
					}
					var sb strings.Builder
					sb.WriteString("action=install\n")
					fmt.Fprintf(&sb, "server_name=%s\n", srvName)
					if cfg.AutoInstallDeleteSD {
						sb.WriteString("delete_sd=1\n")
					} else {
						sb.WriteString("delete_sd=0\n")
					}
					for _, folder := range targets {
						var jid int64
						titleName := folder
						if fj, ok := jobByFolder[strings.ToLower(folder)]; ok {
							jid = fj.ID
							if fj.TitleName != "" {
								titleName = fj.TitleName
							}
							_ = s.store.UpdateInstallStatus(fj.ID, store.InstallStatusInstalling, 0, fj.BytesTotal, "")
						}
						fmt.Fprintf(&sb, "job=%d|%s|%s\n", jid, sanitizeCfgValue(folder), sanitizeCfgValue(titleName))
					}
					sb.WriteString("#END\n")
					_ = s.store.TouchSyncPullHeartbeat(0, fmt.Sprintf("Installing %d SD title(s) to USB...", len(targets)))
					_ = s.store.SaveSDActionResult(store.ActionResult{
						RequestID: reqID,
						Success:   true,
						Message:   fmt.Sprintf("Installing %d staged title(s) to Wii U USB (Direct HTTP Sync)...", len(targets)),
						CheckedAt: time.Now().UTC().Format(time.RFC3339),
					})
					s.BroadcastNow()
					writeCfgText(w, sb.String())
					return
				}
			}
		}
	}

	// 2. Priority 2: Pending already-staged USB installs (clear SD before pulling next game!)
	if cfg.AutoInstallEnabled {
		if pending, err := s.store.ListPendingInstallJobs(); err == nil && len(pending) > 0 {
			var sb strings.Builder
			sb.WriteString("action=install\n")
			fmt.Fprintf(&sb, "server_name=%s\n", srvName)
			if cfg.AutoInstallDeleteSD {
				sb.WriteString("delete_sd=1\n")
			} else {
				sb.WriteString("delete_sd=0\n")
			}
			seen := make(map[string]struct{}, len(pending))
			count := 0
			for _, j := range pending {
				key := strings.ToLower(strings.TrimSpace(j.RemoteFolder))
				if key == "" {
					continue
				}
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				count++
				fmt.Fprintf(&sb, "job=%d|%s|%s\n", j.ID, sanitizeCfgValue(j.RemoteFolder), sanitizeCfgValue(j.TitleName))
				_ = s.store.UpdateInstallStatus(j.ID, store.InstallStatusInstalling, 0, j.BytesTotal, "")
			}
			if count > 0 {
				sb.WriteString("#END\n")
				_ = s.store.TouchSyncPullHeartbeat(0, fmt.Sprintf("Installing %s to Wii U USB...", pending[0].TitleName))
				s.BroadcastNow()
				writeCfgText(w, sb.String())
				return
			}
		}
	}

	// 3. Priority 3: Claim next queued transfer job for Direct HTTP Pull (only when sync is enabled)
	if cfg.FTPEnabled {
		if job, ok, err := s.store.ClaimNextFTPJob(); err == nil && ok {
			absBase, errBase := filepath.Abs(s.downloadsDir)
			absJob, errJob := filepath.Abs(job.LocalPath)
			if errBase != nil || errJob != nil || !strings.HasPrefix(absJob, absBase+string(os.PathSeparator)) {
				_ = s.store.FailFTPJob(job.ID, "invalid local WUP path outside downloads directory")
			} else if files, totalBytes, err := collectSyncLocalFiles(absJob); err != nil || len(files) == 0 {
				msg := "local WUP directory missing or empty"
				if err != nil {
					msg = err.Error()
				}
				_ = s.store.FailFTPJob(job.ID, msg)
			} else {
				_ = s.store.UpdateFTPProgress(job.ID, 0, len(files), "Starting HTTP pull...", 0, totalBytes, 0)
				_ = s.store.TouchSyncPullHeartbeat(job.ID, fmt.Sprintf("HTTP Syncing %s to Wii U", job.TitleName))
				s.BroadcastNow()

				var sb strings.Builder
				sb.WriteString("action=pull_install\n")
				fmt.Fprintf(&sb, "server_name=%s\n", srvName)
				fmt.Fprintf(&sb, "job_id=%d\n", job.ID)
				fmt.Fprintf(&sb, "remote_folder=%s\n", sanitizeCfgValue(job.RemoteFolder))
				fmt.Fprintf(&sb, "title_name=%s\n", sanitizeCfgValue(job.TitleName))
				if cfg.AutoInstallDeleteSD {
					sb.WriteString("delete_sd=1\n")
				} else {
					sb.WriteString("delete_sd=0\n")
				}
				if cfg.AutoInstallEnabled {
					sb.WriteString("auto_install=1\n")
				} else {
					sb.WriteString("auto_install=0\n")
				}
				fmt.Fprintf(&sb, "total_bytes=%d\n", totalBytes)
				fmt.Fprintf(&sb, "file_count=%d\n", len(files))
				for _, f := range files {
					fmt.Fprintf(&sb, "file=%s|%d\n", f.relPath, f.size)
				}
				sb.WriteString("#END\n")
				log.Printf("[wiiu-web] direct HTTP sync assigned job #%d: %s (%d files, %d bytes)", job.ID, job.TitleName, len(files), totalBytes)
				writeCfgText(w, sb.String())
				return
			}
		}
	}

	// 4. Idle — report whether NUS downloads are still actively running so auto-exit waits cleanly!
	dlActive, _ := s.store.HasActiveDownloadJobs()
	statusMsg := "Keep-Awake Sync Mode (Direct HTTP) — queue empty"
	if dlActive {
		statusMsg = "Keep-Awake Sync Mode (Direct HTTP) — waiting for NUS download"
	}
	_ = s.store.TouchSyncPullHeartbeat(0, statusMsg)
	s.BroadcastNow()

	var sb strings.Builder
	sb.WriteString("action=idle\n")
	fmt.Fprintf(&sb, "server_name=%s\n", srvName)
	if dlActive {
		sb.WriteString("downloads_active=1\n")
	} else {
		sb.WriteString("downloads_active=0\n")
	}
	sb.WriteString("#END\n")
	writeCfgText(w, sb.String())
}

// handleSyncJobFile streams an individual WUP file from a queued job over LAN HTTP with
// full RFC 7233 Range resume support (206 Partial Content + exact Content-Length).
func (s *Server) handleSyncJobFile(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := s.store.GetFTPJob(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "sync job not found")
		return
	}
	if job.Status == store.FTPStatusCancelled {
		writeError(w, http.StatusConflict, "sync job cancelled")
		return
	}

	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	if rel == "" || strings.Contains(rel, "\\") || strings.Contains(rel, "..") || strings.HasPrefix(rel, "/") {
		writeError(w, http.StatusBadRequest, "invalid file path")
		return
	}
	cleaned := filepath.Clean(filepath.FromSlash(rel))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(os.PathSeparator)) {
		writeError(w, http.StatusBadRequest, "invalid file path")
		return
	}

	absBase, errBase := filepath.Abs(s.downloadsDir)
	absJob, errJob := filepath.Abs(job.LocalPath)
	if errBase != nil || errJob != nil || !strings.HasPrefix(absJob, absBase+string(os.PathSeparator)) {
		writeError(w, http.StatusForbidden, "job path outside downloads root")
		return
	}

	absFile := filepath.Join(absJob, cleaned)
	if !strings.HasPrefix(absFile, absJob+string(os.PathSeparator)) {
		writeError(w, http.StatusForbidden, "file path outside job directory")
		return
	}

	fp, err := os.Open(absFile)
	if err != nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	defer fp.Close()

	st, err := fp.Stat()
	if err != nil || st.IsDir() {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}

	_ = s.store.TouchSyncPullHeartbeat(job.ID, fmt.Sprintf("HTTP Syncing %s (%s)", job.TitleName, filepath.Base(absFile)))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, filepath.Base(absFile), st.ModTime(), fp)
}

// handleSyncJobProgress receives live HTTP pull telemetry and completion/requeue transitions from WiiUAutoInstaller.
func (s *Server) handleSyncJobProgress(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid job id")
		return
	}
	job, err := s.store.GetFTPJob(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "sync job not found")
		return
	}

	var req struct {
		Status      string `json:"status"`
		FilesDone   int    `json:"files_done"`
		FilesTotal  int    `json:"files_total"`
		CurrentFile string `json:"current_file"`
		BytesDone   int64  `json:"bytes_done"`
		BytesTotal  int64  `json:"bytes_total"`
		SpeedBPS    int64  `json:"speed_bps"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	if job.Status == store.FTPStatusCancelled {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": true})
		return
	}

	cfg, _ := s.store.GetSettings()
	switch strings.ToLower(strings.TrimSpace(req.Status)) {
	case "transferring":
		_ = s.store.UpdateDirectHTTPSyncProgress(job.ID, req.FilesDone, req.FilesTotal, req.CurrentFile, req.BytesDone, req.BytesTotal, req.SpeedBPS)
		_ = s.store.TouchSyncPullHeartbeat(job.ID, fmt.Sprintf("HTTP Syncing %s (%s)", job.TitleName, req.CurrentFile))
	case "transferred":
		filesTotal := req.FilesTotal
		if filesTotal <= 0 {
			filesTotal = job.FilesTotal
		}
		bytesTotal := req.BytesTotal
		if bytesTotal <= 0 {
			bytesTotal = job.BytesTotal
		}
		_ = s.store.CompleteFTPJob(job.ID, filesTotal, bytesTotal, cfg.AutoInstallEnabled)
		if cfg.AutoInstallEnabled {
			_ = s.store.UpdateInstallStatus(job.ID, store.InstallStatusInstalling, 0, bytesTotal, "")
			_ = s.store.TouchSyncPullHeartbeat(0, fmt.Sprintf("Installing %s to Wii U USB...", job.TitleName))
		} else {
			_ = s.store.TouchSyncPullHeartbeat(0, fmt.Sprintf("HTTP Synced %s to Wii U SD", job.TitleName))
			_ = s.store.EnqueueNotification("ftp_done", "Synced to Wii U SD", fmt.Sprintf("%s finished syncing to your Wii U SD card.", job.TitleName), fmt.Sprintf("ftp-%d", job.ID), "/#library")
			if s.pushSvc != nil {
				s.pushSvc.Notify()
			}
		}
		if cfg.FTPDeleteAfterTransfer && job.LocalPath != "" && s.downloadsDir != "" {
			absBase, errBase := filepath.Abs(s.downloadsDir)
			absTarget, errTarget := filepath.Abs(job.LocalPath)
			if errBase == nil && errTarget == nil && strings.HasPrefix(absTarget, absBase+string(os.PathSeparator)) {
				_ = os.RemoveAll(absTarget)
			}
		}
		log.Printf("[wiiu-web] direct HTTP sync complete for job #%d: %s (%d files, %d bytes)", job.ID, job.TitleName, filesTotal, bytesTotal)
	case "requeue":
		msg := strings.TrimSpace(req.Error)
		if msg == "" {
			msg = "Paused during Direct HTTP Sync — will resume"
		}
		_ = s.store.RequeueFTPJob(job.ID, msg)
		_ = s.store.TouchSyncPullHeartbeat(0, "Keep-Awake Sync Mode (Direct HTTP)")
	case "failed":
		msg := strings.TrimSpace(req.Error)
		if msg == "" {
			msg = "Direct HTTP Sync failed on Wii U"
		}
		_ = s.store.FailFTPJob(job.ID, msg)
		_ = s.store.TouchSyncPullHeartbeat(0, "Direct HTTP Sync error")
		_ = s.store.EnqueueNotification("error", "Wii U Sync Failed", fmt.Sprintf("%s: %s", job.TitleName, msg), fmt.Sprintf("ftp-err-%d", job.ID), "/#library")
		if s.pushSvc != nil {
			s.pushSvc.Notify()
		}
	default:
		writeError(w, http.StatusBadRequest, "unsupported status")
		return
	}

	s.BroadcastNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
