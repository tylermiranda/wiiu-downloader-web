# AGENTS.md

Instructions for AI coding and ops agents deploying, configuring, or modifying **Wii U Downloader Web**.

## Overview

Self-hosted, two-container Go + vanilla JS web application (embedded static assets, SQLite WAL DB, zero Node build step) paired with a C++ Wii U Aroma companion homebrew (`WiiUAutoInstaller.wuhb`).

- **`wiiu-web`** (`cmd/web`): HTTP/SSE server (`:8840`), catalog search, sequential NUS downloader, Cemu decryptor, 3-tier storage tracker, Web Push sender.
- **`wiiu-ftp-worker`** (`cmd/ftp-worker`): Autonomous background worker sharing SQLite `/data/wiiu-downloader.db` and `/downloads`. Polls Aroma `ftpiiu_plugin` (port `21`), resumes WUP uploads via `SIZE`, enforces SD backpressure guards, deploys bundled `WiiUAutoInstaller.wuhb` + `wiiload.wps`, and launches installs/scans over `wiiload` (port `4299`) only when the console is on the Wii U Menu.
- **`wiiu-homebrew/`**: C++ Aroma homebrew (`WiiUAutoInstaller.wuhb`) built reproducibly via `wiiu-homebrew/Dockerfile.wiiu` (`devkitpro/devkitppc` + `libmocha`) and embedded into `internal/ftpworker/assets/wiiu-autoinstaller.wuhb`.

---

## Automated Deployment & Setup Playbook

When asked to deploy and set up this project for a user:

### 1. Gather Environment Inputs First
Ask the user (or inspect the target host) for:
- Target host & stack directory (e.g. `./wiiu-downloader-web` or NAS compose directory)
- Host paths for `HOST_DATA_DIR` and `HOST_DOWNLOADS_DIR`, plus matching `PUID` / `PGID` (Linux default `1000:1000`, Unraid `99:100`)
- Timezone (`TZ`, e.g. `America/Chicago`) and optional `SERVER_NAME` label
- Docker host's **LAN IP** for `CALLBACK_URL` (e.g. `http://192.168.1.50:8840`)
- Wii U's **LAN IP** (with Aroma `ftpiiu_plugin` enabled on port `21`)
- Optional HTTPS origin (`PUBLIC_HTTPS_URL`, e.g. Tailscale Serve or reverse proxy) + `VAPID_SUBJECT` (`mailto:you@example.com`) if the user wants iOS Home Screen PWA push notifications

### 2. Deploy Containers
1. Fetch `compose.yaml` and `.env.example` (copy to `.env`):
   ```bash
   curl -fsSLO https://raw.githubusercontent.com/tylermiranda/wiiu-downloader-web/main/compose.yaml
   curl -fsSL https://raw.githubusercontent.com/tylermiranda/wiiu-downloader-web/main/.env.example -o .env
   ```
2. Populate `.env` (never commit `.env`), ensure `HOST_DATA_DIR` and `HOST_DOWNLOADS_DIR` exist and are writable by `PUID:PGID`, then run:
   ```bash
   docker compose pull && docker compose up -d
   ```
3. Verify health:
   ```bash
   curl -fsS http://127.0.0.1:${PORT:-8840}/api/health
   curl -fsS http://127.0.0.1:${PORT:-8840}/api/config
   ```

### 3. Configure Wii U FTP & 1-Click Auto-Installer via API
Replace `$BASE` with `http://<server-ip>:<port>` and `$WIIU_IP` with the Wii U's LAN IP:

1. **Save FTP & callback settings** (read-modify-write `GET /api/settings` -> `PUT /api/settings` so unrelated defaults are preserved):
   - Set `ftp_enabled: true`, `ftp_auto_queue: true`, `ftp_host: "$WIIU_IP"`, `ftp_port: 21`, `ftp_user: "anonymous"`, `auto_install_enabled: true`, `auto_install_delete_sd: true`, `callback_url: "$BASE"`.
