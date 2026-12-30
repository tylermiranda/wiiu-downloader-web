# Wii U Downloader Web

[![CI](https://github.com/tylermiranda/wiiu-downloader-web/actions/workflows/ci.yml/badge.svg)](https://github.com/tylermiranda/wiiu-downloader-web/actions/workflows/ci.yml)
[![Release](https://github.com/tylermiranda/wiiu-downloader-web/actions/workflows/release.yml/badge.svg)](https://github.com/tylermiranda/wiiu-downloader-web/actions/workflows/release.yml)
[![License: GPL v3](https://img.shields.io/badge/License-GPLv3-blue.svg)](LICENSE)
[![GHCR](https://img.shields.io/badge/GHCR-amd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white)](https://github.com/tylermiranda?tab=packages&repo_name=wiiu-downloader-web)

A self-hosted, mobile-first web application and autonomous companion pipeline for browsing the Wii U catalog, downloading official NUS packages, transferring them over FTP to an Aroma-modded Wii U, auto-installing them hands-free to your USB drive, and tracking/managing console & server storage over time.

Built in Go + vanilla JS (zero Node build chain, embedded static assets, SQLite persistence) with a custom C++ Wii U Aroma companion homebrew (`WiiUAutoInstaller.wuhb`).

<p align="center">
  <img src="docs/screenshots/catalog-desktop.png" alt="Wii U Downloader Web — Catalog View" width="100%" />
</p>

---

## Key Features

- **Rich Searchable Catalog**: Filter by region (`USA`, `EUR`, `JPN`, `All`), platform (`Wii U Only`, Virtual Console), category (`Games`, `Updates`, `DLC`, `Demos`), multiplayer support (`Local Couch`, `4+ Players`, `Online`), hide already-owned titles, and sort by Metacritic rating, release date, or title. Includes box art, synopses, controller tags, and quick links to gameplay videos and reviews.
- **Background NUS Downloader & Optional Decryption**: Sequential queue with pause/resume/cancel, live byte & speed telemetry over SSE, FAT32-safe folder naming, and on-demand decryption or single-file extraction.
- **Autonomous Wii U FTP Worker**: Separate container that detects when your Wii U comes online (Aroma `ftpiiu_plugin`), resumes partial uploads via `SIZE` verification, auto-retries transient FTP errors, guards SD free space with backpressure limits, and preempts uploads immediately when you trigger an interactive action.
- **Hands-Free USB-Only Auto-Installer (`WiiUAutoInstaller.wuhb`)**:
  - **1-Click Install** directly from the Web UI over FTP (installs both `WiiUAutoInstaller.wuhb` and `wiiload.wps` with byte-size verification).
  - Hardcoded to **USB storage only** (`MCP_INSTALL_TARGET_USB`) — never writes to internal NAND (`mlc`).
  - **Gameplay-Safe**: Checks whether the console is on the Wii U Menu before launching — never interrupts someone playing a game.
  - Automatically deletes staged SD install files after verified installation and returns cleanly to the Wii U Menu.
- **3-Tier Storage Manager & History**: Tracks Wii U USB HDD, Wii U SD Card, and Server Archive capacity over time with an interactive trend chart, remote USB title uninstallation, low-space alerts, and one-click pruning of already-installed server archives.
- **Mobile-First iOS/Android PWA & Web Push**: Touch-optimized responsive layout with lock-screen Web Push notifications for completed downloads, FTP transfers, USB installs, low USB storage, and errors.

<p align="center">
  <img src="docs/screenshots/storage-desktop.png" alt="3-Tier Storage Manager & Capacity History" width="68%" />
  &nbsp;
  <img src="docs/screenshots/mobile-pwa.png" alt="Mobile PWA Catalog View" width="28%" />
</p>

---

## Architecture

```mermaid
flowchart LR
    UI["Web UI / iOS PWA<br/>(Desktop &amp; Mobile)"]
    WEB["wiiu-web<br/>Go HTTP + SSE + NUS Downloader"]
    DB[("SQLite + Local Archive<br/>/data &amp; /downloads")]
    FTP["wiiu-ftp-worker<br/>Autonomous FTP &amp; wiiload"]
    WIIU["Wii U (Aroma CFW)<br/>ftpiiu_plugin + wiiload.wps"]
    APP["WiiUAutoInstaller.wuhb<br/>USB-Only MCP Installer + Storage Scanner"]

    UI <-->|"HTTP / SSE / Web Push"| WEB
    WEB <--> DB
    FTP <--> DB
    FTP -->|"FTP Upload (Port 21)<br/>+ 1-Click Companion Install"| WIIU
    FTP -->|"wiiload Launch (Port 4299)<br/>Only on Wii U Menu"| APP
    APP -->|"Install to USB HDD<br/>&amp; Clean SD Staging"| WIIU
    APP -->|"Live Progress &amp;<br/>Storage Report Callback"| WEB
```

---

## Quick Start with an AI Agent (Copy & Paste)

Using **Claude Code**, **Antigravity**, **Cursor**, **Codex**, or **OpenCode**? Paste this prompt to have your agent deploy the stack, configure `.env`, connect to your Wii U, and run the 1-click Auto-Installer setup for you:

````text
Set up Wii U Downloader Web from https://github.com/tylermiranda/wiiu-downloader-web for me.

1. Read https://raw.githubusercontent.com/tylermiranda/wiiu-downloader-web/main/AGENTS.md, compose.yaml, and .env.example first.
2. Ask me for any details you can't detect automatically: target host/directory, data & downloads paths (with matching PUID/PGID), timezone, optional SERVER_NAME, my server's LAN IP (for CALLBACK_URL), my Wii U's LAN IP, and an optional HTTPS URL + email if I want iOS Web Push notifications.
3. Download compose.yaml and .env.example, write .env (never commit it), ensure directories have the right ownership, and start the stack with `docker compose pull && docker compose up -d`.
4. Verify `/api/health` and `/api/config`.
5. Configure my Wii U IP and LAN `callback_url` via `PUT /api/settings`, run `POST /api/ftp/test`, and if my Wii U is online with Aroma FTPiiU enabled, trigger the 1-click install of `WiiUAutoInstaller.wuhb` + `wiiload.wps` via `POST /api/wiiu/install-wiiload`.
6. Remind me to reboot my Wii U once so Aroma loads `wiiload.wps`, then run `POST /api/storage/scan` to verify end-to-end storage reporting.

Important guardrails:
- `CALLBACK_URL` must be a plain HTTP LAN URL reachable from my Wii U (e.g. `http://192.168.1.50:8840`, never localhost).
- Keep port 8840 LAN/VPN-only (no built-in auth).
````

*(Working from a local git clone? Agents automatically pick up [`AGENTS.md`](AGENTS.md) at the repository root with the full API reference, safety invariants, and build/test commands.)*

---

## Quick Start (Docker Compose)

Prebuilt multi-arch images (`linux/amd64` and `linux/arm64`) are published to GitHub Container Registry on every release.

```bash
mkdir wiiu-downloader-web && cd wiiu-downloader-web
curl -O https://raw.githubusercontent.com/tylermiranda/wiiu-downloader-web/main/compose.yaml
curl -o .env https://raw.githubusercontent.com/tylermiranda/wiiu-downloader-web/main/.env.example

# Edit .env to set your timezone, UID/GID, paths, and server LAN CALLBACK_URL
nano .env

docker compose up -d
```

Open **`http://<your-server-ip>:8840`** in your browser.

> **Using Unraid, Synology, or custom UIDs?** Set `PUID` and `PGID` in `.env` (for example `PUID=99`, `PGID=100` on Unraid) and point `HOST_DATA_DIR` / `HOST_DOWNLOADS_DIR` to your preferred host directories.

---

## Wii U Auto-Installer Setup Guide

The companion homebrew **`WiiUAutoInstaller.wuhb`** (paired with Aroma's `wiiload.wps` plugin) enables hands-free USB game installation, live progress reporting, remote storage scans, and remote USB title uninstallation directly from the web UI.

### Prerequisites on Your Wii U

1. **Aroma Custom Firmware** installed on your Wii U ([wiiu.hacks.guide](https://wiiu.hacks.guide)).
2. **FTPiiU Aroma Plugin** (`ftpiiu.wps`) installed and enabled in your Aroma plugin menu (`L + Down + Select` → **FTPiiU** → enable FTP server on port `21`; *"Allow access to system files"* is **not** required — SD card access is all that's needed).
3. A **Wii U-formatted USB drive** plugged into the console (the Auto-Installer installs exclusively to USB storage to keep internal NAND safe).
4. Both your server and Wii U connected to the **same local network (LAN)**.

---

### Option A: 1-Click Install from the Web UI (Recommended)

You do **not** need to remove your Wii U's SD card. Both `WiiUAutoInstaller.wuhb` and `wiiload.wps` are bundled inside `wiiu-ftp-worker` and can be deployed over FTP in one click:

<p align="center">
  <img src="docs/screenshots/auto-installer-setup.png" alt="1-Click Wii U Auto-Installer Setup in Settings" width="85%" />
</p>

1. Turn on your Wii U and leave it on the **Wii U Menu** (with `ftpiiu` running).
2. In the Web UI, click the **Settings** (gear) button in the top-right corner.
3. Under **Wii U FTP Sync Worker**, enter your Wii U's local IP address (e.g. `192.168.1.100`) and port (`21`).
4. Under **Wii U Auto-Installer (USB Only)**, verify the **Server Callback URL** points to your Docker host's LAN IP and port (e.g. `http://192.168.1.50:8840`) — this is how the Wii U sends live install progress and storage reports back to the web app.
5. Click **Save Settings**, then **Test Wii U FTP** to verify the connection.
6. Click the blue **`1-Click Install / Update Wii U Auto-Installer + wiiload.wps`** button (also surfaced automatically as a banner in the **Library** and **Storage** tabs whenever either file is missing or outdated).
   - The worker uploads and byte-verifies:
     - `/fs/vol/external01/wiiu/apps/WiiUAutoInstaller.wuhb`
     - `/fs/vol/external01/wiiu/environments/aroma/plugins/wiiload.wps`
   - Status pills in Settings update live to show `wiiload.wps: Installed` and `WiiUAutoInstaller.wuhb: Up to Date`.
7. **Reboot your Wii U once** so Aroma loads the new `wiiload.wps` plugin.
8. Once back on the Wii U Menu, open the **Storage** tab and tap **Scan Wii U Storage & Games** to confirm everything works end-to-end!

---

### Option B: Manual SD Card Install (No FTP Required)

If you prefer copying files onto your SD card manually from a computer:

1. Download **`WiiUAutoInstaller.wuhb`** from the [latest GitHub Release](https://github.com/tylermiranda/wiiu-downloader-web/releases/latest) (verify checksum with `WiiUAutoInstaller.wuhb.sha256` if desired).
2. Download **`wiiload.wps`** from [wiiu-env/wiiload_plugin](https://github.com/wiiu-env/wiiload_plugin/releases) (or use the copy bundled in `internal/ftpworker/assets/wiiload.wps`).
3. Insert your Wii U SD card into your computer and copy the files to these exact paths:
   ```text
   SD:/
   └── wiiu/
       ├── apps/
       │   └── WiiUAutoInstaller.wuhb
       └── environments/
           └── aroma/
               └── plugins/
                   └── wiiload.wps
   ```
4. Reinsert the SD card into your Wii U, boot into Aroma, and verify the status pills in **Settings**.

---

### How Auto-Install Works Safely

| Safeguard | Behavior |
|---|---|
| **USB-Only Target** | Hardcoded to `MCP_INSTALL_TARGET_USB`. Internal NAND (`mlc`) is never targeted. |
| **Gameplay Protection** | Before sending a `wiiload` launch over port `4299`, the worker checks Aroma's active-menu indicator. If someone is playing a game, staged titles wait quietly in `Waiting for Wii U Menu` until the console returns home. |
| **SD Backpressure Guard** | Pauses new FTP uploads if **3 titles / 12 GiB** are already staged on SD awaiting installation, or if reported SD free space drops below **10 GiB**, preventing your SD card from filling up overnight. |
| **Clean Return to Menu** | After finishing all queued installs and sending a fresh storage report, `WiiUAutoInstaller` deletes the staged SD folder (when enabled) and exits straight back to the Wii U Menu. |
| **Stalled Launch Recovery** | If a `wiiload` launch stalls (for example, while sitting at the Mii picker), the worker automatically resets and retries once the Wii U Menu is ready. |

### Recommended Wii U Quality-of-Life Tweaks

- **Keep-Awake Sync Mode with Direct HTTP Pull (Bypasses FTPiiU & Keeps Auto Power-Down Intact!)**: Need to leave a large multi-game overnight queue transferring without turning off Auto Power-Down in Wii U System Settings — and without risking Aroma `ftpiiu_plugin` multi-hour hangs? Open **`Wii U Auto-Installer`** from your Wii U Home Menu:
  - Pauses Auto Power-Down (`IMDisableAPD`) while open and restores your System Settings automatically on exit.
  - **Direct HTTP Pull:** Pulls queued WUP packages directly from `wiiu-web` over plain LAN HTTP (64 KB buffered writes, byte-exact `Range:` resume, 15s Wi-Fi glitch recovery) while `wiiu-ftp-worker` stands down completely — bypassing `ftpiiu_plugin` altogether!
  - Installs each title straight to USB as soon as it finishes pulling, cleans SD staging, and loops to the next game (even waiting patiently while your server finishes downloading active NUS titles).
  - Press **`[Y]`** to put the GamePad display into standby (any button wakes it), **`[X]`** to toggle auto-return to the Wii U Menu once all downloads & queued installs finish + 5 quiet minutes (so Nintendo's normal Auto Power-Down shuts off the console afterward), or **`[B]` / `[HOME]`** to pause & exit immediately.
- **Autoboot into Aroma**: Run **PayloadLoader Installer** on your Wii U and set **Aroma** as the default autoboot environment so you don't have to pick an environment on every boot.
- **Mii Auto Sign-In**: In Wii U **User Settings**, enable automatic sign-in for your primary Mii so the console lands directly on the Home Menu (allowing hands-free installs without touching the GamePad).
- **Wired Ethernet Adapter**: If you want faster, more reliable FTP transfers than Wii U Wi-Fi, use a USB 2.0 adapter with the original **ASIX AX88772 / AX88772A** chipset (such as the official Nintendo `RVL-015` / `WUP-010`). Newer `AX88772C` and Realtek USB adapters are not natively supported by Wii U OS.

---

## Mobile PWA & iOS Web Push Notifications

1. Open the app over **HTTPS** on your phone (for example via [Tailscale Serve](https://tailscale.com/kb/1312/serve), Caddy, or Nginx Proxy Manager). iOS Safari requires HTTPS + Home Screen installation for Web Push.
2. Set `PUBLIC_HTTPS_URL` and `VAPID_SUBJECT` (a `mailto:you@example.com` or `https://` URL required by Apple APNs) in `.env`.
3. On iOS Safari, tap **Share → Add to Home Screen**, then launch **Wii U Downloader** from your Home Screen.
4. Open **Settings → Push Notifications & iOS PWA** and tap **Enable Push Notifications**.

---

## Security & Network Exposure

> **Warning — No Built-In Authentication:** Wii U Downloader Web is intentionally designed for **trusted private networks** (your home LAN or a private VPN such as Tailscale or WireGuard). It includes **no login screen or user accounts**.
>
> **Do not expose port `8840` directly to the public internet.** If you want remote access without a VPN, place it behind an authenticating reverse proxy (such as Authelia, Authentik, Caddy + forward auth, or Cloudflare Access).

---

## Environment Variables (`.env`)

| Variable | Default | Description |
|---|---|---|
| `PORT` | `8840` | Host port mapped to the web UI (`wiiu-web`). |
| `TZ` | `UTC` | Container timezone (e.g. `America/Chicago`). |
| `PUID` / `PGID` | `1000` / `1000` | File ownership UID/GID for mounted `/data` and `/downloads` volumes. |
| `HOST_DATA_DIR` | `./data` | Host directory for SQLite database (`wiiu-downloader.db`), VAPID keys, and cache. |
| `HOST_DOWNLOADS_DIR` | `./downloads` | Host directory for downloaded WUP packages (`wup/`), decrypted titles (`decrypted/`), and extracted files (`files/`). |
| `SERVER_NAME` | `Server` | Display label shown in the UI, notifications, and Wii U Auto-Installer screen (e.g. `Homelab`, `NAS`). |
| `DOWNLOADS_DISPLAY_PATH` | `/downloads/wup` | Friendly archive path shown in the Library header. |
| `CALLBACK_URL` | *(auto-guessed)* | LAN HTTP URL the Wii U uses to report live install progress and storage scans back to `wiiu-web` (e.g. `http://192.168.1.50:8840`). Must be plain HTTP on your LAN (Wii U cannot trust self-signed/modern TLS easily). |
| `PUBLIC_HTTPS_URL` | *(empty)* | Optional HTTPS origin shown as a one-tap link when opening on iOS over HTTP so users can jump to HTTPS to enable Web Push. |
| `VAPID_SUBJECT` | `https://github.com/tylermiranda/wiiu-downloader-web` | Contact URI for Web Push VAPID JWTs (`mailto:you@example.com` or `https://...`). Required by Apple APNs for iOS push delivery. |
| `IMAGE_TAG` | `latest` | GHCR container image tag (`latest`, `v1.0.0`, etc.). |

---

## Building From Source

### Run Locally or Build Docker Images

```bash
git clone https://github.com/tylermiranda/wiiu-downloader-web.git
cd wiiu-downloader-web

# Run unit & race tests
go vet ./...
go test -race ./...

# Build & run locally with Docker Compose
docker compose -f compose.yaml -f compose.build.yaml up -d --build
```

### Rebuilding `WiiUAutoInstaller.wuhb`

The Wii U companion homebrew lives in [`wiiu-homebrew/`](wiiu-homebrew/) and builds reproducibly via [`wiiu-homebrew/Dockerfile.wiiu`](wiiu-homebrew/Dockerfile.wiiu) (`devkitpro/devkitppc` + `ghcr.io/wiiu-env/libmocha`):

```bash
docker build --platform linux/amd64 -f wiiu-homebrew/Dockerfile.wiiu -t wiiu-autoinstaller-builder wiiu-homebrew
docker run --rm --platform linux/amd64 --entrypoint cat wiiu-autoinstaller-builder /project/WiiUAutoInstaller.wuhb \
  > internal/ftpworker/assets/wiiu-autoinstaller.wuhb
```

### Refreshing Game Metadata (`metadata.json`)

Catalog metadata (release dates, player counts, synopses, genres, ratings) is bundled in `internal/catalog/metadata.json`. You can refresh it from GameTDB using [`scripts/build_metadata.py`](scripts/build_metadata.py).

---

## License, Acknowledgments & Legal Notice

This project is licensed under the **GNU General Public License v3.0** — see [LICENSE](LICENSE) and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for full upstream attributions.

- Built on the title catalog & NUS library from [Xpl0itU/WiiUDownloader](https://github.com/Xpl0itU/WiiUDownloader) (GPL-3.0).
- Bundles [wiiu-env/wiiload_plugin](https://github.com/wiiu-env/wiiload_plugin) (`wiiload.wps`, GPL-3.0) and links against [wiiu-env/libmocha](https://github.com/wiiu-env/libmocha) and [devkitPro/wut](https://github.com/devkitPro/wut).
- Cover art and game metadata sourced from [GameTDB](https://www.gametdb.com/).

**Legal Notice:** This software is an independent, non-commercial archival and console management tool for Wii U owners. It does **not** distribute copyrighted game files, ROMs, or cryptographic title keys. Wii U is a trademark of Nintendo Co., Ltd.
