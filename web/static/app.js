// Lock mobile PWA viewport scale (prevents iOS Safari pinch-zoom from breaking input layouts).
["gesturestart", "gesturechange", "gestureend"].forEach((ev) => {
  document.addEventListener(ev, (e) => e.preventDefault(), { passive: false });
});

const state = {
  runtimeConfig: {
    server_name: "Server",
    public_https_url: "",
    downloads_display_path: "/downloads/wup",
    default_callback_url: "",
    version: "1.0.0",
  },
  tab: "catalog",
  query: "",
  region: "usa",
  category: "game",
  vc: "",
  multiplayer: "",
  sort: "name",
  dir: "asc",
  hideOwned: false,
  page: 1,
  limit: 60,
  catalog: { items: [], total: 0, page: 1, total_pages: 1, category_counts: {}, vc_platforms: [] },
  selected: new Map(), // title_id -> dto
  sizes: new Map(),    // title_id -> bytes | "loading" | "err"
  settings: null,
  live: { queue: [], library: [], ftp_jobs: [], worker: {}, installed_title_ids: [], paused: false, catalog_count: 0, push_subscriptions: 0 },
  storage: null,
  storageDays: 30,
  usbSearch: "",
  usbCat: "all",
  usbSort: "size:desc",
  usbSelected: new Map(), // title_id -> installedTitle
  confirmSdDeleteFolder: null,
  confirmServerPruneId: null,
  uninstallModal: { primary: [], related: [] },
  filesModal: { title: null, files: [], selected: new Set() },
  relatedModal: { base: null, related: [] },
  detailTitle: null,
  confirmDeleteId: null,
  swReg: null,
  pushSubscribed: false,
};

const $ = (id) => document.getElementById(id);

function serverLabel() {
  return state.runtimeConfig?.server_name || "Server";
}

function applyRuntimeConfig() {
  const name = serverLabel();
  const displayPath = state.runtimeConfig?.downloads_display_path || "/downloads/wup";
  document.title = name && name !== "Server" ? `Wii U Downloader — ${name}` : "Wii U Downloader";
  const dlPathEl = $("downloadsDisplayPath");
  if (dlPathEl) dlPathEl.textContent = displayPath;
  const libH = $("libraryHeading");
  if (libH) libH.textContent = name && name !== "Server" ? `${name} Library & Wii U Sync` : "Library & Wii U Sync";
  const storH = $("storageHeading");
  if (storH) storH.textContent = name && name !== "Server" ? `Wii U & ${name} Storage` : "Wii U & Server Storage";
  const archH = $("serverArchiveHeading");
  if (archH) archH.innerHTML = `${escapeHtml(name)} Archive (<code>/downloads</code>)`;
}

async function loadRuntimeConfig() {
  try {
    const cfg = await api("/api/config");
    state.runtimeConfig = { ...state.runtimeConfig, ...cfg };
  } catch {
    // Keep portable defaults
  }
  applyRuntimeConfig();
}