2. **Test Wii U FTP connectivity & auto-detect SD path**:
   ```bash
   curl -fsS -X POST "$BASE/api/ftp/test" -H "Content-Type: application/json" -d '{}'
   ```
   - Expect `"success": true` and `"detected_path": "/fs/vol/external01/install"`.
   - If unreachable, ask the user to power on the Wii U to the Wii U Menu and confirm Aroma's `ftpiiu_plugin` is enabled (`L + Down + Select` -> FTPiiU).
3. **1-Click Install `WiiUAutoInstaller.wuhb` + `wiiload.wps` over FTP**:
   ```bash
   curl -fsS -X POST "$BASE/api/wiiu/install-wiiload" -H "Content-Type: application/json" -d '{}'
   ```
   - Uploads and byte-verifies `/fs/vol/external01/wiiu/apps/WiiUAutoInstaller.wuhb` and `/fs/vol/external01/wiiu/environments/aroma/plugins/wiiload.wps`.
4. **Tell the user to reboot their Wii U once** so Aroma loads `wiiload.wps`, and leave it on the Wii U Menu.
5. **Run the initial USB/SD storage scan** once back on the Wii U Menu:
   ```bash
   curl -fsS -X POST "$BASE/api/storage/scan" -H "Content-Type: application/json" -d '{}'
   ```
   Verify `GET $BASE/api/storage` returns populated `wiiu_usb` and `installed_titles`.

---

## Critical Gotchas & Safety Invariants

- **`CALLBACK_URL` must be plain HTTP on the LAN**: The Wii U homebrew HTTP client reports live install progress and storage scans to `CALLBACK_URL`. Do not set it to `localhost`, `127.0.0.1`, or an HTTPS endpoint the Wii U cannot validate.
- **No built-in auth**: Designed strictly for trusted LANs or private VPNs (Tailscale/WireGuard). Never expose port `8840` directly to the public internet without an authenticating reverse proxy.
- **Apple Web Push (`VAPID_SUBJECT`)**: Apple APNs rejects `.local` / `localhost` subjects. Leave `VAPID_SUBJECT` blank (uses the default Apple-compatible GitHub URL) or set a valid `mailto:you@yourdomain.com` / `https://...` URI.
- **USB-only installs**: `wiiu-homebrew/source/main.cpp` intentionally hardcodes `MCP_INSTALL_TARGET_USB`. Never change the install target to internal NAND (`mlc`).
- **Never interrupt active gameplay**: `wiiu-ftp-worker` checks Aroma's Wii U Menu state (`on_wiiu_menu`) before sending `wiiload` payloads. Keep this guard intact.
- **Zero personal data in git**: Never commit `.env`, `data/`, `downloads/`, `tasks/`, real LAN IPs, or personal hostnames.

---

## Development & Verification Commands

```bash
# Backend checks & full race test suite
go vet ./...
go test -v -race -count=1 ./...

# Frontend syntax checks (vanilla JS, no bundler)
node --check web/static/app.js
node --check web/static/sw.js

# Validate Compose files
docker compose --env-file .env.example config > /dev/null
docker compose --env-file .env.example -f compose.yaml -f compose.build.yaml config > /dev/null

# Verify embedded WUHB binary header
test "$(head -c 4 internal/ftpworker/assets/wiiu-autoinstaller.wuhb)" = "WUHB"

# Rebuild WiiUAutoInstaller.wuhb via Docker devkitPPC + libmocha
docker build --platform linux/amd64 -f wiiu-homebrew/Dockerfile.wiiu -t wiiu-autoinstaller-builder wiiu-homebrew
docker run --rm --platform linux/amd64 --entrypoint cat wiiu-autoinstaller-builder /project/WiiUAutoInstaller.wuhb \
  > internal/ftpworker/assets/wiiu-autoinstaller.wuhb
```