function escapeHtml(s) {
  return String(s ?? "")
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

function formatBytes(n) {
  if (!n || n <= 0) return "—";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let idx = 0;
  let v = Number(n);
  while (v >= 1024 && idx < units.length - 1) {
    v /= 1024;
    idx++;
  }
  return `${v >= 100 || idx === 0 ? v.toFixed(0) : v.toFixed(1)} ${units[idx]}`;
}

function formatSpeed(bps) {
  if (!bps || bps <= 0) return "";
  return `${formatBytes(bps)}/s`;
}

function formatETA(done, total, bps) {
  if (!bps || bps <= 0 || !total || done >= total) return "";
  const secs = Math.round((total - done) / bps);
  if (secs < 60) return `${secs}s left`;
  const m = Math.floor(secs / 60);
  const s = secs % 60;
  if (m < 60) return `${m}m ${s}s left`;
  return `${Math.floor(m / 60)}h ${m % 60}m left`;
}

function formatRelTime(iso) {
  if (!iso) return "never";
  const diff = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
  if (diff < 10) return "just now";
  if (diff < 60) return `${diff}s ago`;
  if (diff < 3600) return `${Math.floor(diff / 60)}m ago`;
  if (diff < 86400) return `${Math.floor(diff / 3600)}h ago`;
  return `${Math.floor(diff / 86400)}d ago`;
}

function formatTitleID(hex) {
  if (!hex || hex.length !== 16) return hex || "";
  return `${hex.slice(0, 8)}-${hex.slice(8)}`;
}

function renderScorePill(rating, source) {
  if (!rating || rating <= 0) {
    return `<span class="score-none">—</span>`;
  }
  const cls = rating >= 75 ? "score-high" : rating >= 50 ? "score-mid" : "score-low";
  const tip = source ? `Metacritic (${source}): ${rating}/100` : `Metacritic: ${rating}/100`;
  return `<span class="score-pill ${cls}" title="${escapeHtml(tip)}">${rating}</span>`;
}

function renderPlayersPill(t) {
  const local = t.local_players || 0;
  const online = t.online_players || 0;
  if (local >= 2 && online >= 2) {
    return `<span class="badge badge-game" title="${local} Local / ${online} Online">${local}P · Online</span>`;
  }
  if (local >= 2) {
    return `<span class="badge badge-game" title="Up to ${local} local players">${local}P Local</span>`;
  }
  if (online >= 2) {
    return `<span class="badge badge-vc" title="Up to ${online} online players">Online ${online}P</span>`;
  }
  if (local === 1) {
    return `<span class="badge badge-muted">1P</span>`;
  }
  return `<span class="score-none">—</span>`;
}

function toast(msg, kind = "info") {
  const stack = $("toastStack");
  const el = document.createElement("div");
  el.className = `toast is-${kind}`;
  el.textContent = msg;
  stack.appendChild(el);
  setTimeout(() => el.remove(), 4200);
}

async function api(url, opts = {}) {
  const res = await fetch(url, {
    headers: { "Content-Type": "application/json", ...(opts.headers || {}) },
    ...opts,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    throw new Error(data.error || `Request failed (${res.status})`);
  }
  return data;
}

// --- Catalog ---

let searchDebounce = null;

async function loadCatalog() {
  const params = new URLSearchParams({
    q: state.query,
    region: state.region,
    category: state.category,
    vc: state.vc,
    multiplayer: state.multiplayer,
    sort: state.sort,
    dir: state.dir,
    page: String(state.page),
    limit: String(state.limit),
  });
  if (state.hideOwned) {
    params.set("hide_owned", "1");
  }
  try {
    const data = await api(`/api/titles?${params.toString()}`);
    state.catalog = data;
    state.page = data.page || 1;
    renderCatalog();
  } catch (err) {
    toast(err.message, "err");
  }
}

function updateSortIndicators() {
  document.querySelectorAll(".sort-btn").forEach((btn) => {
    const active = btn.dataset.sort === state.sort;
    btn.classList.toggle("is-active", active);
    const arrow = btn.querySelector(".sort-arrow");
    if (arrow) {
      arrow.textContent = active ? (state.dir === "asc" ? "▲" : "▼") : "";
    }
  });
  const mob = $("mobileSortSelect");
  if (mob) {
    mob.value = `${state.sort}:${state.dir}`;
  }
}

function buildPageList(current, total) {
  if (total <= 7) {
    return Array.from({ length: total }, (_, i) => i + 1);
  }
  const pages = new Set([1, total, current - 1, current, current + 1]);
  if (current <= 3) {
    pages.add(2);
    pages.add(3);
    pages.add(4);
  }
  if (current >= total - 2) {
    pages.add(total - 1);
    pages.add(total - 2);
    pages.add(total - 3);
  }
  const sorted = Array.from(pages).filter((p) => p >= 1 && p <= total).sort((a, b) => a - b);
  const out = [];
  for (let i = 0; i < sorted.length; i++) {
    if (i > 0 && sorted[i] - sorted[i - 1] > 1) {
      out.push("...");
    }
    out.push(sorted[i]);
  }
  return out;
}

function renderPagination(page, totalPages) {
  $("pageInfo").textContent = `Page ${page} of ${totalPages}`;
  $("prevPageBtn").disabled = page <= 1;
  $("nextPageBtn").disabled = page >= totalPages;

  const jumpInput = $("pageJumpInput");
  jumpInput.max = String(totalPages);
  jumpInput.placeholder = `1–${totalPages}`;

  const nums = buildPageList(page, totalPages);
  $("pageNumbers").innerHTML = nums.map((n) => {
    if (n === "...") {
      return `<span class="page-ellipsis">…</span>`;
    }
    return `<button type="button" class="page-num-btn ${n === page ? "is-active" : ""}" data-goto-page="${n}">${n}</button>`;
  }).join("");
}

function renderCatalog() {
  const { items, total, page, total_pages, category_counts, vc_platforms } = state.catalog;
  updateSortIndicators();

  const vcSel = $("vcFilter");
  if (vcSel.dataset.populated !== "1" && Array.isArray(vc_platforms) && vc_platforms.length > 0) {
    vcSel.dataset.populated = "1";
    for (const p of vc_platforms) {
      const opt = document.createElement("option");
      opt.value = p;
      opt.textContent = `VC · ${p}`;
      vcSel.appendChild(opt);
    }
  }

  for (const [k, v] of Object.entries(category_counts || {})) {
    const el = document.querySelector(`.cat-count[data-count="${k}"]`);
    if (el) el.textContent = v.toLocaleString();
  }

  $("resultSummary").textContent = `${total.toLocaleString()} title${total === 1 ? "" : "s"}`;
  renderPagination(page, total_pages);

  const tbody = $("catalogBody");
  if (!items || items.length === 0) {
    tbody.innerHTML = `<tr><td colspan="8" class="empty-row">No matching Wii U titles found. Try clearing filters or switching region.</td></tr>`;
    $("selectPageCheckbox").checked = false;
    return;
  }

  const queuedSet = new Set(state.live.queue.map((j) => j.title_id));
  const libSet = new Set(state.live.library.map((j) => j.title_id));
  const installedSet = new Set((state.live.installed_title_ids || []).map((id) => id.toUpperCase()));

  tbody.innerHTML = items.map((t) => {
    const checked = state.selected.has(t.title_id);
    const sz = state.sizes.get(t.title_id);
    let sizeHtml = `<button class="btn-link" data-action="size" data-tid="${t.title_id}">Check</button>`;
    if (sz === "loading") sizeHtml = `<span class="mono">...</span>`;
    else if (sz === "err") sizeHtml = `<span class="mono" title="Size lookup unavailable">n/a</span>`;
    else if (typeof sz === "number") sizeHtml = `<span class="mono">${formatBytes(sz)}</span>`;

    let statusPill = "";
    if (installedSet.has(t.title_id.toUpperCase())) statusPill = `<span class="badge badge-ok">On Wii U</span>`;
    else if (libSet.has(t.title_id)) statusPill = `<span class="badge badge-game">On ${escapeHtml(serverLabel())}</span>`;
    else if (queuedSet.has(t.title_id)) statusPill = `<span class="badge badge-warn">In Queue</span>`;

    const catClass = t.category === "game" ? "badge-game" : t.category === "update" ? "badge-update" : t.category === "dlc" ? "badge-dlc" : "";
    const vcBadge = t.vc_platform ? `<span class="badge badge-vc">${escapeHtml(t.vc_platform)}</span>` : "";
    const releaseText = t.release_date ? `<span class="mono">${escapeHtml(t.release_date)}</span>` : `<span class="score-none">—</span>`;
    const playersHtml = renderPlayersPill(t);
    const ratingHtml = renderScorePill(t.rating, t.rating_source);
    const readLabel = t.gametdb_id ? "Read on GameTDB" : "Read info";

    return `
      <tr class="${checked ? "is-selected" : ""}" data-tid="${t.title_id}">
        <td class="col-check">
          <input type="checkbox" data-action="select" data-tid="${t.title_id}" ${checked ? "checked" : ""}>
        </td>
        <td class="col-title">
          <div class="title-cell">
            <div class="title-row-top">
              <button type="button" class="title-link" data-action="detail" data-tid="${t.title_id}">${escapeHtml(t.name)}</button>
              ${statusPill}
            </div>
            <div class="title-subline">
              <span class="mono">${formatTitleID(t.title_id)}</span>
              <span>${escapeHtml(t.region)}</span>
              ${t.genre ? `<span>${escapeHtml(t.genre.split(",")[0].trim())}</span>` : ""}
            </div>
          </div>
        </td>
        <td class="col-rating">${ratingHtml}</td>
        <td class="col-release">${releaseText}</td>
        <td class="col-players">${playersHtml}</td>
        <td class="col-kind"><span class="badge ${catClass}">${escapeHtml(t.kind)}</span>${vcBadge}</td>
        <td class="col-size">${sizeHtml}</td>
        <td class="col-mobile-meta">
          <span class="badge ${catClass}">${escapeHtml(t.kind)}</span>
          ${vcBadge}
          ${t.release_date ? `<span class="badge badge-muted">${escapeHtml(t.release_date.slice(0, 4))}</span>` : ""}
          ${t.multiplayer ? playersHtml : ""}
        </td>
        <td class="col-actions">
          <div class="row-actions">
            <a class="ext-icon-btn" href="${escapeHtml(t.read_url)}" target="_blank" rel="noopener noreferrer" title="${escapeHtml(readLabel)}">Read</a>
            <a class="ext-icon-btn is-video" href="${escapeHtml(t.video_url)}" target="_blank" rel="noopener noreferrer" title="Watch Wii U gameplay on YouTube">▶ Video</a>
            <button class="btn btn-ghost btn-xs" data-action="files" data-tid="${t.title_id}" title="Extract specific files">Files</button>
            <button class="btn btn-primary btn-xs" data-action="queue-one" data-tid="${t.title_id}">Queue</button>
          </div>
        </td>
      </tr>
    `;
  }).join("");

  const allChecked = items.length > 0 && items.every((t) => state.selected.has(t.title_id));
  $("selectPageCheckbox").checked = allChecked;
  renderSelectionDock();
}

function renderSelectionDock() {
  const count = state.selected.size;
  const dock = $("selectionDock");
  if (count === 0) {
    dock.classList.add("is-hidden");
    return;
  }
  dock.classList.remove("is-hidden");
  $("dockCount").textContent = `${count} title${count === 1 ? "" : "s"} selected`;
}

function goToPage(p) {
  const total = state.catalog.total_pages || 1;
  const clamped = Math.max(1, Math.min(total, p));
  if (clamped === state.page) return;
  state.page = clamped;
  loadCatalog();
  window.scrollTo({ top: 0, behavior: "smooth" });
}

async function lookupSize(tid) {
  if (state.sizes.get(tid) === "loading") return;
  state.sizes.set(tid, "loading");
  renderCatalog();
  try {
    const res = await api(`/api/titles/${tid}/size`);
    state.sizes.set(tid, res.size_bytes);
  } catch {
    state.sizes.set(tid, "err");
  }
  renderCatalog();
}

async function handleQueueSingle(tid) {
  const dto = state.catalog.items.find((x) => x.title_id === tid) || (state.detailTitle && state.detailTitle.title_id === tid ? state.detailTitle : null);
  if (!dto) return;

  const shouldSuggest = state.settings ? state.settings.suggest_related : true;
  if (shouldSuggest && dto.category === "game") {
    try {
      const res = await api(`/api/titles/${tid}/related`);
      if (res.items && res.items.length > 0) {
        openRelatedModal(dto, res.items);
        return;
      }
    } catch {
      // Fall back to direct enqueue
    }
  }
  await enqueueTitleIDs([tid], state.settings?.decrypt_also ?? false);
}

async function enqueueTitleIDs(tids, decryptAlso) {
  try {
    await api("/api/queue", {
      method: "POST",
      body: JSON.stringify({
        items: tids.map((tid) => ({ title_id: tid, decrypt_also: decryptAlso })),
      }),
    });
    toast(`Queued ${tids.length} title${tids.length === 1 ? "" : "s"} for download`, "ok");
  } catch (err) {
    toast(err.message, "err");
  }
}

// --- Game Detail Quick-View Drawer ---

async function openDetailDrawer(tid) {
  const t = state.catalog.items.find((x) => x.title_id === tid);
  if (!t) return;
  state.detailTitle = t;
  $("detailTitle").textContent = t.name;
  $("detailSubtitle").textContent = `${formatTitleID(t.title_id)} · ${t.region} · ${t.kind}${t.vc_platform ? " (" + t.vc_platform + ")" : ""}`;

  const coverHtml = t.gametdb_id
    ? `<img class="detail-cover" src="/api/covers/${encodeURIComponent(t.gametdb_id)}" alt="${escapeHtml(t.name)} cover" onerror="this.style.display='none'">`
    : "";

  const scoreCards = [];
  if (t.rating > 0) {
    scoreCards.push(`
      <div class="detail-score-card">
        ${renderScorePill(t.rating, t.rating_source)}
        <div>
          <div class="detail-score-label">Critic Score</div>
          <div class="mono" style="font-size:11.5px;">${escapeHtml(t.rating_source || "Metacritic")}</div>
        </div>
      </div>
    `);
  }
  if (t.user_score > 0) {
    scoreCards.push(`
      <div class="detail-score-card">
        <span class="score-pill ${t.user_score >= 7.5 ? "score-high" : t.user_score >= 5 ? "score-mid" : "score-low"}">${t.user_score.toFixed(1)}</span>
        <div>
          <div class="detail-score-label">User Score</div>
          <div class="mono" style="font-size:11.5px;">out of 10</div>
        </div>
      </div>
    `);
  }

  const playersSummary = t.local_players || t.online_players
    ? `${t.local_players || 1} Local${t.online_players >= 2 ? ` · ${t.online_players} Online` : ""}`
    : "Unknown";

  const controllersHtml = Array.isArray(t.controllers) && t.controllers.length > 0
    ? t.controllers.map((c) => `<span class="badge">${escapeHtml(c)}</span>`).join(" ")
    : `<span class="form-hint">Not listed</span>`;

  const isInstalledOnWiiU = (state.live.installed_title_ids || []).includes(t.title_id.toUpperCase());

  $("detailBody").innerHTML = `
    <div class="detail-hero">
      ${coverHtml}
      <div class="detail-meta-col">
        <div class="detail-badges">
          <span class="badge badge-game">${escapeHtml(t.kind)}</span>
          ${isInstalledOnWiiU ? `<span class="badge badge-ok">Installed on Wii U USB</span>` : ""}
          ${t.vc_platform ? `<span class="badge badge-vc">${escapeHtml(t.vc_platform)}</span>` : ""}
          ${t.esrb ? `<span class="badge">Rated ${escapeHtml(t.esrb)}</span>` : ""}
          ${t.release_date ? `<span class="badge badge-muted">Released ${escapeHtml(t.release_date)}</span>` : ""}
        </div>
        ${scoreCards.length > 0 ? `<div class="detail-scores">${scoreCards.join("")}</div>` : ""}
        <div class="detail-ext-row">
          <a class="btn btn-secondary btn-xs" href="${escapeHtml(t.read_url)}" target="_blank" rel="noopener noreferrer">
            ${t.gametdb_id ? "Read on GameTDB ↗" : "Read Info ↗"}
          </a>
          <a class="btn btn-secondary btn-xs" href="${escapeHtml(t.video_url)}" target="_blank" rel="noopener noreferrer">
            ▶ Watch Gameplay on YouTube ↗
          </a>
        </div>
      </div>
    </div>

    <div class="detail-grid">
      <div><div class="detail-kv-label">Players</div><div class="detail-kv-val">${escapeHtml(playersSummary)}</div></div>
      <div><div class="detail-kv-label">Genre</div><div class="detail-kv-val">${escapeHtml(t.genre || "—")}</div></div>
      <div><div class="detail-kv-label">Developer</div><div class="detail-kv-val">${escapeHtml(t.developer || "—")}</div></div>
      <div><div class="detail-kv-label">Publisher</div><div class="detail-kv-val">${escapeHtml(t.publisher || "—")}</div></div>
      <div style="grid-column:1/-1;"><div class="detail-kv-label">Controllers</div><div class="detail-badges" style="margin-top:4px;">${controllersHtml}</div></div>
    </div>

    ${t.synopsis ? `<div><div class="detail-kv-label" style="margin-bottom:6px;">Overview</div><p class="detail-synopsis">${escapeHtml(t.synopsis)}</p></div>` : ""}

    <div id="detailRelatedZone"></div>
  `;

  $("detailBackdrop").classList.remove("is-hidden");

  if (t.category === "game") {
    try {
      const res = await api(`/api/titles/${t.title_id}/related`);
      if (state.detailTitle?.title_id === t.title_id && res.items && res.items.length > 0) {
        $("detailRelatedZone").innerHTML = `
          <div class="detail-kv-label" style="margin-bottom:6px;">Matching Updates &amp; DLC</div>
          <div class="related-list" style="padding:0;">
            ${res.items.map((r) => `
              <div class="related-item" style="justify-content:space-between;cursor:default;">
                <div>
                  <div class="title-name">${escapeHtml(r.name)}</div>
                  <div class="mono">${escapeHtml(r.kind)} · ${formatTitleID(r.title_id)}</div>
                </div>
                <button type="button" class="btn btn-secondary btn-xs" data-detail-queue-rel="${r.title_id}">Queue</button>
              </div>
            `).join("")}
          </div>
        `;
      }
    } catch {
      // Optional
    }
  }
}

function closeDetailDrawer() {
  $("detailBackdrop").classList.add("is-hidden");
  state.detailTitle = null;
}

// --- Related Modal ---

function openRelatedModal(base, related) {
  state.relatedModal = { base, related };
  $("relatedSub").textContent = `Found matching content for ${base.name}. Select any extras to download alongside the base game:`;
  $("relatedDecryptToggle").checked = Boolean(state.settings?.decrypt_also);
  $("relatedList").innerHTML = related.map((r) => `
    <label class="related-item">
      <input type="checkbox" class="related-check" value="${r.title_id}" checked>
      <div>
        <div class="title-name">${escapeHtml(r.name)}</div>
        <div class="mono">${escapeHtml(r.kind)} · ${formatTitleID(r.title_id)}</div>
      </div>
    </label>
  `).join("");
  $("relatedBackdrop").classList.remove("is-hidden");
}

function closeRelatedModal() {
  $("relatedBackdrop").classList.add("is-hidden");
}

// --- Specific Files Drawer ---

async function openFilesDrawer(tid) {
  const dto = state.catalog.items.find((x) => x.title_id === tid) || (state.detailTitle && state.detailTitle.title_id === tid ? state.detailTitle : null);
  state.filesModal = { title: dto || { title_id: tid, name: tid }, files: [], selected: new Set() };
  $("filesTitle").textContent = dto ? dto.name : tid;
  $("filesSubtitle").textContent = `${formatTitleID(tid)} · Fetching file tree from NUS...`;
  $("filesSearchInput").value = "";
  $("filesList").innerHTML = `<div class="empty-state">Loading encrypted FST metadata from Nintendo NUS...</div>`;
  $("downloadFilesBtn").disabled = true;
  $("filesSummary").textContent = "0 files selected";
  $("filesBackdrop").classList.remove("is-hidden");

  try {
    const res = await api(`/api/titles/${tid}/files`);
    state.filesModal.files = res.files || [];
    $("filesSubtitle").textContent = `${formatTitleID(tid)} · ${state.filesModal.files.length} files (${formatBytes(res.total_size)})`;
    renderFilesList();
  } catch (err) {
    $("filesList").innerHTML = `<div class="empty-state"><strong>Could not load file tree</strong>${escapeHtml(err.message)}</div>`;
  }
}

function renderFilesList() {
  const q = $("filesSearchInput").value.trim().toLowerCase();
  const visible = state.filesModal.files.filter((f) => !q || f.path.toLowerCase().includes(q));
  const list = $("filesList");
  if (visible.length === 0) {
    list.innerHTML = `<div class="empty-state">No matching files.</div>`;
  } else {
    list.innerHTML = visible.slice(0, 500).map((f) => {
      const checked = state.filesModal.selected.has(f.path);
      return `
        <label class="file-row">
          <div class="file-row-left">
            <input type="checkbox" class="file-check" value="${escapeHtml(f.path)}" ${checked ? "checked" : ""}>
            <span class="file-path">${escapeHtml(f.path)}</span>
          </div>
          <span class="mono">${formatBytes(f.size)}</span>
        </label>
      `;
    }).join("") + (visible.length > 500 ? `<div class="empty-state">Showing first 500 of ${visible.length} matches — narrow your filter to view more.</div>` : "");
  }
  const n = state.filesModal.selected.size;
  $("filesSummary").textContent = `${n} file${n === 1 ? "" : "s"} selected`;
  $("downloadFilesBtn").disabled = n === 0;
}

// --- Live State Rendering (Queue, Library, SD Staged Panel, Worker Pill, Live Strip) ---

function renderLiveState() {
  const { queue, library, worker, paused, catalog_count } = state.live;

  if (catalog_count > 0) {
    $("catalogMeta").textContent = `${serverLabel()} · ${catalog_count.toLocaleString()} titles`;
  }

  const activeCount = queue.filter((j) => ["downloading", "decrypting", "paused", "queued"].includes(j.status)).length;
  const qBadge = $("queueBadge");
  qBadge.textContent = String(activeCount);
  qBadge.classList.toggle("is-hidden", activeCount === 0);
  $("libraryBadge").textContent = String(library.length);

  // Wii U Worker Pill in Header
  const led = $("wiiuLed");
  const txt = $("wiiuStatusText");
  const activeFTP = library.find((item) => item.ftp_status === "transferring");
  const activeInstall = library.find((item) => item.install_status === "installing");
  const isHTTP = Boolean(worker.sync_pull_active);
  const syncProto = isHTTP ? "HTTP" : "FTP";

  led.className = "led";
  if (!worker.worker_alive && !isHTTP) {
    led.classList.add("led-warn");
    txt.textContent = "Worker offline";
  } else if (activeInstall) {
    const pct = activeInstall.install_bytes_total > 0 ? Math.round((activeInstall.install_bytes_done / activeInstall.install_bytes_total) * 100) : 0;
    led.classList.add("led-active");
    txt.textContent = `USB Install ${pct}%`;
  } else if (activeFTP) {
    const pct = activeFTP.ftp_bytes_total > 0 ? Math.round((activeFTP.ftp_bytes_done / activeFTP.ftp_bytes_total) * 100) : 0;
    const spd = formatSpeed(activeFTP.ftp_speed_bps);
    led.classList.add("led-active");
    txt.textContent = `${syncProto} ${pct}%${spd ? " · " + spd : ""}`;
  } else if (isHTTP) {
    led.classList.add("led-online");
    txt.textContent = "Wii U HTTP Sync";
  } else if (worker.wiiu_online) {
    led.classList.add("led-online");
    txt.textContent = "Wii U Online";
  } else if (state.settings && !state.settings.ftp_host) {
    led.classList.add("led-offline");
    txt.textContent = "Set Wii U IP";
  } else {
    led.classList.add("led-offline");
    txt.textContent = worker.last_seen_at ? `Offline · ${formatRelTime(worker.last_seen_at)}` : "Wii U Offline";
  }

  // Live Strip
  const activeDL = queue.find((j) => ["downloading", "decrypting", "paused"].includes(j.status));
  const strip = $("liveStrip");
  const stripItems = [];
  if (activeDL) {
    const pct = activeDL.status === "decrypting"
      ? Math.round(activeDL.decrypt_pct || 0)
      : (activeDL.bytes_total > 0 ? Math.round((activeDL.bytes_done / activeDL.bytes_total) * 100) : 0);
    const meta = activeDL.status === "decrypting"
      ? `Decrypting ${pct}%`
      : activeDL.status === "paused"
      ? `Paused · ${pct}%`
      : `${pct}% · ${formatSpeed(activeDL.speed_bps)} ${formatETA(activeDL.bytes_done, activeDL.bytes_total, activeDL.speed_bps)}`;
    stripItems.push(`
      <div class="live-item">
        <span class="live-tag live-tag-dl">NUS</span>
        <span class="live-title">${escapeHtml(activeDL.name)}</span>
        <div class="live-bar"><div class="live-bar-fill" style="width:${pct}%"></div></div>
        <span class="live-stats">${escapeHtml(meta)}</span>
      </div>
    `);
  }
  if (activeFTP) {
    const pct = activeFTP.ftp_bytes_total > 0 ? Math.round((activeFTP.ftp_bytes_done / activeFTP.ftp_bytes_total) * 100) : 0;
    stripItems.push(`
      <div class="live-item">
        <span class="live-tag live-tag-ftp">Wii U ${syncProto}</span>
        <span class="live-title">${escapeHtml(activeFTP.name)}</span>
        <div class="live-bar"><div class="live-bar-fill is-ftp" style="width:${pct}%"></div></div>
        <span class="live-stats">${pct}% · ${activeFTP.ftp_files_done}/${activeFTP.ftp_files_total} files ${formatSpeed(activeFTP.ftp_speed_bps)}</span>
      </div>
    `);
  }
  if (activeInstall) {
    const pct = activeInstall.install_bytes_total > 0 ? Math.round((activeInstall.install_bytes_done / activeInstall.install_bytes_total) * 100) : 0;
    stripItems.push(`
      <div class="live-item">
        <span class="live-tag live-tag-ftp">USB Install</span>
        <span class="live-title">${escapeHtml(activeInstall.name)}</span>
        <div class="live-bar"><div class="live-bar-fill is-ftp" style="width:${pct}%"></div></div>
        <span class="live-stats">${pct}% (${formatBytes(activeInstall.install_bytes_done)} / ${formatBytes(activeInstall.install_bytes_total)})</span>
      </div>
    `);
  }
  if (stripItems.length > 0) {
    strip.innerHTML = stripItems.join("");
    strip.classList.remove("is-hidden");
  } else {
    strip.classList.add("is-hidden");
  }

  renderQueueView(queue, paused);
  renderLibraryView(library, worker);
  if (state.tab === "catalog" && state.catalog.items.length > 0) {
    renderCatalog();
  }
  if (state.tab === "storage") {
    maybeRefreshStorageOnStateChange(worker);
  }
}

function renderQueueView(queue, paused) {
  const pauseBtn = $("pauseResumeBtn");
  pauseBtn.textContent = paused ? "Resume Queue" : "Pause Queue";

  const active = queue.find((j) => ["downloading", "decrypting", "paused"].includes(j.status));
  const zone = $("activeDownloadZone");

  if (active) {
    const isDec = active.status === "decrypting";
    const pct = isDec
      ? Math.round(active.decrypt_pct || 0)
      : (active.bytes_total > 0 ? Math.min(100, Math.round((active.bytes_done / active.bytes_total) * 100)) : 0);
    const eta = !isDec && active.status === "downloading" ? formatETA(active.bytes_done, active.bytes_total, active.speed_bps) : "";
    const spd = !isDec && active.status === "downloading" ? formatSpeed(active.speed_bps) : "";

    zone.innerHTML = `
      <div class="active-panel">
        <div class="active-top">
          <div>
            <div class="active-title">${escapeHtml(active.name)}</div>
            <div class="mono">${formatTitleID(active.title_id)} · ${escapeHtml(active.region)} · ${active.status.toUpperCase()}</div>
          </div>
          <div class="section-actions">
            <button class="btn btn-danger btn-xs" data-q-cancel="${active.id}">Cancel</button>
          </div>
        </div>
        <div class="progress-track">
          <div class="progress-fill" style="width:${pct}%"></div>
        </div>
        <div class="active-meta">
          <span>${escapeHtml(active.current_file || (isDec ? "Decrypting contents..." : "Preparing download..."))}</span>
          <span class="mono">${isDec ? `${pct}%` : `${formatBytes(active.bytes_done)} / ${formatBytes(active.bytes_total)} (${pct}%)`}${spd ? ` · ${spd}` : ""}${eta ? ` · ${eta}` : ""}</span>
        </div>
      </div>
    `;
  } else {
    zone.innerHTML = "";
  }

  const rest = queue.filter((j) => !active || j.id !== active.id);
  const list = $("queueList");
  if (rest.length === 0 && !active) {
    list.innerHTML = `<div class="empty-state"><strong>Queue is empty</strong>Select games, updates, or DLC from the Catalog tab to start downloading to ${escapeHtml(serverLabel())}.</div>`;
    return;
  }
  if (rest.length === 0) {
    list.innerHTML = `<div class="empty-state">No other items waiting in queue.</div>`;
    return;
  }

  list.innerHTML = rest.map((j) => {
    const badgeClass = j.status === "failed" ? "badge-danger" : j.status === "queued" ? "badge-warn" : "badge-muted";
    return `
      <div class="list-row">
        <div class="list-row-main">
          <div class="list-row-title">
            <span>${escapeHtml(j.name)}</span>
            <span class="badge ${badgeClass}">${escapeHtml(j.status)}</span>
            ${j.decrypt_also ? `<span class="badge">+ Cemu Decrypt</span>` : ""}
          </div>
          <div class="list-row-meta">
            <span class="mono">${formatTitleID(j.title_id)}</span>
            <span>${escapeHtml(j.region)}</span>
            ${j.bytes_total > 0 ? `<span class="mono">${formatBytes(j.bytes_total)}</span>` : ""}
          </div>
          ${j.error_text ? `<div class="list-row-error">${escapeHtml(j.error_text)}</div>` : ""}
        </div>
        <div class="list-row-actions">
          ${j.status === "failed" ? `<button class="btn btn-secondary btn-xs" data-q-retry="${j.id}">Retry</button>` : ""}
          <button class="btn btn-ghost btn-xs" data-q-cancel="${j.id}">Remove</button>
        </div>
      </div>
    `;
  }).join("");
}

function renderLibraryView(library, worker) {
  const banner = $("workerBanner");
  const host = state.settings?.ftp_host || "";
  const remoteDir = state.settings?.ftp_remote_dir || "/fs/vol/external01/install";
  const isHTTP = Boolean(worker.sync_pull_active);
  const syncProto = isHTTP ? "HTTP" : "FTP";
  const ledClass = !worker.worker_alive && !isHTTP ? "led-warn" : (worker.wiiu_online || isHTTP) ? "led-online" : "led-offline";

  const rightBadges = [];
  if (worker.usb_total_bytes > 0) {
    const used = Math.max(0, worker.usb_total_bytes - (worker.usb_free_bytes || 0));
    rightBadges.push(`<button type="button" class="badge badge-ok storage-pill-link" data-jump-storage="1" title="Open Storage Manager">USB: ${formatBytes(used)} / ${formatBytes(worker.usb_total_bytes)} (${formatBytes(worker.usb_free_bytes)} free)</button>`);
  } else if (worker.usb_free_bytes > 0) {
    rightBadges.push(`<button type="button" class="badge badge-ok storage-pill-link" data-jump-storage="1" title="Open Storage Manager">USB Free: ${formatBytes(worker.usb_free_bytes)}</button>`);
  }
  if (isHTTP) {
    rightBadges.push(`<span class="badge badge-ok">Direct HTTP Sync</span>`);
  } else if (worker.wiiu_online && worker.on_wiiu_menu) {
    rightBadges.push(`<span class="badge badge-game">On Wii U Menu</span>`);
  }
  rightBadges.push(`<span class="mono">${worker.worker_alive ? "Worker Active" : "Worker Disconnected"}</span>`);

  const bannerSubtitle = isHTTP
    ? `Direct HTTP Pull · Keep-Awake Sync Mode (FTP bypassed)${worker.last_seen_at ? ` · Last seen ${formatRelTime(worker.last_seen_at)}` : ""}`
    : `Target: <code>${host ? `${escapeHtml(host)}:${state.settings?.ftp_port || 21}${escapeHtml(remoteDir)}` : "Not configured yet"}</code>${worker.last_seen_at ? ` · Last seen ${formatRelTime(worker.last_seen_at)}` : ""}`;

  banner.innerHTML = `
    <div class="worker-banner-left">
      <span class="led ${ledClass}"></span>
      <div>
        <div class="title-name">${escapeHtml(worker.status_message || "Wii U sync idle")}</div>
        <div class="form-hint">${bannerSubtitle}</div>
      </div>
    </div>
    <div class="worker-banner-right">${rightBadges.join("")}</div>
  `;

  renderCompanionBanner("companionSetupBannerLib", worker);
  renderCompanionBanner("companionSetupBannerStorage", worker);

  // Live Wii U SD Staged Panel (shows pre-existing / unmatched SD folders + Install All + Clean ._ Junk)
  const transferringFolders = new Set(
    (library || []).filter((it) => it.ftp_status === "transferring" && it.ftp_remote_folder).map((it) => it.ftp_remote_folder.toLowerCase())
  );
  const sdStaged = (Array.isArray(worker.sd_staged) ? worker.sd_staged : []).filter(
    (sf) => sf.folder && !sf.folder.includes("/") && !transferringFolders.has(sf.folder.toLowerCase())
  );
  const junkCount = worker.sd_junk_count || 0;
  const matchedFolders = new Set(
    (library || []).filter((it) => it.staged_on_sd && it.sd_folder && it.ftp_status !== "transferring").map((it) => it.sd_folder.toLowerCase())
  );
  const extraFolders = sdStaged.filter((sf) => !matchedFolders.has(sf.folder.toLowerCase()));

  const sdPanel = $("sdStagedPanel");
  if (sdStaged.length > 0 || junkCount > 0) {
    sdPanel.innerHTML = `
      <div class="sd-panel">
        <div class="sd-panel-head">
          <div class="sd-panel-title">
            <span>Staged on Wii U SD Card</span>
            <span class="badge badge-game">${sdStaged.length} folder${sdStaged.length === 1 ? "" : "s"}</span>
            ${worker.sd_scanned_at ? `<span class="form-hint">scanned ${formatRelTime(worker.sd_scanned_at)}</span>` : ""}
          </div>
          <div class="sd-panel-actions">
            ${junkCount > 0 ? `<button type="button" class="btn btn-secondary btn-xs" data-sd-clean-junk="1">Clean ${junkCount} macOS ._* Junk</button>` : ""}
            ${sdStaged.length > 0 ? `<button type="button" class="btn btn-primary btn-xs" data-sd-install-all="1">Install All Staged (${sdStaged.length})</button>` : ""}
          </div>
        </div>
        ${extraFolders.length > 0 ? `
          <div class="sd-folder-list">
            ${extraFolders.map((sf) => `
              <div class="sd-folder-row">
                <div>
                  <div class="sd-folder-name">${escapeHtml(sf.folder)}</div>
                  <div class="form-hint mono">${sf.title_id ? formatTitleID(sf.title_id) : "Pre-staged in sd:/install/"}</div>
                </div>
                <button type="button" class="btn btn-primary btn-xs" data-sd-install-folder="${escapeHtml(sf.folder)}">Install to USB</button>
              </div>
            `).join("")}
          </div>
        ` : `
          <div class="sd-panel-note">All ${sdStaged.length} folder${sdStaged.length === 1 ? "" : "s"} on your SD card match titles in your ${escapeHtml(serverLabel())} Library below — tap <strong>Install to USB</strong> on any item or install all at once above.</div>
        `}
      </div>
    `;
  } else {
    sdPanel.innerHTML = "";
  }

  const list = $("libraryList");
  if (!library || library.length === 0) {
    list.innerHTML = `<div class="empty-state"><strong>No downloaded titles on ${escapeHtml(serverLabel())} yet</strong>Completed downloads appear here with live Wii U FTP transfer status and USB install controls.</div>`;
    return;
  }

  list.innerHTML = library.map((item) => {
    let ftpBadge = `<span class="badge badge-muted">Not queued for Wii U</span>`;
    let ftpBar = "";
    if (item.ftp_status === "queued") {
      ftpBadge = `<span class="badge badge-warn">Queued for SD ${syncProto}</span>`;
    } else if (item.ftp_status === "transferring") {
      const pct = item.ftp_bytes_total > 0 ? Math.min(100, Math.round((item.ftp_bytes_done / item.ftp_bytes_total) * 100)) : 0;
      ftpBadge = `<span class="badge badge-game">${syncProto} to SD ${pct}% · ${item.ftp_files_done}/${item.ftp_files_total}</span>`;
      ftpBar = `
        <div class="progress-track" style="max-width:420px;margin:8px 0 2px;">
          <div class="progress-fill is-ok" style="width:${pct}%"></div>
        </div>
        <div class="form-hint mono">${escapeHtml(item.ftp_current_file || "")} ${formatSpeed(item.ftp_speed_bps)}</div>
      `;
    } else if (item.staged_on_sd) {
      ftpBadge = `<span class="badge badge-ok">Staged on SD${item.ftp_transferred_at ? ` · ${formatRelTime(item.ftp_transferred_at)}` : ""}</span>`;
    } else if (item.ftp_status === "transferred") {
      ftpBadge = `<span class="badge badge-ok">On SD · ${formatRelTime(item.ftp_transferred_at)}</span>`;
    } else if (item.ftp_status === "failed") {
      ftpBadge = `<span class="badge badge-danger">${syncProto} Failed</span>`;
    }

    let installBadge = "";
    let installBar = "";
    if (item.install_status === "pending") {
      installBadge = `<span class="badge badge-warn">Queued for USB Install</span>`;
    } else if (item.install_status === "waiting_menu") {
      installBadge = `<span class="badge badge-warn">Waiting for Wii U Menu</span>`;
    } else if (item.install_status === "installing") {
      const pct = item.install_bytes_total > 0 ? Math.min(100, Math.round((item.install_bytes_done / item.install_bytes_total) * 100)) : 0;
      installBadge = `<span class="badge badge-game">Installing to USB ${pct}%</span>`;
      installBar = `
        <div class="progress-track" style="max-width:420px;margin:8px 0 2px;">
          <div class="progress-fill is-ok" style="width:${pct}%"></div>
        </div>
        <div class="form-hint mono">USB Drive · ${formatBytes(item.install_bytes_done)} / ${formatBytes(item.install_bytes_total)}</div>
      `;
    } else if (item.install_status === "installed") {
      if (!item.staged_on_sd) ftpBadge = "";
      installBadge = `<span class="badge badge-ok">Installed on USB · ${formatRelTime(item.installed_at)}</span>`;
    } else if (item.install_status === "failed") {
      installBadge = `<span class="badge badge-danger">USB Install Failed</span>`;
    }

    const confirming = state.confirmDeleteId === item.id;
    const isStaged = (Boolean(item.staged_on_sd) && item.ftp_status !== "transferring") || (item.ftp_status === "transferred" && item.install_status !== "installed");
    const canInstallNow = isStaged && item.ftp_status !== "transferring" && item.install_status !== "installing";
    const sendLabel = item.ftp_status === "transferred" || item.staged_on_sd ? "Re-send to SD" : item.ftp_status === "failed" ? "Retry Sync" : "Send to Wii U";
    const sendDisabled = !item.wup_exists || item.ftp_status === "transferring" || item.ftp_status === "queued" || item.install_status === "installing";

    return `
      <div class="list-row">
        <div class="list-row-main">
          <div class="list-row-title">
            <span>${escapeHtml(item.name)}</span>
            ${item.wup_exists ? `<span class="badge">WUP</span>` : `<span class="badge badge-muted">WUP Removed</span>`}
            ${item.decrypted_exists ? `<span class="badge badge-ok">Decrypted (Cemu)</span>` : ""}
            ${ftpBadge}
            ${installBadge}
          </div>
          <div class="list-row-meta">
            <span class="mono">${formatTitleID(item.title_id)}</span>
            <span>${escapeHtml(item.region)}</span>
            <span class="mono">${formatBytes(item.bytes_total)}</span>
            <span>Saved ${formatRelTime(item.completed_at)}</span>
          </div>
          ${ftpBar}
          ${installBar}
          ${item.ftp_last_error ? `<div class="list-row-error">${escapeHtml(item.ftp_last_error)}</div>` : ""}
          ${item.install_error ? `<div class="list-row-error">${escapeHtml(item.install_error)}</div>` : ""}
        </div>
        <div class="list-row-actions">
          ${canInstallNow ? `<button class="btn btn-primary btn-xs" data-lib-install="${item.id}">Install to USB</button>` : ""}
          <button class="btn ${canInstallNow ? "btn-secondary" : "btn-primary"} btn-xs" data-lib-ftp="${item.id}" ${sendDisabled ? "disabled" : ""}>${sendLabel}</button>
          ${item.wup_exists && !item.decrypted_exists ? `<button class="btn btn-secondary btn-xs" data-lib-decrypt="${item.id}">Decrypt</button>` : ""}
          ${confirming
            ? `<button class="btn btn-danger btn-xs" data-lib-delete-confirm="${item.id}">Confirm Delete</button>
               <button class="btn btn-ghost btn-xs" data-lib-delete-cancel="1">Cancel</button>`
            : `<button class="btn btn-ghost btn-xs" data-lib-delete="${item.id}">Delete</button>`
          }
        </div>
      </div>
    `;
  }).join("");
}

// --- PWA Service Worker & Web Push ---

function isIOS() {
  return /iPad|iPhone|iPod/.test(navigator.userAgent) ||
    (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
}

function isStandalonePWA() {
  return window.matchMedia("(display-mode: standalone)").matches || Boolean(window.navigator.standalone);
}

function urlBase64ToUint8Array(base64String) {
  const padding = "=".repeat((4 - (base64String.length % 4)) % 4);
  const base64 = (base64String + padding).replaceAll("-", "+").replaceAll("_", "/");
  const rawData = atob(base64);
  const outputArray = new Uint8Array(rawData.length);
  for (let i = 0; i < rawData.length; ++i) {
    outputArray[i] = rawData.charCodeAt(i);
  }
  return outputArray;
}

async function initServiceWorker() {
  if (!("serviceWorker" in navigator)) return;
  try {
    state.swReg = await navigator.serviceWorker.register("/sw.js");
    navigator.serviceWorker.addEventListener("message", (event) => {
      if (event.data && event.data.type === "navigate" && event.data.url) {
        applyHashRoute(event.data.url);
      }
    });
    if (state.swReg.pushManager) {
      const sub = await state.swReg.pushManager.getSubscription();
      state.pushSubscribed = Boolean(sub);
    }
  } catch {
    // Non-HTTPS origins cannot register SW; handled gracefully in push UI.
  }
}

async function refreshPushUI() {
  const box = $("pushStatusBox");
  const toggleBtn = $("togglePushBtn");
  const testBtn = $("testPushBtn");
  const ios = isIOS();
  const standalone = isStandalonePWA();
  const secure = window.isSecureContext;

  if (!secure) {
    box.className = "push-box";
    const httpsURL = state.runtimeConfig?.public_https_url || "";
    if (httpsURL) {
      box.innerHTML = `Web Push requires HTTPS. Open <a href="${escapeHtml(httpsURL)}" target="_blank" rel="noopener noreferrer"><code>${escapeHtml(httpsURL)}</code></a> to enable push notifications${ios ? " and Add to Home Screen" : ""}.`;
    } else {
      box.innerHTML = `Web Push requires HTTPS. Access this app over HTTPS (e.g., via Tailscale Serve, Caddy, or a reverse proxy) to enable push notifications${ios ? " and Add to Home Screen" : ""}.`;
    }
    toggleBtn.disabled = true;
    testBtn.disabled = state.live.push_subscriptions === 0;
    return;
  }

  if (ios && !standalone) {
    box.className = "push-box";
    box.innerHTML = `<strong>Install to iPhone Home Screen first:</strong> Tap the Safari <strong>Share</strong> button, then choose <strong>Add to Home Screen</strong>. Open the <strong>Wii U DL</strong> app icon from your Home Screen to unlock native iOS push notifications.`;
    toggleBtn.disabled = true;
    testBtn.disabled = state.live.push_subscriptions === 0;
    return;
  }

  if (!("PushManager" in window) || !("Notification" in window) || !state.swReg) {
    box.className = "push-box";
    box.textContent = "This browser does not support Web Push notifications.";
    toggleBtn.disabled = true;
    testBtn.disabled = true;
    return;
  }

  const sub = await state.swReg.pushManager.getSubscription();
  state.pushSubscribed = Boolean(sub);
  toggleBtn.disabled = false;

  if (Notification.permission === "denied") {
    box.className = "push-box";
    box.textContent = "Notifications are blocked in browser/iOS settings for this site. Re-enable them in Settings to receive alerts.";
    toggleBtn.disabled = true;
    testBtn.disabled = state.live.push_subscriptions === 0;
    return;
  }

  if (state.pushSubscribed) {
    box.className = "push-box is-ready";
    const total = Math.max(1, state.live.push_subscriptions || 0);
    box.textContent = `Push notifications enabled on this device (${total} subscribed device${total === 1 ? "" : "s"} total).`;
    toggleBtn.textContent = "Disable on This Device";
    toggleBtn.className = "btn btn-ghost btn-xs";
    testBtn.disabled = false;
  } else {
    box.className = "push-box";
    box.textContent = "Ready to subscribe. Tap Enable Push Notifications to receive live alerts when downloads and Wii U USB installs complete.";
    toggleBtn.textContent = "Enable Push Notifications";
    toggleBtn.className = "btn btn-primary btn-xs";
    testBtn.disabled = (state.live.push_subscriptions || 0) === 0;
  }
}

async function togglePushSubscription() {
  const btn = $("togglePushBtn");
  btn.disabled = true;
  try {
    if (!state.swReg) {
      state.swReg = await navigator.serviceWorker.register("/sw.js");
    }
    const existing = await state.swReg.pushManager.getSubscription();
    if (existing) {
      const endpoint = existing.endpoint;
      await existing.unsubscribe();
      await api("/api/push/subscribe", {
        method: "DELETE",
        body: JSON.stringify({ endpoint }),
      });
      state.pushSubscribed = false;
      toast("Push notifications disabled on this device", "info");
    } else {
      const perm = await Notification.requestPermission();
      if (perm !== "granted") {
        toast("Notification permission was not granted", "err");
        await refreshPushUI();
        return;
      }
      const { public_key } = await api("/api/push/vapid-key");
      const sub = await state.swReg.pushManager.subscribe({
        userVisibleOnly: true,
        applicationServerKey: urlBase64ToUint8Array(public_key),
      });
      await api("/api/push/subscribe", {
        method: "POST",
        body: JSON.stringify(sub.toJSON()),
      });
      state.pushSubscribed = true;
      toast("Push notifications enabled!", "ok");
    }
  } catch (err) {
    toast(err.message || "Failed updating push subscription", "err");
  } finally {
    await refreshPushUI();
  }
}

// --- Settings Drawer ---

async function loadSettings() {
  try {
    const cfg = await api("/api/settings");
    state.settings = cfg;
    state.region = cfg.default_region || "usa";
    updateRegionPills();
    $("batchDecryptToggle").checked = Boolean(cfg.decrypt_also);
  } catch (err) {
    toast(err.message, "err");
  }
}

function renderCompanionStatusPills(worker) {
  const el = $("companionStatusPills");
  if (!el) return;
  const w = worker || state.live.worker || {};
  const wlBadge = w.wiiload_installed
    ? `<span class="badge badge-ok">wiiload.wps Installed</span>`
    : `<span class="badge badge-warn">wiiload.wps Missing</span>`;
  let appBadge = `<span class="badge badge-warn">WiiUAutoInstaller.wuhb Missing</span>`;
  if (w.autoinstaller_up_to_date) {
    appBadge = `<span class="badge badge-ok">WiiUAutoInstaller.wuhb Up to Date</span>`;
  } else if (w.autoinstaller_installed) {
    appBadge = `<span class="badge badge-warn">WiiUAutoInstaller.wuhb Update Available</span>`;
  }
  el.innerHTML = `${wlBadge}${appBadge}`;
}

function renderCompanionBanner(containerId, worker) {
  const el = $(containerId);
  if (!el) return;
  const w = worker || {};
  if (!w.wiiu_online || (w.wiiload_installed && w.autoinstaller_up_to_date)) {
    el.innerHTML = "";
    return;
  }
  const missingBoth = !w.wiiload_installed && !w.autoinstaller_installed;
  const title = missingBoth
    ? "Finish 1-Click Wii U Auto-Installer Setup"
    : !w.wiiload_installed
      ? "Install wiiload.wps + Wii U Auto-Installer to SD"
      : w.autoinstaller_installed
        ? "Update Available for WiiUAutoInstaller.wuhb"
        : "Install WiiUAutoInstaller.wuhb to Wii U SD";
  const desc = !w.wiiload_installed
    ? "Uploads wiiload.wps and WiiUAutoInstaller.wuhb directly to your Wii U SD card over FTP (no SD removal). Reboot your Wii U once after installing."
    : "Uploads the latest WiiUAutoInstaller.wuhb to sd:/wiiu/apps/ over FTP so USB auto-installs, storage scans, and safe uninstalls stay in sync.";
  el.innerHTML = `
    <div class="companion-banner">
      <div class="companion-banner-copy">
        <div class="companion-banner-title">${escapeHtml(title)}</div>
        <div class="form-hint">${escapeHtml(desc)}</div>
      </div>
      <div class="companion-banner-actions">
        <button type="button" class="btn btn-primary btn-xs" data-oneclick-companion="1">1-Click Install to Wii U SD</button>
        <button type="button" class="btn btn-ghost btn-xs" data-open-setup-guide="1">Setup Guide</button>
      </div>
    </div>
  `;
}

async function runOneClickCompanionInstall(btn, resultBox) {
  const prevText = btn.textContent;
  btn.disabled = true;
  btn.textContent = "Uploading to Wii U SD...";
  if (resultBox) {
    resultBox.className = "probe-result";
    resultBox.textContent = "Uploading wiiload.wps + WiiUAutoInstaller.wuhb via FTPiiU...";
    resultBox.classList.remove("is-hidden");
  }
  try {
    const res = await api("/api/wiiu/install-wiiload", { method: "POST" });
    if (resultBox) {
      resultBox.className = `probe-result ${res.success ? "is-ok" : "is-err"}`;
      resultBox.textContent = res.message;
    }
    toast(res.message, res.success ? "ok" : "err");
    if (res.success) {
      renderCompanionStatusPills({ ...state.live.worker, wiiload_installed: true, autoinstaller_installed: true, autoinstaller_up_to_date: true });
    }
  } catch (err) {
    if (resultBox) {
      resultBox.className = "probe-result is-err";
      resultBox.textContent = err.message;
    }
    toast(err.message, "err");
  } finally {
    btn.disabled = false;
    btn.textContent = prevText;
  }
}

function defaultCallbackGuess() {
  const fromEnv = state.runtimeConfig?.default_callback_url || "";
  if (fromEnv) return fromEnv;
  if (window.location.protocol === "http:" && !["localhost", "127.0.0.1"].includes(window.location.hostname)) {
    return window.location.origin;
  }
  return "";
}

function openSettingsDrawer() {
  const cfg = state.settings || {};
  $("setFtpEnabled").checked = cfg.ftp_enabled !== false;
  $("setFtpAutoQueue").checked = cfg.ftp_auto_queue !== false;
  $("setFtpHost").value = cfg.ftp_host || "";
  $("setFtpPort").value = cfg.ftp_port || 21;
  $("setFtpUser").value = cfg.ftp_user || "anonymous";
  $("setFtpPass").value = cfg.ftp_pass || "";
  $("setFtpRemoteDir").value = cfg.ftp_remote_dir || "/fs/vol/external01/install";
  $("setFtpPollSec").value = cfg.ftp_poll_interval_sec || 30;
  $("setFtpDeleteAfter").checked = Boolean(cfg.ftp_delete_after_transfer);
  $("setAutoInstall").checked = cfg.auto_install_enabled !== false;
  $("setAutoInstallPerGame").checked = cfg.auto_install_per_game !== false;
  $("setAutoInstallMenuOnly").checked = cfg.auto_install_only_on_menu !== false;
  $("setAutoInstallMenuIdleSec").value = cfg.auto_install_menu_idle_sec ?? 180;
  $("setAutoInstallDeleteSD").checked = cfg.auto_install_delete_sd !== false;
  $("setCallbackURL").value = cfg.callback_url || defaultCallbackGuess();
  $("setWiiloadPort").value = cfg.wiiload_port || 4299;
  $("setNotifyDownload").checked = cfg.notify_download_done !== false;
  $("setNotifyFtp").checked = cfg.notify_ftp_done !== false;
  $("setNotifyInstall").checked = cfg.notify_install_done !== false;
  $("setNotifyErrors").checked = cfg.notify_errors !== false;
  $("setNotifyLowSpace").checked = cfg.notify_low_space !== false;
  $("setLowUsbAlertGb").value = cfg.low_usb_alert_gb ?? 20;
  renderCompanionStatusPills(state.live.worker);
  $("wiiloadResult").classList.add("is-hidden");
  $("setDefaultRegion").value = cfg.default_region || "usa";
  $("setSuggestRelated").checked = cfg.suggest_related !== false;
  $("setDecryptAlso").checked = Boolean(cfg.decrypt_also);
  $("settingsDbInfo").textContent = `${state.live.catalog_count.toLocaleString()} titles loaded (${state.catalog.source || "bundled"})`;
  $("probeResult").classList.add("is-hidden");
  $("settingsBackdrop").classList.remove("is-hidden");
  refreshPushUI();
}

function closeSettingsDrawer() {
  $("settingsBackdrop").classList.add("is-hidden");
}

function readSettingsForm() {
  return {
    default_region: $("setDefaultRegion").value,
    decrypt_also: $("setDecryptAlso").checked,
    delete_encrypted: false,
    suggest_related: $("setSuggestRelated").checked,
    continue_on_error: true,
    ftp_enabled: $("setFtpEnabled").checked,
    ftp_auto_queue: $("setFtpAutoQueue").checked,
    ftp_host: $("setFtpHost").value.trim(),
    ftp_port: parseInt($("setFtpPort").value, 10) || 21,
    ftp_user: $("setFtpUser").value.trim() || "anonymous",
    ftp_pass: $("setFtpPass").value,
    ftp_remote_dir: $("setFtpRemoteDir").value.trim() || "/fs/vol/external01/install",
    ftp_poll_interval_sec: parseInt($("setFtpPollSec").value, 10) || 30,
    ftp_delete_after_transfer: $("setFtpDeleteAfter").checked,
    auto_install_enabled: $("setAutoInstall").checked,
    auto_install_per_game: $("setAutoInstallPerGame").checked,
    auto_install_only_on_menu: $("setAutoInstallMenuOnly").checked,
    auto_install_menu_idle_sec: Math.max(0, parseInt($("setAutoInstallMenuIdleSec").value, 10) || 0),
    auto_install_delete_sd: $("setAutoInstallDeleteSD").checked,
    wiiload_port: parseInt($("setWiiloadPort").value, 10) || 4299,
    callback_url: $("setCallbackURL").value.trim(),
    notify_download_done: $("setNotifyDownload").checked,
    notify_ftp_done: $("setNotifyFtp").checked,
    notify_install_done: $("setNotifyInstall").checked,
    notify_errors: $("setNotifyErrors").checked,
    notify_low_space: $("setNotifyLowSpace").checked,
    low_usb_alert_gb: Math.max(0, parseInt($("setLowUsbAlertGb").value, 10) || 0),
  };
}

async function runFTPProbe(fromDrawer) {
  const box = $("probeResult");
  const btn = fromDrawer ? $("drawerTestFtpBtn") : $("testFtpInlineBtn");
  const prevLabel = btn.textContent;
  btn.disabled = true;
  btn.textContent = "Scanning Wii U...";
  if (fromDrawer) {
    try {
      state.settings = await api("/api/settings", { method: "PUT", body: JSON.stringify(readSettingsForm()) });
    } catch (err) {
      toast(err.message, "err");
      btn.disabled = false;
      btn.textContent = prevLabel;
      return;
    }
    box.className = "probe-result";
    box.textContent = "Contacting Wii U via background FTP worker...";
    box.classList.remove("is-hidden");
  }

  try {
    const res = await api("/api/ftp/test", { method: "POST" });
    if (fromDrawer) {
      box.className = `probe-result ${res.success ? "is-ok" : "is-err"}`;
      box.textContent = res.message;
      if (res.success && res.detected_path) {
        $("setFtpRemoteDir").value = res.detected_path;
      }
    } else {
      toast(res.message, res.success ? "ok" : "err");
    }
  } catch (err) {
    if (fromDrawer) {
      box.className = "probe-result is-err";
      box.textContent = err.message;
    } else {
      toast(err.message, "err");
    }
  } finally {
    btn.disabled = false;
    btn.textContent = prevLabel;
  }
}

// --- Navigation & Event Wiring ---

function switchTab(tab) {
  state.tab = tab;
  document.querySelectorAll(".nav-tab").forEach((b) => {
    const active = b.dataset.tab === tab;
    b.classList.toggle("is-active", active);
    b.setAttribute("aria-selected", String(active));
  });
  document.querySelectorAll(".view").forEach((v) => {
    v.classList.toggle("is-active", v.id === `view-${tab}`);
  });
  if (tab === "storage") {
    loadStorage();
  }
}

function applyHashRoute(raw) {
  const hash = String(raw || window.location.hash || "").split("#")[1] || "";
  if (["catalog", "queue", "library", "storage"].includes(hash)) {
    switchTab(hash);
  }
}

// --- 3-Tier Storage Tracking & Management ---

let lastStorageScannedStamp = "";
let storageFetchInFlight = false;

function maybeRefreshStorageOnStateChange(worker) {
  const stamp = `${worker.storage_scanned_at || ""}|${worker.sd_scanned_at || ""}|${(state.live.installed_title_ids || []).length}`;
  if (stamp !== lastStorageScannedStamp && !storageFetchInFlight) {
    lastStorageScannedStamp = stamp;
    loadStorage();
  }
}

async function loadStorage() {
  if (storageFetchInFlight) return;
  storageFetchInFlight = true;
  try {
    const data = await api(`/api/storage?days=${state.storageDays}`);
    state.storage = data;
    lastStorageScannedStamp = `${data.worker?.storage_scanned_at || ""}|${data.worker?.sd_scanned_at || ""}|${(data.installed_titles || []).length}`;
    // Prune any selected uninstall IDs that no longer exist on USB
    const liveIds = new Set((data.installed_titles || []).map((t) => t.title_id));
    for (const tid of Array.from(state.usbSelected.keys())) {
      if (!liveIds.has(tid)) state.usbSelected.delete(tid);
    }
    renderStorageView();
  } catch (err) {
    toast(err.message, "err");
  } finally {
    storageFetchInFlight = false;
  }
}

function formatSignedDelta(deltaBytes) {
  if (!deltaBytes) return `<span class="badge badge-muted">0 B</span>`;
  const abs = Math.abs(deltaBytes);
  if (abs < 1024 * 1024) return `<span class="badge badge-muted">${deltaBytes > 0 ? "+" : "-"}${formatBytes(abs)}</span>`;
  const cls = deltaBytes > 0 ? "badge-warn" : "badge-ok";
  return `<span class="badge ${cls}">${deltaBytes > 0 ? "+" : "-"}${formatBytes(abs)}</span>`;
}

function renderStorageChart(snapshots, usbTotalBytes, lowAlertGB) {
  const wrap = $("storageChartWrap");
  const eventsEl = $("storageEventsList");
  const tooltip = $("storageChartTooltip");
  tooltip.classList.add("is-hidden");

  const valid = (snapshots || []).filter((s) => s.usb_total_bytes > 0);
  if (valid.length === 0) {
    wrap.innerHTML = `<div class="empty-state" style="padding:26px 12px;border:none;"><strong>No storage history yet</strong>Tap <strong>Scan Wii U Storage &amp; Games</strong> while your Wii U is on the Home Menu to record your first USB HDD &amp; SD card snapshot.</div>`;
    eventsEl.innerHTML = "";
    return;
  }

  const GiB = 1024 * 1024 * 1024;
  const maxTotal = Math.max(usbTotalBytes || 0, ...valid.map((s) => s.usb_total_bytes || 0));
  const maxGB = Math.max(1, maxTotal / GiB);

  const W = 720;
  const H = 205;
  const padL = 54;
  const padR = 16;
  const padT = 16;
  const padB = 28;
  const plotW = W - padL - padR;
  const plotH = H - padT - padB;

  const yForGB = (gb) => padT + plotH - Math.max(0, Math.min(1, gb / maxGB)) * plotH;
  const xForIdx = (i) => (valid.length === 1 ? padL + plotW / 2 : padL + (i / (valid.length - 1)) * plotW);

  const pts = valid.map((s, i) => ({
    x: xForIdx(i),
    y: yForGB((s.usb_used_bytes || 0) / GiB),
    snap: s,
    idx: i,
  }));

  const gridLines = [0, 0.25, 0.5, 0.75, 1].map((frac) => {
    const gb = maxGB * frac;
    const y = yForGB(gb);
    return `
      <line class="chart-grid-line" x1="${padL}" y1="${y.toFixed(1)}" x2="${W - padR}" y2="${y.toFixed(1)}"></line>
      <text class="chart-axis-text" x="${padL - 8}" y="${(y + 3.5).toFixed(1)}" text-anchor="end">${gb >= 100 ? Math.round(gb) : gb.toFixed(1)}G</text>
    `;
  }).join("");

  let warnLine = "";
  if (lowAlertGB > 0 && maxGB > lowAlertGB) {
    const warnY = yForGB(maxGB - lowAlertGB);
    warnLine = `
      <line class="chart-warn-line" x1="${padL}" y1="${warnY.toFixed(1)}" x2="${W - padR}" y2="${warnY.toFixed(1)}"></line>
      <text class="chart-axis-text" x="${W - padR}" y="${(warnY - 4).toFixed(1)}" text-anchor="end" style="fill:var(--danger);">Low alert (${lowAlertGB}G free)</text>
    `;
  }

  let pathHtml = "";
  if (pts.length > 1) {
    const linePts = pts.map((p) => `${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(" ");
    const areaPath = `M ${pts[0].x.toFixed(1)} ${(padT + plotH).toFixed(1)} L ${pts.map((p) => `${p.x.toFixed(1)} ${p.y.toFixed(1)}`).join(" L ")} L ${pts[pts.length - 1].x.toFixed(1)} ${(padT + plotH).toFixed(1)} Z`;
    pathHtml = `
      <path d="${areaPath}" fill="url(#usbAreaGrad)"></path>
      <polyline class="chart-line" points="${linePts}"></polyline>
    `;
  }

  const labelStep = Math.max(1, Math.ceil(pts.length / 5));
  const xLabels = pts
    .filter((_, i) => i === 0 || i === pts.length - 1 || i % labelStep === 0)
    .map((p) => {
      const dt = new Date(p.snap.recorded_at);
      const txt = `${dt.getMonth() + 1}/${dt.getDate()}`;
      return `<text class="chart-axis-text" x="${p.x.toFixed(1)}" y="${H - 8}" text-anchor="middle">${txt}</text>`;
    }).join("");

  const dots = pts.map((p) => `
    <circle class="chart-dot" cx="${p.x.toFixed(1)}" cy="${p.y.toFixed(1)}" r="4" data-snap-idx="${p.idx}"></circle>
  `).join("");

  wrap.innerHTML = `
    <svg class="storage-svg" viewBox="0 0 ${W} ${H}" role="img" aria-label="Wii U USB HDD storage usage over time">
      <defs>
        <linearGradient id="usbAreaGrad" x1="0" y1="0" x2="0" y2="1">
          <stop offset="0%" stop-color="oklch(62% 0.145 228)" stop-opacity="0.32"></stop>
          <stop offset="100%" stop-color="oklch(62% 0.145 228)" stop-opacity="0.02"></stop>
        </linearGradient>
      </defs>
      ${gridLines}
      ${warnLine}
      ${pathHtml}
      ${dots}
      ${xLabels}
    </svg>
  `;

  // Wire hover & tap tooltips on chart points
  wrap.querySelectorAll(".chart-dot").forEach((dot) => {
    const show = () => {
      const idx = parseInt(dot.dataset.snapIdx, 10);
      const s = valid[idx];
      if (!s) return;
      const dtStr = new Date(s.recorded_at).toLocaleString();
      tooltip.innerHTML = `
        <span><strong>${escapeHtml(s.trigger_label || s.trigger)}</strong> · <span class="mono">${escapeHtml(dtStr)}</span></span>
        <span class="mono">Used: ${formatBytes(s.usb_used_bytes)} · Free: ${formatBytes(s.usb_free_bytes)} · ${s.usb_title_count} titles</span>
      `;
      tooltip.classList.remove("is-hidden");
    };
    dot.addEventListener("mouseenter", show);
    dot.addEventListener("click", show);
  });

  // Recent activity & delta log (newest first, max 12 rows)
  const withDeltas = valid.map((s, i) => ({
    ...s,
    delta: i > 0 ? Number(s.usb_used_bytes) - Number(valid[i - 1].usb_used_bytes) : 0,
  })).reverse().slice(0, 12);

  eventsEl.innerHTML = `
    <div class="detail-kv-label" style="margin-bottom:4px;">Recent Storage Snapshots</div>
    ${withDeltas.map((ev) => {
      const trigCls = ev.trigger === "install" ? "badge-game" : ev.trigger === "uninstall" ? "badge-ok" : "badge-muted";
      return `
        <div class="storage-event-row">
          <div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap;">
            <span class="badge ${trigCls}">${escapeHtml(ev.trigger)}</span>
            <span>${escapeHtml(ev.trigger_label || "Storage snapshot")}</span>
            <span class="form-hint">${formatRelTime(ev.recorded_at)}</span>
          </div>
          <div style="display:flex;align-items:center;gap:8px;">
            <span class="mono">${formatBytes(ev.usb_used_bytes)} used · ${formatBytes(ev.usb_free_bytes)} free</span>
            ${formatSignedDelta(ev.delta)}
          </div>
        </div>
      `;
    }).join("")}
  `;
}

function renderStorageView() {
  if (!state.storage) return;
  const { wiiu_usb, wiiu_sd, installed_titles, snapshots } = state.storage;
  const serverArchive = state.storage.server || { usage: {}, items: [], reclaimable_count: 0, reclaimable_bytes: 0 };
  const srvName = serverLabel();

  renderCompanionBanner("companionSetupBannerStorage", state.storage.worker || state.live.worker);

  $("storageLastScanned").textContent = wiiu_usb.scanned_at
    ? `Last Wii U storage scan: ${formatRelTime(wiiu_usb.scanned_at)} (${new Date(wiiu_usb.scanned_at).toLocaleString()}). Automatically updates after every USB install or uninstall.`
    : "Tap Scan Wii U Storage & Games while on the Wii U Menu to read exact USB HDD & SD space plus your installed games.";

  // 1. 3-Tier Capacity Cards
  const usbPct = wiiu_usb.total_bytes > 0 ? Math.min(100, Math.round((wiiu_usb.used_bytes / wiiu_usb.total_bytes) * 100)) : 0;
  const lowThreshBytes = (wiiu_usb.low_alert_gb || 0) * (1024 ** 3);
  const usbBarCls = (lowThreshBytes > 0 && wiiu_usb.total_bytes > 0 && wiiu_usb.free_bytes < lowThreshBytes)
    ? "is-danger"
    : usbPct >= 85 ? "is-warn" : "";

  const sdPct = wiiu_sd.total_bytes > 0 ? Math.min(100, Math.round((wiiu_sd.used_bytes / wiiu_sd.total_bytes) * 100)) : 0;
  const tUsage = serverArchive.usage || {};
  const tDenom = Math.max(1, tUsage.total_used_bytes || 1);
  const wupPct = tUsage.total_used_bytes > 0 ? Math.round((tUsage.wup_bytes / tDenom) * 100) : 0;
  const decPct = tUsage.total_used_bytes > 0 ? Math.round((tUsage.decrypted_bytes / tDenom) * 100) : 0;
  const filesPct = Math.max(0, 100 - wupPct - decPct);

  $("storageCards").innerHTML = `
    <div class="storage-card">
      <div class="storage-card-head">
        <span class="storage-card-title">Wii U USB HDD</span>
        <span class="badge ${usbBarCls === "is-danger" ? "badge-danger" : "badge-game"}">${wiiu_usb.total_bytes > 0 ? `${usbPct}% full` : "Not scanned"}</span>
      </div>
      ${wiiu_usb.total_bytes > 0 ? `
        <div>
          <div class="storage-metric">${formatBytes(wiiu_usb.free_bytes)} free</div>
          <div class="storage-metric-sub">${formatBytes(wiiu_usb.used_bytes)} used of ${formatBytes(wiiu_usb.total_bytes)} · ${wiiu_usb.title_count} titles</div>
        </div>
        <div class="meter-track"><div class="meter-fill ${usbBarCls}" style="width:${usbPct}%"></div></div>
      ` : `
        <div class="form-hint">Run a storage scan from the button above (takes ~5s on the Wii U Menu).</div>
      `}
    </div>

    <div class="storage-card">
      <div class="storage-card-head">
        <span class="storage-card-title">Wii U SD Card</span>
        <span class="badge">${(wiiu_sd.staged || []).length} staged</span>
      </div>
      ${wiiu_sd.total_bytes > 0 ? `
        <div>
          <div class="storage-metric">${formatBytes(wiiu_sd.free_bytes)} free</div>
          <div class="storage-metric-sub">${formatBytes(wiiu_sd.used_bytes)} used of ${formatBytes(wiiu_sd.total_bytes)}${wiiu_sd.junk_count > 0 ? ` · ${wiiu_sd.junk_count} ._* junk` : ""}</div>
        </div>
        <div class="meter-track"><div class="meter-fill is-ok" style="width:${sdPct}%"></div></div>
      ` : `
        <div class="storage-metric">${(wiiu_sd.staged || []).length} staged folder${(wiiu_sd.staged || []).length === 1 ? "" : "s"}</div>
        <div class="form-hint">SD total/free space populates automatically on your next Wii U scan or install.</div>
      `}
    </div>

    <div class="storage-card">
      <div class="storage-card-head">
        <span class="storage-card-title">${escapeHtml(srvName)} Archive</span>
        <span class="badge badge-muted">${formatBytes(tUsage.disk_free_bytes)} disk free</span>
      </div>
      <div>
        <div class="storage-metric">${formatBytes(tUsage.total_used_bytes)}</div>
        <div class="storage-metric-sub">in <code>/downloads</code>${serverArchive.reclaimable_count > 0 ? ` · ${formatBytes(serverArchive.reclaimable_bytes)} already on Wii U` : ""}</div>
      </div>
      <div class="meter-track">
        <div class="meter-fill" style="width:${wupPct}%" title="WUP: ${formatBytes(tUsage.wup_bytes)}"></div>
        <div class="meter-fill is-dec" style="width:${decPct}%" title="Decrypted: ${formatBytes(tUsage.decrypted_bytes)}"></div>
        <div class="meter-fill is-files" style="width:${filesPct}%" title="Files: ${formatBytes(tUsage.files_bytes)}"></div>
      </div>
      <div class="storage-legend">
        <span><i class="legend-dot" style="background:var(--accent)"></i>WUP ${formatBytes(tUsage.wup_bytes)}</span>
        <span><i class="legend-dot" style="background:oklch(74% 0.11 190)"></i>Cemu ${formatBytes(tUsage.decrypted_bytes)}</span>
        <span><i class="legend-dot" style="background:var(--text-muted)"></i>Files ${formatBytes(tUsage.files_bytes)}</span>
      </div>
    </div>
  `;

  // 2. Timeline chart + delta log
  renderStorageChart(snapshots, wiiu_usb.total_bytes, wiiu_usb.low_alert_gb);

  // 3. Installed Wii U USB Titles list
  renderUSBInstalledList(installed_titles || []);

  // 4. Wii U SD Card Staging list (with Install + Delete from SD)
  const transferringFolders = new Set(
    (state.live.library || []).filter((it) => it.ftp_status === "transferring" && it.ftp_remote_folder).map((it) => it.ftp_remote_folder.toLowerCase())
  );
  const sdFolders = (wiiu_sd.staged || []).filter((sf) => sf.folder && !sf.folder.includes("/"));
  $("storageSdActions").innerHTML = `
    ${wiiu_sd.junk_count > 0 ? `<button type="button" class="btn btn-secondary btn-xs" data-stor-clean-junk="1">Clean ${wiiu_sd.junk_count} ._* Junk</button>` : ""}
    ${sdFolders.length > 0 ? `<button type="button" class="btn btn-primary btn-xs" data-stor-install-all="1">Install All Staged (${sdFolders.length})</button>` : ""}
  `;
  const sdList = $("storageSdList");
  if (sdFolders.length === 0) {
    sdList.innerHTML = `<div class="empty-state">No WUP folders currently staged in <code>/fs/vol/external01/install/</code>.</div>`;
  } else {
    sdList.innerHTML = sdFolders.map((sf) => {
      const busy = transferringFolders.has(sf.folder.toLowerCase());
      const confirming = state.confirmSdDeleteFolder === sf.folder;
      return `
        <div class="list-row">
          <div class="list-row-main">
            <div class="list-row-title">
              <span>${escapeHtml(sf.folder)}</span>
              ${busy ? `<span class="badge badge-game">Uploading...</span>` : ""}
            </div>
            <div class="list-row-meta">
              <span class="mono">${sf.title_id ? formatTitleID(sf.title_id) : "Staged in sd:/install/"}</span>
            </div>
          </div>
          <div class="list-row-actions">
            <button type="button" class="btn btn-primary btn-xs" data-stor-sd-install="${escapeHtml(sf.folder)}" ${busy ? "disabled" : ""}>Install to USB</button>
            ${confirming
              ? `<button type="button" class="btn btn-danger btn-xs" data-stor-sd-del-confirm="${escapeHtml(sf.folder)}">Confirm Delete</button>
                 <button type="button" class="btn btn-ghost btn-xs" data-stor-sd-del-cancel="1">Cancel</button>`
              : `<button type="button" class="btn btn-ghost btn-xs" data-stor-sd-del="${escapeHtml(sf.folder)}" ${busy ? "disabled" : ""}>Delete from SD</button>`
            }
          </div>
        </div>
      `;
    }).join("");
  }

  // 5. Server Archive Reclamation list
  $("storageServerActions").innerHTML = serverArchive.reclaimable_count > 0
    ? `<button type="button" class="btn btn-secondary btn-xs" id="pruneInstalledServerBtn">Prune ${serverArchive.reclaimable_count} Installed WUPs (Free ${formatBytes(serverArchive.reclaimable_bytes)})</button>`
    : "";

  const tItems = [...(serverArchive.items || [])].sort((a, b) => (b.bytes_total || 0) - (a.bytes_total || 0));
  const tList = $("storageServerList");
  if (tItems.length === 0) {
    tList.innerHTML = `<div class="empty-state">No local WUP or decrypted files archived on ${escapeHtml(srvName)}.</div>`;
  } else {
    tList.innerHTML = tItems.map((it) => {
      const confirming = state.confirmServerPruneId === it.id;
      return `
        <div class="list-row">
          <div class="list-row-main">
            <div class="list-row-title">
              <span>${escapeHtml(it.name)}</span>
              ${it.installed_on_wiiu ? `<span class="badge badge-ok">On Wii U USB</span>` : `<span class="badge badge-muted">${escapeHtml(srvName)} Only</span>`}
              ${it.wup_exists ? `<span class="badge">WUP</span>` : ""}
              ${it.decrypted_exists ? `<span class="badge badge-vc">Cemu</span>` : ""}
            </div>
            <div class="list-row-meta">
              <span class="mono">${formatTitleID(it.title_id)}</span>
              <span class="mono">${formatBytes(it.bytes_total)}</span>
            </div>
          </div>
          <div class="list-row-actions">
            ${confirming
              ? `<button type="button" class="btn btn-danger btn-xs" data-server-prune-confirm="${it.id}">Confirm Free Space</button>
                 <button type="button" class="btn btn-ghost btn-xs" data-server-prune-cancel="1">Cancel</button>`
              : `<button type="button" class="btn btn-ghost btn-xs" data-server-prune="${it.id}">Free ${escapeHtml(srvName)} Copy</button>`
            }
          </div>
        </div>
      `;
    }).join("");
  }
}

function renderUSBInstalledList(titles) {
  $("usbInstalledCountBadge").textContent = String(titles.length);
  const q = state.usbSearch.trim().toLowerCase();
  const filtered = titles.filter((t) => {
    if (state.usbCat !== "all" && t.category !== state.usbCat) return false;
    if (q && !t.name.toLowerCase().includes(q) && !t.title_id.toLowerCase().includes(q.replaceAll("-", ""))) return false;
    return true;
  });

  filtered.sort((a, b) => {
    if (state.usbSort === "size:asc") return (a.size_bytes || 0) - (b.size_bytes || 0);
    if (state.usbSort === "name:asc") return a.name.localeCompare(b.name);
    return (b.size_bytes || 0) - (a.size_bytes || 0);
  });

  // Update selection bar
  const selBar = $("usbSelectionBar");
  if (state.usbSelected.size > 0) {
    let sum = 0;
    for (const t of state.usbSelected.values()) sum += t.size_bytes || 0;
    $("usbSelectSummary").textContent = `${state.usbSelected.size} selected · frees ${formatBytes(sum)}`;
    selBar.classList.remove("is-hidden");
  } else {
    selBar.classList.add("is-hidden");
  }

  const list = $("usbInstalledList");
  if (titles.length === 0) {
    list.innerHTML = `<div class="empty-state"><strong>No Wii U USB inventory synced yet</strong>Tap <strong>Scan Wii U Storage &amp; Games</strong> while on the Wii U Menu to load all installed games and exact sizes.</div>`;
    return;
  }
  if (filtered.length === 0) {
    list.innerHTML = `<div class="empty-state">No installed USB titles match your filter.</div>`;
    return;
  }

  list.innerHTML = filtered.map((t) => {
    const checked = state.usbSelected.has(t.title_id);
    const catClass = t.category === "game" ? "badge-game" : t.category === "update" ? "badge-update" : t.category === "dlc" ? "badge-dlc" : "";
    const coverHtml = t.gametdb_id
      ? `<img class="usb-mini-cover" src="/api/covers/${encodeURIComponent(t.gametdb_id)}" alt="" loading="lazy" onerror="this.style.display='none'">`
      : "";
    return `
      <div class="list-row">
        <div class="usb-row-left">
          <input type="checkbox" data-usb-select="${t.title_id}" ${checked ? "checked" : ""}>
          ${coverHtml}
          <div class="list-row-main">
            <div class="list-row-title">
              <span>${escapeHtml(t.name)}</span>
              <span class="badge ${catClass}">${escapeHtml(t.kind)}</span>
              ${t.vc_platform ? `<span class="badge badge-vc">${escapeHtml(t.vc_platform)}</span>` : ""}
              ${t.wup_archived ? `<span class="badge badge-muted" title="Encrypted WUP backup kept on ${escapeHtml(serverLabel())}">On ${escapeHtml(serverLabel())}</span>` : ""}
            </div>
            <div class="list-row-meta">
              <span class="mono">${formatTitleID(t.title_id)}</span>
              ${t.region ? `<span>${escapeHtml(t.region)}</span>` : ""}
              <span class="mono"><strong>${formatBytes(t.size_bytes)}</strong></span>
            </div>
          </div>
        </div>
        <div class="list-row-actions">
          <button type="button" class="btn btn-danger btn-xs" data-usb-uninstall-one="${t.title_id}">Uninstall</button>
        </div>
      </div>
    `;
  }).join("");
}

function openUninstallModal(primaryTitles) {
  const allInstalled = state.storage?.installed_titles || [];
  const primarySet = new Set(primaryTitles.map((t) => t.title_id));
  const baseLowers = new Set(primaryTitles.filter((t) => t.category === "game" && t.title_id.length === 16).map((t) => t.title_id.slice(8)));

  // Auto-detect matching Update & DLC on USB for any selected base games!
  const related = allInstalled.filter((t) =>
    !primarySet.has(t.title_id) &&
    t.title_id.length === 16 &&
    (t.category === "update" || t.category === "dlc") &&
    baseLowers.has(t.title_id.slice(8))
  );

  state.uninstallModal = { primary: primaryTitles, related };
  const combined = [...primaryTitles, ...related];
  const totalBytes = combined.reduce((acc, t) => acc + (t.size_bytes || 0), 0);

  $("uninstallSub").textContent = related.length > 0
    ? `Selected ${primaryTitles.length} title(s) plus ${related.length} matching Update/DLC on USB (frees ~${formatBytes(totalBytes)}):`
    : `Uninstall ${primaryTitles.length} title(s) from your Wii U USB HDD (frees ~${formatBytes(totalBytes)})?`;

  $("uninstallList").innerHTML = [
    ...primaryTitles.map((t) => `
      <label class="related-item">
        <input type="checkbox" class="uninstall-check" value="${t.title_id}" checked disabled>
        <div>
          <div class="title-name">${escapeHtml(t.name)} <span class="badge">${escapeHtml(t.kind)}</span></div>
          <div class="mono">${formatTitleID(t.title_id)} · ${formatBytes(t.size_bytes)}</div>
        </div>
      </label>
    `),
    ...related.map((r) => `
      <label class="related-item">
        <input type="checkbox" class="uninstall-check" value="${r.title_id}" checked>
        <div>
          <div class="title-name">${escapeHtml(r.name)} <span class="badge badge-warn">Matching ${escapeHtml(r.kind)}</span></div>
          <div class="mono">${formatTitleID(r.title_id)} · ${formatBytes(r.size_bytes)}</div>
        </div>
      </label>
    `),
  ].join("");

  $("uninstallBackdrop").classList.remove("is-hidden");
}

function closeUninstallModal() {
  $("uninstallBackdrop").classList.add("is-hidden");
}

function updateRegionPills() {
  document.querySelectorAll("#regionFilters .seg-btn").forEach((b) => {
    b.classList.toggle("is-active", b.dataset.region === state.region);
  });
}

function connectSSE() {
  const es = new EventSource("/api/events");
  es.addEventListener("state", (ev) => {
    try {
      state.live = JSON.parse(ev.data);
      renderLiveState();
    } catch {
      // Ignore malformed chunk
    }
  });
  es.onerror = () => {
    // EventSource auto-reconnects
  };
}

function bindEvents() {
  // Navigation tabs
  document.querySelectorAll(".nav-tab").forEach((b) => {
    b.addEventListener("click", () => {
      switchTab(b.dataset.tab);
      history.replaceState(null, "", `#${b.dataset.tab}`);
    });
  });

  // Search
  $("searchInput").addEventListener("input", (e) => {
    state.query = e.target.value;
    state.page = 1;
    clearTimeout(searchDebounce);
    searchDebounce = setTimeout(loadCatalog, 160);
  });

  // Keyboard shortcuts
  document.addEventListener("keydown", (e) => {
    if (e.key === "/" && document.activeElement.tagName !== "INPUT" && document.activeElement.tagName !== "TEXTAREA") {
      e.preventDefault();
      switchTab("catalog");
      $("searchInput").focus();
    } else if (e.key === "Escape") {
      closeSettingsDrawer();
      closeDetailDrawer();
      closeUninstallModal();
      $("filesBackdrop").classList.add("is-hidden");
      closeRelatedModal();
    }
  });

  // Region filter
  $("regionFilters").addEventListener("click", (e) => {
    const btn = e.target.closest(".seg-btn");
    if (!btn) return;
    state.region = btn.dataset.region;
    state.page = 1;
    updateRegionPills();
    loadCatalog();
  });

  // Category filter
  $("categoryBar").addEventListener("click", (e) => {
    const btn = e.target.closest(".cat-pill");
    if (!btn) return;
    state.category = btn.dataset.category;
    state.page = 1;
    document.querySelectorAll(".cat-pill").forEach((b) => b.classList.toggle("is-active", b === btn));
    loadCatalog();
  });

  // Multiplayer, VC, Hide Owned, Mobile Sort, Per-Page
  $("mpFilter").addEventListener("change", (e) => {
    state.multiplayer = e.target.value;
    state.page = 1;
    loadCatalog();
  });
  $("vcFilter").addEventListener("change", (e) => {
    state.vc = e.target.value;
    state.page = 1;
    loadCatalog();
  });
  $("hideOwnedToggle").addEventListener("change", (e) => {
    state.hideOwned = e.target.checked;
    state.page = 1;
    loadCatalog();
  });
  $("mobileSortSelect").addEventListener("change", (e) => {
    const [s, d] = e.target.value.split(":");
    state.sort = s || "name";
    state.dir = d || "asc";
    state.page = 1;
    loadCatalog();
  });
  $("pageSizeSelect").addEventListener("change", (e) => {
    state.limit = parseInt(e.target.value, 10) || 60;
    state.page = 1;
    loadCatalog();
  });

  // Desktop sortable column headers
  document.querySelectorAll(".sort-btn").forEach((btn) => {
    btn.addEventListener("click", () => {
      const col = btn.dataset.sort;
      if (state.sort === col) {
        state.dir = state.dir === "asc" ? "desc" : "asc";
      } else {
        state.sort = col;
        state.dir = col === "name" ? "asc" : "desc";
      }
      state.page = 1;
      loadCatalog();
    });
  });

  // Direct Pagination & Jump
  $("prevPageBtn").addEventListener("click", () => goToPage(state.page - 1));
  $("nextPageBtn").addEventListener("click", () => goToPage(state.page + 1));
  $("pageNumbers").addEventListener("click", (e) => {
    const btn = e.target.closest("[data-goto-page]");
    if (!btn) return;
    goToPage(parseInt(btn.dataset.gotoPage, 10));
  });
  $("pageJumpForm").addEventListener("submit", (e) => {
    e.preventDefault();
    const val = parseInt($("pageJumpInput").value, 10);
    if (!Number.isNaN(val) && val >= 1) {
      $("pageJumpInput").value = "";
      goToPage(val);
    }
  });

  // Select page checkbox
  $("selectPageCheckbox").addEventListener("change", (e) => {
    for (const item of state.catalog.items) {
      if (e.target.checked) state.selected.set(item.title_id, item);
      else state.selected.delete(item.title_id);
    }
    renderCatalog();
  });

  // Catalog table row actions
  $("catalogBody").addEventListener("click", (e) => {
    const el = e.target.closest("[data-action]");
    if (!el) return;
    const action = el.dataset.action;
    const tid = el.dataset.tid;
    if (action === "select") {
      const dto = state.catalog.items.find((x) => x.title_id === tid);
      if (el.checked && dto) state.selected.set(tid, dto);
      else state.selected.delete(tid);
      renderCatalog();
    } else if (action === "detail") {
      openDetailDrawer(tid);
    } else if (action === "size") {
      lookupSize(tid);
    } else if (action === "files") {
      openFilesDrawer(tid);
    } else if (action === "queue-one") {
      handleQueueSingle(tid);
    }
  });

  // Detail Drawer
  $("closeDetailBtn").addEventListener("click", closeDetailDrawer);
  $("detailBackdrop").addEventListener("click", (e) => {
    if (e.target === $("detailBackdrop")) closeDetailDrawer();
  });
  $("detailFilesBtn").addEventListener("click", () => {
    if (!state.detailTitle) return;
    const tid = state.detailTitle.title_id;
    closeDetailDrawer();
    openFilesDrawer(tid);
  });
  $("detailQueueBtn").addEventListener("click", () => {
    if (!state.detailTitle) return;
    const tid = state.detailTitle.title_id;
    closeDetailDrawer();
    handleQueueSingle(tid);
  });
  $("detailBody").addEventListener("click", async (e) => {
    const btn = e.target.closest("[data-detail-queue-rel]");
    if (!btn) return;
    await enqueueTitleIDs([btn.dataset.detailQueueRel], state.settings?.decrypt_also ?? false);
  });

  // Batch selection dock
  $("clearSelectionBtn").addEventListener("click", () => {
    state.selected.clear();
    renderCatalog();
  });
  $("queueSelectedBtn").addEventListener("click", async () => {
    const tids = Array.from(state.selected.keys());
    const dec = $("batchDecryptToggle").checked;
    await enqueueTitleIDs(tids, dec);
    state.selected.clear();
    renderCatalog();
  });

  // Related modal
  $("closeRelatedBtn").addEventListener("click", closeRelatedModal);
  $("queueBaseOnlyBtn").addEventListener("click", async () => {
    const { base } = state.relatedModal;
    const dec = $("relatedDecryptToggle").checked;
    closeRelatedModal();
    if (base) await enqueueTitleIDs([base.title_id], dec);
  });
  $("queueWithRelatedBtn").addEventListener("click", async () => {
    const { base } = state.relatedModal;
    const extras = Array.from(document.querySelectorAll(".related-check:checked")).map((c) => c.value);
    const dec = $("relatedDecryptToggle").checked;
    closeRelatedModal();
    if (base) await enqueueTitleIDs([base.title_id, ...extras], dec);
  });

  // Queue view actions
  $("pauseResumeBtn").addEventListener("click", async () => {
    try {
      await api(state.live.paused ? "/api/queue/resume" : "/api/queue/pause", { method: "POST" });
    } catch (err) {
      toast(err.message, "err");
    }
  });
  $("view-queue").addEventListener("click", async (e) => {
    const cancelBtn = e.target.closest("[data-q-cancel]");
    if (cancelBtn) {
      try {
        await api(`/api/queue/${cancelBtn.dataset.qCancel}`, { method: "DELETE" });
        toast("Removed from queue", "info");
      } catch (err) { toast(err.message, "err"); }
      return;
    }
    const retryBtn = e.target.closest("[data-q-retry]");
    if (retryBtn) {
      try {
        await api(`/api/queue/${retryBtn.dataset.qRetry}/retry`, { method: "POST" });
        toast("Re-queued download", "ok");
      } catch (err) { toast(err.message, "err"); }
    }
  });

  // Library & SD Staged Panel actions
  $("workerBanner").addEventListener("click", (e) => {
    if (e.target.closest("[data-jump-storage]")) {
      switchTab("storage");
      history.replaceState(null, "", "#storage");
    }
  });
  $("testFtpInlineBtn").addEventListener("click", () => runFTPProbe(false));
  $("openFtpSettingsBtn").addEventListener("click", openSettingsDrawer);

  // Storage Tab Actions
  $("scanStorageBtn").addEventListener("click", async () => {
    const btn = $("scanStorageBtn");
    btn.disabled = true;
    const prev = btn.textContent;
    btn.textContent = "Launching Scan on Wii U...";
    try {
      const res = await api("/api/storage/scan", { method: "POST" });
      toast(res.message || "Scanning Wii U storage...", "ok");
    } catch (err) {
      toast(err.message, "err");
    } finally {
      btn.disabled = false;
      btn.textContent = prev;
    }
  });

  $("historyRangeGroup").addEventListener("click", (e) => {
    const btn = e.target.closest(".seg-btn");
    if (!btn) return;
    state.storageDays = parseInt(btn.dataset.days, 10) || 0;
    document.querySelectorAll("#historyRangeGroup .seg-btn").forEach((b) => b.classList.toggle("is-active", b === btn));
    loadStorage();
  });

  $("usbSearchInput").addEventListener("input", (e) => {
    state.usbSearch = e.target.value;
    renderUSBInstalledList(state.storage?.installed_titles || []);
  });
  $("usbCatFilter").addEventListener("change", (e) => {
    state.usbCat = e.target.value;
    renderUSBInstalledList(state.storage?.installed_titles || []);
  });
  $("usbSortSelect").addEventListener("change", (e) => {
    state.usbSort = e.target.value;
    renderUSBInstalledList(state.storage?.installed_titles || []);
  });
  $("usbClearSelectBtn").addEventListener("click", () => {
    state.usbSelected.clear();
    renderUSBInstalledList(state.storage?.installed_titles || []);
  });
  $("usbBatchUninstallBtn").addEventListener("click", () => {
    const items = Array.from(state.usbSelected.values());
    if (items.length > 0) openUninstallModal(items);
  });

  $("usbInstalledList").addEventListener("click", (e) => {
    const chk = e.target.closest("[data-usb-select]");
    if (chk) {
      const tid = chk.dataset.usbSelect;
      const item = (state.storage?.installed_titles || []).find((t) => t.title_id === tid);
      if (chk.checked && item) state.usbSelected.set(tid, item);
      else state.usbSelected.delete(tid);
      renderUSBInstalledList(state.storage?.installed_titles || []);
      return;
    }
    const btn = e.target.closest("[data-usb-uninstall-one]");
    if (btn) {
      const tid = btn.dataset.usbUninstallOne;
      const item = (state.storage?.installed_titles || []).find((t) => t.title_id === tid);
      if (item) openUninstallModal([item]);
    }
  });

  $("closeUninstallBtn").addEventListener("click", closeUninstallModal);
  $("cancelUninstallBtn").addEventListener("click", closeUninstallModal);
  $("uninstallBackdrop").addEventListener("click", (e) => {
    if (e.target === $("uninstallBackdrop")) closeUninstallModal();
  });
  $("confirmUninstallBtn").addEventListener("click", async () => {
    const btn = $("confirmUninstallBtn");
    const allMap = new Map((state.storage?.installed_titles || []).map((t) => [t.title_id, t]));
    const checkedIds = Array.from(document.querySelectorAll(".uninstall-check:checked")).map((el) => el.value);
    const targets = checkedIds.map((id) => allMap.get(id)).filter(Boolean).map((t) => ({
      title_id: t.title_id,
      path: t.path,
      name: t.name,
    }));
    if (targets.length === 0) return;

    btn.disabled = true;
    btn.textContent = "Launching Uninstall...";
    try {
      const res = await api("/api/storage/uninstall", {
        method: "POST",
        body: JSON.stringify({
          titles: targets,
          trigger_label: targets.length === 1 ? `Uninstalled ${targets[0].name}` : `Uninstalled ${targets.length} titles`,
        }),
      });
      toast(res.message || "Uninstalling from Wii U USB...", "ok");
      state.usbSelected.clear();
      closeUninstallModal();
      renderUSBInstalledList(state.storage?.installed_titles || []);
    } catch (err) {
      toast(err.message, "err");
    } finally {
      btn.disabled = false;
      btn.textContent = "Uninstall from USB";
    }
  });

  // Storage Tab: SD Staging Actions (Install, Delete from SD, Clean Junk)
  $("storageSdActions").addEventListener("click", async (e) => {
    const cleanBtn = e.target.closest("[data-stor-clean-junk]");
    if (cleanBtn) {
      cleanBtn.disabled = true;
      try {
        const res = await api("/api/wiiu/clean-sd-junk", { method: "POST" });
        toast(res.message || "Cleaned macOS junk files", "ok");
        await loadStorage();
      } catch (err) { toast(err.message, "err"); }
      return;
    }
    const allBtn = e.target.closest("[data-stor-install-all]");
    if (allBtn) {
      allBtn.disabled = true;
      try {
        const res = await api("/api/wiiu/install-sd", { method: "POST", body: JSON.stringify({ all: true }) });
        toast(res.message || "Launched USB install", "ok");
      } catch (err) { toast(err.message, "err"); }
      finally { allBtn.disabled = false; }
    }
  });
  $("storageSdList").addEventListener("click", async (e) => {
    const instBtn = e.target.closest("[data-stor-sd-install]");
    if (instBtn) {
      const folder = instBtn.dataset.storSdInstall;
      instBtn.disabled = true;
      try {
        const res = await api("/api/wiiu/install-sd", { method: "POST", body: JSON.stringify({ folders: [folder] }) });
        toast(res.message || `Launched USB install for ${folder}`, "ok");
      } catch (err) { toast(err.message, "err"); }
      finally { instBtn.disabled = false; }
      return;
    }
    const delBtn = e.target.closest("[data-stor-sd-del]");
    if (delBtn) {
      state.confirmSdDeleteFolder = delBtn.dataset.storSdDel;
      renderStorageView();
      return;
    }
    if (e.target.closest("[data-stor-sd-del-cancel]")) {
      state.confirmSdDeleteFolder = null;
      renderStorageView();
      return;
    }
    const delConf = e.target.closest("[data-stor-sd-del-confirm]");
    if (delConf) {
      const folder = delConf.dataset.storSdDelConfirm;
      state.confirmSdDeleteFolder = null;
      delConf.disabled = true;
      delConf.textContent = "Deleting...";
      try {
        const res = await api("/api/storage/sd/delete", { method: "POST", body: JSON.stringify({ folder }) });
        toast(res.message || `Deleted ${folder} from SD`, "ok");
        await loadStorage();
      } catch (err) { toast(err.message, "err"); }
    }
  });

  // 1-Click Wii U Companion Banner Actions (Library & Storage tabs)
  ["companionSetupBannerLib", "companionSetupBannerStorage"].forEach((id) => {
    const el = $(id);
    if (!el) return;
    el.addEventListener("click", (e) => {
      const instBtn = e.target.closest("[data-oneclick-companion]");
      if (instBtn) {
        runOneClickCompanionInstall(instBtn, null);
        return;
      }
      if (e.target.closest("[data-open-setup-guide]")) {
        openSettingsDrawer();
        const details = document.querySelector(".setup-guide");
        if (details) {
          details.open = true;
          details.scrollIntoView({ behavior: "smooth", block: "center" });
        }
      }
    });
  });

  // Storage Tab: Server Archive Prune Actions
  $("storageServerActions").addEventListener("click", async (e) => {
    const pruneAll = e.target.closest("#pruneInstalledServerBtn");
    if (!pruneAll) return;
    if (pruneAll.dataset.armed !== "1") {
      pruneAll.dataset.armed = "1";
      pruneAll.className = "btn btn-danger btn-xs";
      pruneAll.textContent = "Tap Again to Confirm Pruning Installed WUPs";
      setTimeout(() => {
        if (pruneAll.isConnected && pruneAll.dataset.armed === "1") renderStorageView();
      }, 6000);
      return;
    }
    pruneAll.disabled = true;
    pruneAll.textContent = "Pruning...";
    try {
      const res = await api("/api/storage/server/prune", { method: "POST", body: JSON.stringify({ installed_only: true }) });
      toast(`Pruned ${res.pruned_count} archive(s) — freed ${formatBytes(res.reclaimed_bytes)} on ${serverLabel()}`, "ok");
      await loadStorage();
    } catch (err) { toast(err.message, "err"); }
  });
  $("storageServerList").addEventListener("click", async (e) => {
    const pBtn = e.target.closest("[data-server-prune]");
    if (pBtn) {
      state.confirmServerPruneId = Number(pBtn.dataset.serverPrune);
      renderStorageView();
      return;
    }
    if (e.target.closest("[data-server-prune-cancel]")) {
      state.confirmServerPruneId = null;
      renderStorageView();
      return;
    }
    const pConf = e.target.closest("[data-server-prune-confirm]");
    if (pConf) {
      const id = Number(pConf.dataset.serverPruneConfirm);
      state.confirmServerPruneId = null;
      try {
        const res = await api("/api/storage/server/prune", { method: "POST", body: JSON.stringify({ ids: [id], include_decrypted: false }) });
        toast(`Freed ${formatBytes(res.reclaimed_bytes)} on ${serverLabel()}`, "ok");
        await loadStorage();
      } catch (err) { toast(err.message, "err"); }
    }
  });

  $("sdStagedPanel").addEventListener("click", async (e) => {
    const cleanBtn = e.target.closest("[data-sd-clean-junk]");
    if (cleanBtn) {
      cleanBtn.disabled = true;
      cleanBtn.textContent = "Cleaning...";
      try {
        const res = await api("/api/wiiu/clean-sd-junk", { method: "POST" });
        toast(res.message || "Cleaned macOS junk files from SD card", "ok");
      } catch (err) { toast(err.message, "err"); }
      return;
    }
    const allBtn = e.target.closest("[data-sd-install-all]");
    if (allBtn) {
      allBtn.disabled = true;
      allBtn.textContent = "Launching...";
      try {
        const res = await api("/api/wiiu/install-sd", {
          method: "POST",
          body: JSON.stringify({ all: true }),
        });
        toast(res.message || "Launched USB install on Wii U", "ok");
      } catch (err) { toast(err.message, "err"); }
      finally { allBtn.disabled = false; }
      return;
    }
    const oneBtn = e.target.closest("[data-sd-install-folder]");
    if (oneBtn) {
      const folder = oneBtn.dataset.sdInstallFolder;
      oneBtn.disabled = true;
      oneBtn.textContent = "Launching...";
      try {
        const res = await api("/api/wiiu/install-sd", {
          method: "POST",
          body: JSON.stringify({ folders: [folder] }),
        });
        toast(res.message || `Launched USB install for ${folder}`, "ok");
      } catch (err) { toast(err.message, "err"); }
      finally {
        oneBtn.disabled = false;
        oneBtn.textContent = "Install to USB";
      }
    }
  });

  $("libraryList").addEventListener("click", async (e) => {
    const instBtn = e.target.closest("[data-lib-install]");
    if (instBtn) {
      instBtn.disabled = true;
      instBtn.textContent = "Launching...";
      try {
        const res = await api(`/api/library/${instBtn.dataset.libInstall}/install`, { method: "POST" });
        toast(res.message || "Launched USB install via wiiload", "ok");
      } catch (err) { toast(err.message, "err"); }
      finally {
        instBtn.disabled = false;
        instBtn.textContent = "Install to USB";
      }
      return;
    }
    const ftpBtn = e.target.closest("[data-lib-ftp]");
    if (ftpBtn) {
      try {
        await api(`/api/library/${ftpBtn.dataset.libFtp}/ftp`, { method: "POST" });
        toast(state.live?.worker?.sync_pull_active ? "Queued for Wii U HTTP sync" : "Queued for Wii U sync", "ok");
      } catch (err) { toast(err.message, "err"); }
      return;
    }
    const decBtn = e.target.closest("[data-lib-decrypt]");
    if (decBtn) {
      decBtn.disabled = true;
      decBtn.textContent = "Decrypting...";
      try {
        await api(`/api/library/${decBtn.dataset.libDecrypt}/decrypt`, { method: "POST" });
        toast("Decrypted copy ready for Cemu", "ok");
      } catch (err) { toast(err.message, "err"); }
      return;
    }
    const delBtn = e.target.closest("[data-lib-delete]");
    if (delBtn) {
      state.confirmDeleteId = Number(delBtn.dataset.libDelete);
      renderLiveState();
      return;
    }
    if (e.target.closest("[data-lib-delete-cancel]")) {
      state.confirmDeleteId = null;
      renderLiveState();
      return;
    }
    const delConfirm = e.target.closest("[data-lib-delete-confirm]");
    if (delConfirm) {
      state.confirmDeleteId = null;
      try {
        await api(`/api/library/${delConfirm.dataset.libDeleteConfirm}`, { method: "DELETE" });
        toast(`Deleted from ${serverLabel()} library`, "info");
      } catch (err) { toast(err.message, "err"); }
    }
  });

  // Push Notifications in Settings
  $("togglePushBtn").addEventListener("click", togglePushSubscription);
  $("testPushBtn").addEventListener("click", async () => {
    const btn = $("testPushBtn");
    btn.disabled = true;
    btn.textContent = "Sending...";
    try {
      const res = await api("/api/push/test", { method: "POST" });
      toast(res.message || "Test notification sent!", "ok");
    } catch (err) {
      toast(err.message, "err");
    } finally {
      btn.disabled = false;
      btn.textContent = "Send Test Notification";
    }
  });

  // Settings drawer
  $("openSettingsBtn").addEventListener("click", openSettingsDrawer);
  $("wiiuStatusBtn").addEventListener("click", openSettingsDrawer);
  $("closeSettingsBtn").addEventListener("click", closeSettingsDrawer);
  $("cancelSettingsBtn").addEventListener("click", closeSettingsDrawer);
  $("settingsBackdrop").addEventListener("click", (e) => {
    if (e.target === $("settingsBackdrop")) closeSettingsDrawer();
  });
  document.querySelectorAll(".preset-chip").forEach((chip) => {
    chip.addEventListener("click", () => {
      $("setFtpRemoteDir").value = chip.dataset.path;
    });
  });
  $("drawerTestFtpBtn").addEventListener("click", () => runFTPProbe(true));
  $("installWiiloadBtn").addEventListener("click", () => {
    runOneClickCompanionInstall($("installWiiloadBtn"), $("wiiloadResult"));
  });
  $("settingsForm").addEventListener("submit", async (e) => {
    e.preventDefault();
    try {
      state.settings = await api("/api/settings", {
        method: "PUT",
        body: JSON.stringify(readSettingsForm()),
      });
      toast("Settings saved — FTP worker synced automatically", "ok");
      closeSettingsDrawer();
    } catch (err) {
      toast(err.message, "err");
    }
  });
  $("refreshDbBtn").addEventListener("click", async () => {
    const btn = $("refreshDbBtn");
    btn.disabled = true;
    btn.textContent = "Refreshing...";
    try {
      const res = await api("/api/db/refresh", { method: "POST" });
      toast(`Title DB refreshed (${res.count.toLocaleString()} titles)`, "ok");
      await loadCatalog();
    } catch (err) {
      toast(err.message, "err");
    } finally {
      btn.disabled = false;
      btn.textContent = "Refresh from NUSspli DB";
    }
  });

  // Specific Files drawer
  $("closeFilesBtn").addEventListener("click", () => $("filesBackdrop").classList.add("is-hidden"));
  $("filesBackdrop").addEventListener("click", (e) => {
    if (e.target === $("filesBackdrop")) $("filesBackdrop").classList.add("is-hidden");
  });
  $("filesSearchInput").addEventListener("input", renderFilesList);
  $("filesList").addEventListener("change", (e) => {
    if (!e.target.classList.contains("file-check")) return;
    if (e.target.checked) state.filesModal.selected.add(e.target.value);
    else state.filesModal.selected.delete(e.target.value);
    renderFilesList();
  });
  $("filesSelectAllBtn").addEventListener("click", () => {
    const q = $("filesSearchInput").value.trim().toLowerCase();
    for (const f of state.filesModal.files) {
      if (!q || f.path.toLowerCase().includes(q)) state.filesModal.selected.add(f.path);
    }
    renderFilesList();
  });
  $("filesClearBtn").addEventListener("click", () => {
    state.filesModal.selected.clear();
    renderFilesList();
  });
  $("downloadFilesBtn").addEventListener("click", async () => {
    const btn = $("downloadFilesBtn");
    const paths = Array.from(state.filesModal.selected);
    const tid = state.filesModal.title.title_id;
    btn.disabled = true;
    btn.textContent = "Extracting...";
    try {
      const res = await api(`/api/titles/${tid}/files/download`, {
        method: "POST",
        body: JSON.stringify({ version: -1, paths }),
      });
      toast(`Extracted ${res.count} file${res.count === 1 ? "" : "s"} to ${serverLabel()}`, "ok");
      $("filesBackdrop").classList.add("is-hidden");
    } catch (err) {
      toast(err.message, "err");
    } finally {
      btn.disabled = false;
      btn.textContent = `Extract Selected to ${serverLabel()}`;
    }
  });
}

async function init() {
  bindEvents();
  applyHashRoute();
  initServiceWorker();
  await loadRuntimeConfig();
  await loadSettings();
  await loadCatalog();
  try {
    state.live = await api("/api/state");
    renderLiveState();
  } catch {
    // SSE will hydrate
  }
  connectSSE();
}

init();
