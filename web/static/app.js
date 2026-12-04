const state = {
  drives: [],
  stats: null,
  selectedDrive: null,
  currentPath: "",
  snapshots: [],
  searchTimer: null,
  scanJob: null,
  verifyJob: null,
  verifyTimer: null,
  verifyFormDrive: null,
  capacity: {},
  mix: {},
  due: {},
};

const $ = (selector) => document.querySelector(selector);
const $$ = (selector) => [...document.querySelectorAll(selector)];

// Spanish UI when the browser asks for it (web/static/es.js). The English
// text is the key, so a string missing from the dictionary stays English.
const ES = globalThis.navigator?.language?.toLowerCase().startsWith("es") ? globalThis.COLDSHELF_ES || {} : {};

function t(text, vars = {}) {
  const value = Object.hasOwn(ES, text) ? ES[text] : text;
  return value.replace(/\{(\w+)\}/g, (match, key) => (key in vars ? String(vars[key]) : match));
}

// plural picks the sentence for count; {n} is the formatted count.
function plural(count, one, many, vars = {}) {
  return t(count === 1 ? one : many, { n: formatCount(count), ...vars });
}

// translateStatic translates the text index.html ships with, once at load.
function translateStatic() {
  if (!Object.keys(ES).length) return;
  document.documentElement.lang = "es";
  document.title = t(document.title);
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    const text = node.nodeValue.trim();
    if (text && Object.hasOwn(ES, text)) node.nodeValue = node.nodeValue.replace(text, ES[text]);
  }
  ["placeholder", "aria-label", "title", "alt", "content"].forEach((name) => $$(`[${name}]`).forEach((element) => {
    const value = element.getAttribute(name);
    if (Object.hasOwn(ES, value)) element.setAttribute(name, ES[value]);
  }));
}

async function api(path, options = {}) {
  const response = await fetch(path, options);
  if (!response.ok) {
    let message = `${response.status} ${response.statusText}`;
    let payload = {};
    try {
      payload = await response.json();
      message = payload.error || message;
    } catch {}
    const error = new Error(message);
    error.payload = payload; // e.g. identity_refused on a verify refusal
    throw error;
  }
  return response.json();
}

function formatBytes(value = 0) {
  const units = ["B", "KB", "MB", "GB", "TB", "PB"];
  let amount = Number(value);
  let unit = 0;
  while (amount >= 1000 && unit < units.length - 1) { amount /= 1000; unit += 1; }
  return unit === 0 ? `${amount} ${units[unit]}` : `${amount.toFixed(amount >= 10 ? 1 : 2)} ${units[unit]}`;
}

function formatCount(value = 0) {
  return new Intl.NumberFormat(undefined, { notation: value >= 10000 ? "compact" : "standard", maximumFractionDigits: 1 }).format(value);
}

function formatDate(value) {
  if (!value || String(value).startsWith("0001-")) return "—";
  return new Intl.DateTimeFormat(undefined, { dateStyle: "medium" }).format(new Date(value));
}

const htmlEscapes = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };

// escapeHTML makes text safe in element content and in quoted attribute
// values: a name on a drive may contain any of these, quotes included.
function escapeHTML(value = "") {
  return String(value ?? "").replace(/[&<>"']/g, (char) => htmlEscapes[char]);
}

function showToast(message) {
  const toast = $("#toast");
  toast.textContent = message;
  toast.classList.add("visible");
  clearTimeout(showToast.timer);
  showToast.timer = setTimeout(() => toast.classList.remove("visible"), 3200);
}

function selectText(node) {
  const selection = window.getSelection();
  if (!selection || !node) return;
  const range = document.createRange();
  range.selectNodeContents(node);
  selection.removeAllRanges();
  selection.addRange(range);
}

async function copyPath(path, pathNode) {
  if (!navigator.clipboard?.writeText) {
    selectText(pathNode);
    showToast(t("Clipboard access is unavailable. Select the path and copy it manually."));
    return;
  }
  try {
    await navigator.clipboard.writeText(path);
    showToast(t("Path copied."));
  } catch {
    selectText(pathNode);
    showToast(t("Could not copy the path. It is selected for manual copying."));
  }
}

// File types: every extension falls in one of six groups, each with a fixed
// colour (styles.css --c-*). Extensions outside the lists count as Other.
const categories = [
  { key: "video", name: "Video", ext: "mp4 mov mkv avi m4v mts m2ts webm mxf wmv mpg mpeg 3gp braw r3d vob" },
  { key: "image", name: "Images", ext: "jpg jpeg png gif tif tiff heic heif webp bmp raw arw cr2 cr3 nef dng orf rw2 raf psd svg" },
  { key: "audio", name: "Audio", ext: "wav mp3 flac aac m4a ogg aiff aif opus wma mid" },
  { key: "data", name: "Data", ext: "csv json xml sql db sqlite parquet xlsx xls ods zip tar gz tgz 7z rar iso dmg bak img" },
  { key: "docs", name: "Documents", ext: "pdf doc docx odt rtf txt md pages ppt pptx odp key epub" },
  { key: "other", name: "Other", ext: "" },
].map((item) => ({ ...item, ext: item.ext.split(" ").filter(Boolean) }));
const categoryOf = Object.fromEntries(categories.flatMap((item) => item.ext.map((ext) => [ext, item.key])));

function fileCategory(extension = "") {
  return categoryOf[String(extension).toLowerCase()] || "other";
}

// categoryTotals folds extension stats into the six groups; whatever the
// stats left out (they are capped) is added to Other so the sum is total.
function categoryTotals(items, totalBytes = 0, totalFiles = 0) {
  const sums = Object.fromEntries(categories.map((item) => [item.key, { bytes: 0, files: 0, exts: [] }]));
  items.forEach((item) => {
    const sum = sums[fileCategory(item.extension)];
    sum.bytes += item.bytes;
    sum.files += item.count;
    if (item.extension) sum.exts.push(item.extension.toLowerCase());
  });
  const [bytes, files] = items.reduce(([b, f], item) => [b + item.bytes, f + item.count], [0, 0]);
  sums.other.bytes += Math.max(0, totalBytes - bytes);
  sums.other.files += Math.max(0, totalFiles - files);
  return sums;
}

function categoryDot(extension, kind = "file") {
  if (kind === "directory") return `<svg class="icon" aria-hidden="true"><use href="#i-dir"/></svg>`;
  const key = fileCategory(extension);
  return `<i class="dot" style="background:var(--c-${key})" title="${escapeHTML(t(categories.find((item) => item.key === key).name))}"></i>`;
}

function sharePercent(part, whole) {
  if (!whole || !part) return "0 %";
  const value = (part / whole) * 100;
  return `${value < 0.1 ? "<0.1" : value.toFixed(value < 10 ? 1 : 0)} %`;
}

// capacityView splits a drive into its file types, space outside the catalog
// and free space. Without a recorded capacity it shows only the catalog.
function capacityView(drive, sums, capacity) {
  const cataloged = categories.reduce((total, item) => total + sums[item.key].bytes, 0);
  const segments = categories.filter((item) => sums[item.key].bytes > 0)
    .map((item) => ({ key: item.key, label: t(item.name), bytes: sums[item.key].bytes }));
  if (!capacity) return { segments, total: cataloged, percent: null };
  const used = capacity.total_bytes - capacity.free_bytes;
  const outside = Math.max(0, used - cataloged);
  if (outside > 0) segments.push({ key: "rest", label: t("Not in the catalog"), bytes: outside });
  segments.push({ key: "free", label: t("Free"), bytes: capacity.free_bytes });
  return { segments, total: Math.max(capacity.total_bytes, cataloged), percent: Math.round((used / capacity.total_bytes) * 100), used, free: capacity.free_bytes, size: capacity.total_bytes };
}

function capacityBarHTML(view) {
  const describe = (segment) => `${segment.label} ${formatBytes(segment.bytes)}`;
  return `<span class="cap" role="img" aria-label="${escapeHTML(view.segments.map(describe).join(", "))}">${view.segments.map((segment) => `<i class="${segment.key === "free" ? "free" : ""}" style="flex-grow:${segment.bytes / (view.total || 1)};background:${segment.key === "free" ? "" : segment.key === "rest" ? "var(--rule)" : `var(--c-${segment.key})`}" data-tip="${escapeHTML(describe(segment))}"></i>`).join("")}</span>`;
}

function capacityText(view) {
  if (view.percent === null) return t("{bytes} cataloged · size unknown until the next scan or verify", { bytes: formatBytes(view.total) });
  return t("{used} of {size} · {free} free", { used: `<b>${formatBytes(view.used)}</b>`, size: formatBytes(view.size), free: formatBytes(view.free) });
}

function showView(name) {
  $$(".view").forEach((view) => view.classList.toggle("active", view.id === `view-${name}`));
  const section = { project: "projects", drive: "dashboard", search: "dashboard" }[name] || name;
  $$(".nav-item").forEach((button) => button.classList.toggle("active", button.dataset.view === section));
  if (name === "dashboard" && $("#global-search").value) { $("#global-search").value = ""; }
  if (name === "stats") loadStatistics();
  if (name === "duplicates") loadDuplicates();
  if (name === "projects") loadProjects();
  history.replaceState(null, "", `#${name}`);
}

async function loadLibrary() {
  try {
    const [drives, stats, capacities, due] = await Promise.all([
      api("/api/drives"), api("/api/stats"), api("/api/capacity"), api("/api/due?within=30").catch(() => ({ due: [] })),
    ]);
    const mixes = await Promise.all(drives.map((drive) => api(`/api/extensions?drive=${encodeURIComponent(drive.id)}&limit=100`).catch(() => [])));
    state.drives = drives;
    state.stats = stats;
    state.capacity = Object.fromEntries(capacities.map((item) => [item.drive_id, item]));
    state.mix = Object.fromEntries(drives.map((drive, index) => [drive.id, categoryTotals(mixes[index], drive.total_bytes, drive.file_count)]));
    state.due = Object.fromEntries(due.due.map((item) => [item.drive.id, item]));
    renderDrives(drives);
    renderFilters(drives);
    loadCare();
    if ($("#view-stats").classList.contains("active")) loadStatistics();
  } catch (error) {
    showToast(t("Could not load catalog: {error}", { error: error.message }));
  }
}

function driveState(drive) {
  const due = state.due?.[drive.id];
  if (!drive.latest_snapshot_id) return `<span class="warn"><svg class="icon" aria-hidden="true"><use href="#i-warn"/></svg>${t("Awaiting scan")}</span>`;
  if (due && dueUrgent(due)) return `<span class="warn"><svg class="icon" aria-hidden="true"><use href="#i-warn"/></svg>${escapeHTML(dueText(due).split(" · ")[0])}</span>`;
  return `<span><svg class="icon" aria-hidden="true"><use href="#i-ok"/></svg>${t("Verified")}</span>`;
}

function renderDrives(drives) {
  const grid = $("#drive-grid");
  $("#library-summary").textContent = drives.length ? `${formatBytes(state.stats.total_bytes)} · ${plural(state.stats.file_count, "{n} file", "{n} files")}` : "";
  if (!drives.length) {
    grid.innerHTML = `<li class="empty-card"><h3>${t("Your shelf is empty.")}</h3><p>${t("Plug in a drive, scan it once and unplug it. ColdShelf keeps the list of files, not the files.")}</p><button class="button primary" data-open-scan data-write>${t("Scan your first drive")}</button></li>`;
    grid.querySelector("[data-open-scan]").addEventListener("click", () => openScanDialog());
    $("#drive-legend").innerHTML = "";
    return;
  }
  grid.innerHTML = drives.map((drive) => {
    const view = capacityView(drive, state.mix[drive.id], state.capacity[drive.id]);
    const pct = view.percent === null ? `<span class="pct unknown" title="${escapeHTML(t("Size not recorded yet"))}">—</span>` : `<span class="pct${view.percent >= 90 ? " full" : ""}">${view.percent}<small>%</small></span>`;
    return `<li><button type="button" class="drive" data-drive-id="${escapeHTML(drive.id)}">
      <span class="who"><strong>${escapeHTML(drive.name)}</strong><small>${escapeHTML(drive.location || t("Location not recorded"))}</small></span>
      <span class="fill">${capacityBarHTML(view)}<small>${capacityText(view)}</small></span>
      <span class="state">${driveState(drive)}<small>${plural(drive.file_count, "{n} file", "{n} files")}</small></span>
      ${pct}</button></li>`;
  }).join("");
  const keys = new Set(drives.flatMap((drive) => capacityView(drive, state.mix[drive.id], state.capacity[drive.id]).segments.map((segment) => segment.key)));
  $("#drive-legend").innerHTML = [...categories.filter((item) => keys.has(item.key)).map((item) => `<li><i style="background:var(--c-${item.key})"></i>${t(item.name)}</li>`),
    keys.has("rest") ? `<li><i style="background:var(--rule)"></i>${t("Not in the catalog")}</li>` : "",
    keys.has("free") ? `<li><i class="free"></i>${t("Free")}</li>` : ""].join("");
  grid.querySelectorAll("[data-drive-id]").forEach((button) => button.addEventListener("click", () => openDrive(button.dataset.driveId)));
}

function renderFilters(drives) {
  const select = $("#search-drive");
  const chosen = select.value;
  select.innerHTML = `<option value="">${t("All drives")}</option>${drives.map((drive) => `<option value="${escapeHTML(drive.id)}">${escapeHTML(drive.name)}</option>`).join("")}`;
  select.value = drives.some((drive) => drive.id === chosen) ? chosen : "";
  const type = $("#search-type");
  if (type.options.length === 1) type.insertAdjacentHTML("beforeend", categories.map((item) => `<option value="${item.key}">${t(item.name)}</option>`).join(""));
}

// highlight marks the first match of query in text, escaping both.
function highlight(text, query) {
  const at = query ? text.toLowerCase().indexOf(query.toLowerCase()) : -1;
  if (at < 0) return escapeHTML(text);
  return `${escapeHTML(text.slice(0, at))}<mark>${escapeHTML(text.slice(at, at + query.length))}</mark>${escapeHTML(text.slice(at + query.length))}`;
}

let searchRequest = 0;
async function runSearch() {
  const query = $("#global-search").value.trim();
  const drive = $("#search-drive").value;
  const type = $("#search-type").value;
  const body = $("#search-results");
  if (!query) {
    if ($("#view-search").classList.contains("active")) showView("dashboard");
    return;
  }
  if (!$("#view-search").classList.contains("active")) showView("search");
  const request = ++searchRequest;
  try {
    let hits = await api(`/api/search?q=${encodeURIComponent(query)}&drive=${encodeURIComponent(drive)}&limit=${type ? 1000 : 200}`);
    if (request !== searchRequest) return;
    if (type) hits = hits.filter((hit) => hit.kind === "file" && fileCategory(hit.extension) === type).slice(0, 200);
    $("#search-summary").innerHTML = hits.length ? plural(hits.length, "{n} result for “{query}”", "{n} results for “{query}”", { n: `<b>${formatCount(hits.length)}</b>`, query: escapeHTML(query) })
      : t("Nothing matched “{query}”. Try fewer or shorter words.", { query: escapeHTML(query) });
    body.innerHTML = hits.map((hit, index) => `<tr>
      <td><span class="file-name">${categoryDot(hit.extension, hit.kind)}<span>${highlight(hit.name, query)}</span></span></td>
      <td><button class="text-button" data-result-drive="${escapeHTML(hit.drive_id)}" data-result-path="${escapeHTML(hit.path.split("/").slice(0, -1).join("/"))}">${escapeHTML(hit.drive_name)}</button>${hit.location ? `<span class="subtle"> · ${escapeHTML(hit.location)}</span>` : ""}
        <span class="path-content"><span class="path-text" title="${escapeHTML(hit.path)}">${escapeHTML(hit.path)}</span><button type="button" class="copy-path-button" data-copy-path-index="${index}"><svg class="icon" aria-hidden="true"><use href="#i-copy"/></svg>${t("Copy")}</button></span></td>
      <td class="num">${hit.kind === "file" ? formatBytes(hit.size) : "—"}</td><td>${formatDate(hit.modified_at)}</td>
    </tr>`).join("");
    body.querySelectorAll("[data-result-drive]").forEach((button) => button.addEventListener("click", () => openDrive(button.dataset.resultDrive, button.dataset.resultPath)));
    body.querySelectorAll("[data-copy-path-index]").forEach((button) => {
      const hit = hits[Number(button.dataset.copyPathIndex)];
      const pathNode = button.closest(".path-content").querySelector(".path-text");
      button.setAttribute("aria-label", t("Copy path: {path}", { path: hit.path }));
      button.addEventListener("click", () => copyPath(hit.path, pathNode));
    });
  } catch (error) {
    showToast(t("Search failed: {error}", { error: error.message }));
  }
}

// Statistics: file types across every drive, space over time, and what
// fills each drive.
async function loadStatistics() {
  const tiles = $("#type-tiles");
  try {
    const [items, stats] = await Promise.all([api("/api/extensions?limit=100"), api("/api/stats")]);
    const sums = categoryTotals(items, stats.total_bytes, stats.file_count);
    $("#stats-summary").textContent = `${formatBytes(stats.total_bytes)} · ${plural(stats.file_count, "{n} file", "{n} files")} · ${plural(stats.drive_count, "{n} drive", "{n} drives")}`;
    const largest = Math.max(...categories.map((item) => sums[item.key].bytes), 1);
    tiles.innerHTML = categories.map((item) => {
      const sum = sums[item.key];
      return `<article class="tile" style="--c:var(--c-${item.key})">
        <span class="tile-head"><svg class="icon" aria-hidden="true"><use href="#i-${item.key}"/></svg><h3>${t(item.name)}</h3></span>
        <span class="count">${plural(sum.files, "{n} file", "{n} files")}</span>
        <span class="size">${formatBytes(sum.bytes)}</span>
        <span class="share"><span class="track"><i style="width:${sum.bytes ? Math.max((sum.bytes / largest) * 100, 1.5) : 0}%"></i></span>${sharePercent(sum.bytes, stats.total_bytes)}</span>
        <small class="exts">${sum.exts.length ? escapeHTML(sum.exts.slice(0, 8).map((ext) => `.${ext}`).join(" ")) : "&nbsp;"}</small></article>`;
    }).join("");
  } catch (error) {
    tiles.innerHTML = `<div class="empty-card"><p>${escapeHTML(error.message)}</p></div>`;
  }
  loadSpaceChart();
  $("#drive-mix").innerHTML = state.drives.length ? state.drives.map((drive) => {
    const view = capacityView(drive, state.mix[drive.id], state.capacity[drive.id]);
    return `<div><button type="button" class="text-button who" data-mix-drive="${escapeHTML(drive.id)}">${escapeHTML(drive.name)}</button>${capacityBarHTML(view)}<span class="num">${view.percent === null ? formatBytes(view.total) : t("{n} % full", { n: view.percent })}</span></div>`;
  }).join("") : `<p class="subtle">${t("Scan a drive to see what fills it.")}</p>`;
  $$("[data-mix-drive]").forEach((button) => button.addEventListener("click", () => openDrive(button.dataset.mixDrive)));
}

// bucketLabel turns an API bucket start (2026-12-04, 2026-12 or 2026)
// into a short local label.
function bucketLabel(start) {
  const [year, month, day] = start.split("-").map(Number);
  if (day) return new Intl.DateTimeFormat(undefined, { day: "numeric", month: "short" }).format(new Date(year, month - 1, day));
  if (month) return new Intl.DateTimeFormat(undefined, { month: "short", year: "2-digit" }).format(new Date(year, month - 1, 1));
  return String(year);
}

let spaceRequest = 0;
async function loadSpaceChart() {
  const target = $("#space-chart");
  const period = $("#space-period").value;
  const request = ++spaceRequest;
  try {
    const buckets = await api(`/api/space-over-time?period=${encodeURIComponent(period)}`);
    if (request !== spaceRequest) return;
    drawSpaceChart(target, buckets, $("#space-period").selectedOptions[0].textContent);
  } catch (error) {
    target.innerHTML = `<div class="empty-card"><p>${escapeHTML(error.message)}</p></div>`;
  }
}

function drawSpaceChart(target, buckets, title) {
  if (!buckets.some((bucket) => bucket.files)) {
    target.innerHTML = `<div class="empty-card"><p>${t("No file was modified in this period.")}</p></div>`;
    return;
  }
  const w = 1200, h = 260, px = 64, top = 18, bottom = 34, plot = h - top - bottom;
  const max = Math.max(...buckets.map((bucket) => bucket.bytes), 1);
  const step = (w - 2 * px) / Math.max(buckets.length - 1, 1);
  const points = buckets.map((bucket, index) => [px + index * step, top + (1 - bucket.bytes / max) * plot]);
  let line = `M${points[0]}`;
  for (let i = 1; i < points.length; i += 1) {
    const [x0, y0] = points[i - 1], [x1, y1] = points[i], mid = (x0 + x1) / 2;
    line += ` C${mid},${y0} ${mid},${y1} ${x1},${y1}`;
  }
  const every = Math.ceil(buckets.length / 10);
  const grid = [0, 0.5, 1].map((f) => `<line class="grid" x1="${px}" x2="${w - px}" y1="${top + f * plot}" y2="${top + f * plot}"/><text class="lab" x="${px - 10}" y="${top + f * plot + 4}" text-anchor="end">${f === 1 ? "0" : escapeHTML(formatBytes(max * (1 - f)))}</text>`).join("");
  const labels = points.map(([x], i) => (i % every === 0 && (buckets.length - 1 - i >= every / 2 || i === buckets.length - 1)) || i === buckets.length - 1 ? `<text class="lab" x="${x}" y="${h - 10}" text-anchor="middle">${escapeHTML(bucketLabel(buckets[i].start))}</text>` : "").join("");
  target.innerHTML = `<svg viewBox="0 0 ${w} ${h}" role="img" aria-label="${escapeHTML(t("Space added, {period}", { period: title }))}">${grid}
    <path class="area" d="${line} L${points.at(-1)[0]},${h - bottom} L${points[0][0]},${h - bottom} Z"/><path class="line" d="${line}"/>
    <g class="hover"><line class="cross" y1="${top}" y2="${h - bottom}"/><circle class="marker" r="5"/></g>${labels}
    <rect class="hit" x="0" y="0" width="${w}" height="${h}"/></svg>`;
  const svg = target.firstElementChild;
  const cross = svg.querySelector(".cross");
  const marker = svg.querySelector(".marker");
  const tip = $("#tip");
  svg.addEventListener("pointermove", (event) => {
    const box = svg.getBoundingClientRect();
    const x = ((event.clientX - box.left) / box.width) * w;
    const i = Math.max(0, Math.min(buckets.length - 1, Math.round((x - px) / step)));
    cross.setAttribute("x1", points[i][0]); cross.setAttribute("x2", points[i][0]);
    marker.setAttribute("cx", points[i][0]); marker.setAttribute("cy", points[i][1]);
    svg.classList.add("hovering");
    const bucket = buckets[i];
    tip.innerHTML = `<b>${escapeHTML(bucketLabel(bucket.start))}</b> ${bucket.files ? `${escapeHTML(formatBytes(bucket.bytes))} · ${escapeHTML(plural(bucket.files, "{n} file", "{n} files"))}` : t("no changes")}`;
    tip.classList.add("visible");
    tip.style.left = `${Math.min(event.clientX + 14, innerWidth - tip.offsetWidth - 10)}px`;
    tip.style.top = `${event.clientY - tip.offsetHeight - 12}px`;
  });
  svg.addEventListener("pointerleave", () => { svg.classList.remove("hovering"); tip.classList.remove("visible"); });
}

// Bar segments explain themselves on hover through the shared tooltip.
function bindTips() {
  const tip = $("#tip");
  document.addEventListener("pointerover", (event) => {
    const segment = event.target.closest?.("[data-tip]");
    if (!segment) return;
    tip.textContent = segment.dataset.tip;
    tip.classList.add("visible");
  });
  document.addEventListener("pointermove", (event) => {
    if (!event.target.closest?.("[data-tip]")) return;
    tip.style.left = `${Math.min(event.clientX + 14, innerWidth - tip.offsetWidth - 10)}px`;
    tip.style.top = `${event.clientY - tip.offsetHeight - 12}px`;
  });
  document.addEventListener("pointerout", (event) => { if (event.target.closest?.("[data-tip]")) tip.classList.remove("visible"); });
}

// Light or dark: the system decides until the user picks one (theme.js).
function currentTheme() {
  return document.documentElement.dataset.theme || (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
}

function markTheme() {
  const theme = currentTheme();
  $$("[data-theme-set]").forEach((button) => button.setAttribute("aria-pressed", String(button.dataset.themeSet === theme)));
}

function setTheme(theme) {
  document.documentElement.dataset.theme = theme;
  try { localStorage.setItem("coldshelf-theme", theme); } catch {}
  markTheme();
}

async function openDrive(id, path = "") {
  const drive = state.drives.find((item) => item.id === id);
  if (!drive) return;
  state.selectedDrive = drive;
  state.currentPath = path;
  $("#drive-title").textContent = drive.name;
  $("#drive-meta").textContent = [drive.location, plural(drive.file_count, "{n} file", "{n} files"), drive.tags.join(" · ")].filter(Boolean).join(" · ");
  const view = capacityView(drive, state.mix[drive.id] || categoryTotals([], drive.total_bytes, drive.file_count), state.capacity[drive.id]);
  $("#drive-capacity").innerHTML = `${capacityBarHTML(view)}<span>${view.percent === null ? capacityText(view) : `${t("{n} % full", { n: view.percent })} · ${capacityText(view)}`}</span>`;
  $("#drive-location").textContent = drive.location || t("Not recorded");
  $("#drive-last-scan").textContent = formatDate(drive.last_scanned_at);
  $("#drive-catalog-id").textContent = drive.id;
  $("#drive-label").href = `/api/drives/${encodeURIComponent(id)}/label.svg`;
  $("#drive-find-link").href = `/api/drives/${encodeURIComponent(id)}/find`;
  $("#drive-find-qr").removeAttribute("src");
  toggleFind(false);
  $("#history-panel").classList.add("hidden");
  showView("drive");
  await Promise.all([loadEntries(path), loadSnapshots(), loadVerification(), loadIdentity(), loadHealth(), loadPolicy()]);
}

// The finder QR is only fetched when asked for, so browsing drives costs nothing.
function toggleFind(open) {
  $("#drive-find").hidden = !open;
  $("#drive-find-toggle").setAttribute("aria-expanded", String(open));
  if (open && !$("#drive-find-qr").getAttribute("src")) {
    $("#drive-find-qr").src = `/api/drives/${encodeURIComponent(state.selectedDrive.id)}/find.svg`;
  }
}

async function loadVerification() {
  const drive = state.selectedDrive;
  const status = $("#verify-status");
  const problems = $("#verify-problems");
  problems.hidden = true;
  problems.innerHTML = "";
  status.textContent = t("Loading…");
  try {
    const [[run], jobs] = await Promise.all([
      api(`/api/drives/${encodeURIComponent(drive.id)}/verifications?limit=1`), api("/api/jobs"),
    ]);
    if (state.selectedDrive !== drive) return;
    status.textContent = verificationSummary(run);
    showVerifyControls(drive, run, activeVerifyJob(jobs, drive.id));
    if (!run || !problemCount(run)) return;
    const report = await api(`/api/verifications/${encodeURIComponent(run.id)}/results?limit=500`);
    if (state.selectedDrive !== drive) return;
    problems.innerHTML = verifyProblemsHTML(report);
    problems.hidden = false;
  } catch (error) {
    status.textContent = t("Could not load verifications: {error}", { error: error.message });
  }
}

async function loadIdentity() {
  const drive = state.selectedDrive;
  const status = $("#identity-status");
  status.classList.remove("identity-conflict");
  status.textContent = t("Loading…");
  try {
    const report = await api(`/api/drives/${encodeURIComponent(drive.id)}/identity`);
    if (state.selectedDrive !== drive) return;
    status.textContent = identitySummary(report);
    status.classList.toggle("identity-conflict", report.conflicts > 0);
  } catch (error) {
    status.textContent = t("Could not load identity: {error}", { error: error.message });
  }
}

// One line: the strongest recorded identities, and any volume identity
// another drive also recorded (a clone), which never decides. A disk
// identity shared by partitions of one disk is not a conflict.
function identitySummary(report) {
  const strong = report.stored.filter((item) => item.strong);
  if (!strong.length) return t("Not recorded yet · a scan or verify of the drive's mount point records it");
  const parts = strong.slice(0, 2).map((item) => `${t(item.kind.replace("_", " "))} ${item.value}`);
  if (strong.length > 2) parts.push(t("{n} more", { n: strong.length - 2 }));
  const shared = report.stored.filter((item) => item.conflict);
  if (shared.length) {
    const names = [...new Set(shared.flatMap((item) => item.shared_with.map((other) => other.name)))];
    parts.push(t("Conflict: {n} shared with {names}, not used to identify", { n: shared.length, names: names.join(", ") }));
  }
  return parts.join(" · ");
}

// Policies, due drives and copies (read-only; edited with "coldshelf policy").
const siteNames = { onsite: "On-site", offsite: "Off-site", remote: "Remote" };
const mediaNames = { hdd: "HDD", ssd: "SSD", lto: "LTO tape", optical: "Optical disc", nas: "NAS", cloud: "Cloud", other: "Other media" };
const cadenceNames = { drive: "set for this drive", aged: "drive over 5 years old", default: "default", smart: "SMART warnings", invalid_purchase_date: "purchase date unreadable, treated as old" };

function policySummary(schedule) {
  const policy = schedule.policy;
  const parts = [t(siteNames[policy.site] || policy.site), t(mediaNames[policy.media_type] || policy.media_type)];
  if (policy.retired_at) return [...parts, t("Retired {date}, no longer counts as a copy", { date: formatDate(policy.retired_at) })].join(" · ");
  parts.push(t("Verify every {days} days ({source})", { days: schedule.cadence_days, source: t(cadenceNames[schedule.cadence_source] || schedule.cadence_source) }));
  if (policy.purchased_on) parts.push(t("Bought {date}", { date: policy.purchased_on }));
  if (schedule.reasons.includes("clock_skew")) parts.push(t("Last verification dated {date}, in the future: verify again", { date: formatDate(schedule.last_verified_at) }));
  else parts.push(schedule.due_at ? t(schedule.reasons.includes("overdue") ? "Overdue since {date}" : "Next due {date}", { date: formatDate(schedule.due_at) }) : t("Never verified completely"));
  return parts.join(" · ");
}

// Why a drive is due, most urgent reason first.
function dueText(item) {
  const text = {
    problems: () => plural(item.last_complete_problems, "{n} problem file found", "{n} problem files found"),
    failed: () => t("Last run failed"),
    unfinished: () => item.latest_run.status === "running" ? t("Verification still marked running") : t("Last run {status}, resume it", { status: t(item.latest_run.status) }),
    clock_skew: () => t("Last verification dated in the future"),
    never_verified: () => t("Never verified"),
    overdue: () => t("Overdue since {date}", { date: formatDate(item.due_at) }),
    due_soon: () => t("Due {date}", { date: formatDate(item.due_at) }),
  };
  return Object.keys(text).filter((reason) => item.reasons.includes(reason)).map((reason) => text[reason]()).join(" · ");
}

function dueUrgent(item) {
  return ["problems", "failed", "overdue", "never_verified", "unfinished", "clock_skew"].some((reason) => item.reasons.includes(reason));
}

// Label/value rows for the copies panel; alarm marks data at risk.
function copiesRows(report) {
  const amount = (totals) => `${plural(totals.files, "{n} file", "{n} files")} · ${formatBytes(totals.bytes)}`;
  if (!report.hashed.contents && !report.unknown.files) return [];
  const rows = [
    { label: t("One copy only"), value: amount(report.single_copy), alarm: report.single_copy.contents > 0 },
  ];
  // No valid copy has no valid file locations, so count its contents instead.
  if (report.no_valid_copy.contents) rows.push({ label: t("No valid copy"), value: amount({ files: report.no_valid_copy.contents, bytes: report.no_valid_copy.bytes }), alarm: true });
  rows.push({ label: t("Under {n} verified copies", { n: report.min_copies }), value: amount(report.under_min_verified_copies), alarm: report.under_min_verified_copies.contents > 0 });
  rows.push({ label: t("3-2-1 met"), value: t("{met} of {total} contents", { met: formatCount(report.three_two_one.met.contents), total: formatCount(report.hashed.contents) }), alarm: false });
  rows.push({ label: t("Unknown, no SHA-256"), value: amount(report.unknown), alarm: report.unknown.files > 0 });
  report.shared_disks.forEach((group) => rows.push({ label: t("Same disk, one copy"), value: group.drives.map((drive) => drive.name).join(", "), alarm: false }));
  report.per_drive.filter((drive) => drive.only_here.contents > 0)
    .sort((a, b) => b.only_here.bytes - a.only_here.bytes).slice(0, 3)
    .forEach((drive) => rows.push({ label: t("Only on {name}", { name: drive.drive.name }), value: amount(drive.only_here), alarm: true, driveId: drive.drive.id }));
  return rows;
}

function copiesSummary(report) {
  const fleet = `${plural(report.drives, "{n} drive", "{n} drives")} · ${t("{n} verified", { n: report.verified_drives })} · ${t("{n} off-site", { n: report.offsite_drives })}`;
  return report.min_copies === 2 ? fleet : `${fleet} · ${t("need {n}", { n: report.min_copies })}`;
}

async function loadCare() {
  const [due, copies] = [$("#due-list"), $("#copies-list")];
  try {
    const report = await api("/api/due?within=30");
    $("#due-summary").textContent = report.due.length ? `${plural(report.due.length, "{n} drive", "{n} drives")} · ${t("next 30 days")}` : t("Next 30 days");
    due.innerHTML = report.due.length ? report.due.map((item) => `<li${dueUrgent(item) ? ' class="urgent"' : ""}><button type="button" class="text-button" data-due-drive="${escapeHTML(item.drive.id)}">${escapeHTML(item.drive.name)}</button><span>${escapeHTML(dueText(item))}</span></li>`).join("")
      : `<li class="care-empty">${t("Nothing to connect this month.")}</li>`;
    due.querySelectorAll("[data-due-drive]").forEach((button) => button.addEventListener("click", () => openDrive(button.dataset.dueDrive)));
  } catch (error) {
    $("#due-summary").textContent = "";
    due.innerHTML = `<li class="care-empty">${escapeHTML(error.message)}</li>`;
  }
  try {
    const report = await api("/api/redundancy?limit=0");
    const rows = copiesRows(report);
    $("#copies-summary").textContent = copiesSummary(report);
    copies.innerHTML = rows.length ? rows.map((row) => `<div${row.alarm ? ' class="alarm"' : ""}><dt>${row.driveId ? `<button type="button" class="text-button" data-copies-drive="${escapeHTML(row.driveId)}">${escapeHTML(row.label)}</button>` : escapeHTML(row.label)}</dt><dd>${escapeHTML(row.value)}</dd></div>`).join("")
      : `<div class="care-empty"><dt>${t("Nothing to count yet.")}</dt><dd>${t("Scan with Full SHA-256 to count copies.")}</dd></div>`;
    copies.querySelectorAll("[data-copies-drive]").forEach((button) => button.addEventListener("click", () => openDrive(button.dataset.copiesDrive)));
  } catch (error) {
    $("#copies-summary").textContent = "";
    copies.innerHTML = `<div class="care-empty"><dt>${escapeHTML(error.message)}</dt></div>`;
  }
}

async function loadPolicy() {
  const drive = state.selectedDrive;
  const status = $("#policy-status");
  status.classList.remove("alarm");
  try {
    const schedule = await api(`/api/drives/${encodeURIComponent(drive.id)}/policy`);
    if (state.selectedDrive !== drive) return;
    status.textContent = policySummary(schedule);
    status.classList.toggle("alarm", dueUrgent(schedule));
  } catch (error) {
    status.textContent = t("Could not load policy: {error}", { error: error.message });
  }
}

// The latest SMART report and the last few drive events (scans,
// verifications, SMART reads), both read-only.
async function loadHealth() {
  const drive = state.selectedDrive;
  const smart = $("#smart-status");
  const events = $("#events-status");
  smart.classList.remove("smart-warning");
  smart.textContent = events.textContent = t("Loading…");
  try {
    const [reports, recent] = await Promise.all([
      api(`/api/drives/${encodeURIComponent(drive.id)}/smart?limit=50`),
      api(`/api/drives/${encodeURIComponent(drive.id)}/events?limit=4`),
    ]);
    if (state.selectedDrive !== drive) return;
    smart.textContent = smartSummary(reports);
    smart.classList.toggle("smart-warning", Boolean(reports.find((report) => report.available)?.warnings.length));
    events.textContent = eventsSummary(recent);
  } catch (error) {
    smart.textContent = events.textContent = t("Could not load drive health: {error}", { error: error.message });
  }
}

// SMART is shown as an indicator only: a clean report never reads as proof.
// reports are newest first; the latest one with data is summarized, so a
// later read through a connection without SMART never hides its warnings.
function smartSummary(reports) {
  const [latest] = reports;
  if (!latest) return t("Never read · coldshelf smart DRIVE --device /dev/sdX stores a report");
  const data = reports.find((report) => report.available);
  const unavailable = t("{date} not available through this connection; try --type sat", { date: formatDate(latest.captured_at) });
  if (!data) return t("Latest read {what}", { what: unavailable });
  const parts = [formatDate(data.captured_at)];
  if (data.warnings.length) parts.push(...data.warnings);
  else {
    parts.push(t("no warnings"));
    if (data.power_on_hours != null) parts.push(t("{n} h on", { n: formatCount(data.power_on_hours) }));
    if (data.temperature_c != null) parts.push(`${data.temperature_c} °C`);
    parts.push(t("an indicator, not a guarantee"));
  }
  if (data !== latest) parts.push(t("latest read {what}", { what: unavailable }));
  return parts.join(" · ");
}

// One event per line, newest first.
function eventsSummary(events) {
  if (!events.length) return t("None recorded yet");
  // One short line per event; the SMART line above already carries the full text.
  const clip = (text) => (text.length > 110 ? `${text.slice(0, 109).trimEnd()}…` : text);
  return events.map((event) => `${formatDate(event.at)} · ${clip(event.summary || event.kind)}`).join("\n");
}

function problemCount(run) {
  return run.files_corrupt + run.files_modified + run.files_missing + run.files_unreadable;
}

function verificationSummary(run) {
  if (!run) return t("Never verified");
  const problems = problemCount(run);
  return [
    formatDate(run.completed_at || run.updated_at), t(run.status), t("{n} OK", { n: formatCount(run.files_ok) }),
    plural(problems, "{n} problem", "{n} problems"), t("{n} unhashed", { n: formatCount(run.files_unhashed) }),
  ].join(" · ");
}

function problemDetail(item) {
  if (item.message) return item.message;
  if (item.outcome === "corrupt") return t("Content changed; size and date did not.");
  if (item.outcome !== "modified") return "";
  if (item.actual_size !== undefined && item.actual_size !== item.expected_size) return t("Size {from} → {to}", { from: formatBytes(item.expected_size), to: formatBytes(item.actual_size) });
  return t("Content and modification time changed.");
}

function verifyProblemsHTML(report) {
  const rows = report.results.map((item) => {
    const detail = problemDetail(item);
    const outcome = ["corrupt", "modified", "missing", "unreadable"].includes(item.outcome) ? item.outcome : "unknown";
    return `<div class="diff-item" data-outcome="${outcome}"><strong>${escapeHTML(t(item.outcome))}</strong><span>${escapeHTML(item.path)}${detail ? `<small class="subtle">${escapeHTML(detail)}</small>` : ""}</span></div>`;
  });
  if (report.results.length < report.total) rows.push(`<p class="subtle">${t("Showing {shown} of {total} problem files.", { shown: report.results.length, total: report.total })}</p>`);
  return rows.join("");
}

const finishedJobStatuses = ["complete", "failed", "interrupted"];

// Matches catalog.VerifyStaleAfter: a running run whose heartbeat is within
// this window (either way: the server and this page share the clock) belongs
// to a live process, here a CLI verify, since this server has no job for it.
const verifyStaleMs = 5 * 60 * 1000;

// verifyFormMode is "new", "resume" (interrupted, or running but abandoned)
// or "busy" (another process is verifying the drive right now).
function verifyFormMode(run, now = Date.now()) {
  if (!run || (run.status !== "interrupted" && run.status !== "running")) return "new";
  if (run.status === "running" && Math.abs(now - new Date(run.updated_at).getTime()) <= verifyStaleMs) return "busy";
  return "resume";
}

function activeVerifyJob(jobs, driveId) {
  return jobs.find((job) => job.kind === "verify" && job.drive_id === driveId && !finishedJobStatuses.includes(job.status)) || null;
}

// verifyProgressView counts what earlier invocations of a resumed run
// already committed, and measures the bar in bytes when the reference has
// hashed bytes. percent is null while the totals are unknown.
function verifyProgressView(job) {
  const progress = job.verify || {};
  const files = (progress.prior_files || 0) + (progress.files || 0);
  const bytes = (progress.prior_bytes || 0) + (progress.bytes || 0);
  let label = t(job.status === "queued" ? "Starting…" : "Reading the drive…");
  if (progress.path) label = t("Checking {path}", { path: progress.path });
  if (job.cancel_requested) label = t("Stopping after the current read…");
  if (!progress.total_files) return { label, count: t("{files} files · {bytes}", { files: formatCount(files), bytes: formatBytes(bytes) }), percent: null };
  const ratio = progress.total_bytes > 0 ? bytes / progress.total_bytes : files / progress.total_files;
  return {
    label,
    count: t("{files} of {total} files · {bytes} of {totalBytes}", { files: formatCount(files), total: formatCount(progress.total_files), bytes: formatBytes(bytes), totalBytes: formatBytes(progress.total_bytes) }),
    percent: Math.floor(Math.min(1, ratio) * 100),
  };
}

function verifyJobMessage(job) {
  if (job.status === "complete") return t("Verification complete.");
  if (job.status === "interrupted" && job.cancel_requested && !/could not be released/.test(job.error || "")) return t("Verification stopped. Resume it whenever the drive is mounted.");
  return t("Verification {status}: {error}", { status: t(job.status), error: job.error });
}

// showVerifyMessage also withdraws the identity override: it is offered only
// right after an identity refusal, never left behind by a later message.
function showVerifyMessage(text = "") {
  const message = $("#verify-message");
  message.textContent = text;
  message.hidden = !text;
  $("#verify-force").hidden = true;
}

function isIdentityRefusal(error) {
  return Boolean(error?.payload?.identity_refused);
}

function showVerifyControls(drive, run, job) {
  clearTimeout(state.verifyTimer);
  state.verifyJob = job ? job.id : null;
  $("#verify-form").hidden = Boolean(job);
  $("#verify-progress").hidden = !job;
  showVerifyMessage();
  if (job) {
    renderVerifyProgress(job);
    state.verifyTimer = setTimeout(() => pollVerifyJob(job.id, drive), 700);
    return;
  }
  const mode = verifyFormMode(run);
  if (mode === "busy") {
    // Nothing here could start: show who holds the drive and look again soon.
    $("#verify-form").hidden = true;
    showVerifyMessage(t("Another verify holds this drive: a command-line verify, or one that stopped while the catalog was locked (freed 5 minutes after its last heartbeat). This view checks again every 15 seconds."));
    state.verifyTimer = setTimeout(() => { if (state.selectedDrive === drive) loadVerification(); }, 15000);
    return;
  }
  const mount = $("#verify-mount");
  if (state.verifyFormDrive !== drive.id || !mount.value) mount.value = run?.mount_path || drive.source_path || "";
  state.verifyFormDrive = drive.id;
  const resumable = mode === "resume";
  $("#verify-start").textContent = t(resumable ? "Resume verification" : "Verify drive");
  $("#verify-start").dataset.resume = String(resumable);
  $("#verify-restart").hidden = !resumable;
}

function renderVerifyProgress(job) {
  const view = verifyProgressView(job);
  $("#verify-progress-label").textContent = view.label;
  $("#verify-progress-count").textContent = view.count;
  const track = $("#verify-progress-track");
  track.classList.toggle("determinate", view.percent !== null);
  if (view.percent === null) track.removeAttribute("aria-valuenow");
  else track.setAttribute("aria-valuenow", String(view.percent));
  $("#verify-progress-bar").style.width = view.percent === null ? "" : `${view.percent}%`;
  const cancel = $("#verify-cancel");
  cancel.disabled = Boolean(job.cancel_requested);
  cancel.textContent = t(job.cancel_requested ? "Stopping…" : "Stop");
}

async function startVerification(resume, forceIdentity = false) {
  const drive = state.selectedDrive;
  const mount = $("#verify-mount");
  if (!mount.value.trim()) { mount.reportValidity(); return; }
  const buttons = [$("#verify-start"), $("#verify-restart"), $("#verify-force")];
  buttons.forEach((button) => { button.disabled = true; });
  showVerifyMessage();
  try {
    const job = await api(`/api/drives/${encodeURIComponent(drive.id)}/verifications`, {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ mount_path: mount.value.trim(), resume, force_identity: forceIdentity }),
    });
    if (state.selectedDrive === drive) showVerifyControls(drive, null, job);
  } catch (error) {
    if (state.selectedDrive !== drive) return;
    showVerifyMessage(t("Verification did not start: {error}", { error: error.message }));
    if (isIdentityRefusal(error)) {
      const force = $("#verify-force");
      force.dataset.resume = String(resume);
      force.hidden = false;
    }
  } finally {
    buttons.forEach((button) => { button.disabled = false; });
  }
}

async function pollVerifyJob(id, drive) {
  if (state.selectedDrive !== drive || state.verifyJob !== id) return;
  try {
    const job = await api(`/api/jobs/${encodeURIComponent(id)}`);
    if (state.selectedDrive !== drive || state.verifyJob !== id) return;
    if (!finishedJobStatuses.includes(job.status)) {
      renderVerifyProgress(job);
      state.verifyTimer = setTimeout(() => pollVerifyJob(id, drive), 700);
      return;
    }
    state.verifyJob = null;
    showToast(verifyJobMessage(job));
    await Promise.all([loadVerification(), loadHealth(), loadPolicy()]);
    if (job.status !== "complete" && !job.cancel_requested && state.selectedDrive === drive) showVerifyMessage(verifyJobMessage(job));
  } catch (error) { showToast(t("Lost verification status: {error}", { error: error.message })); }
}

async function cancelJob(id) {
  try {
    return await api(`/api/jobs/${encodeURIComponent(id)}/cancel`, { method: "POST" });
  } catch (error) {
    showToast(t("Could not stop the job: {error}", { error: error.message }));
    return null;
  }
}

async function cancelVerification() {
  if (!state.verifyJob) return;
  const job = await cancelJob(state.verifyJob);
  if (job && state.verifyJob === job.id) renderVerifyProgress(job);
}

async function loadEntries(path = "") {
  const drive = state.selectedDrive;
  if (!drive) return;
  state.currentPath = path;
  renderBreadcrumbs(path);
  const body = $("#entry-results");
  try {
    const entries = await api(`/api/drives/${encodeURIComponent(drive.id)}/entries?path=${encodeURIComponent(path)}&limit=1000`);
    body.innerHTML = entries.length ? entries.map((entry) => `<tr class="${entry.kind === "directory" ? "clickable" : ""}" ${entry.kind === "directory" ? `data-entry-path="${escapeHTML(entry.path)}" tabindex="0"` : ""}>
      <td><span class="file-name">${categoryDot(entry.extension, entry.kind)}<span>${escapeHTML(entry.name)}</span></span></td>
      <td class="num">${entry.kind === "file" ? formatBytes(entry.size) : "—"}</td><td>${formatDate(entry.modified_at)}</td><td class="hash-cell" title="${escapeHTML(entry.hash)}">${escapeHTML(entry.hash || "—")}</td>
    </tr>`).join("") : `<tr class="empty-row"><td colspan="4">${t("This folder is empty in the selected snapshot.")}</td></tr>`;
    body.querySelectorAll("[data-entry-path]").forEach((row) => {
      row.addEventListener("click", () => loadEntries(row.dataset.entryPath));
      row.addEventListener("keydown", (event) => { if (event.key === "Enter") loadEntries(row.dataset.entryPath); });
    });
  } catch (error) {
    body.innerHTML = `<tr class="empty-row"><td colspan="4">${escapeHTML(error.message)}</td></tr>`;
  }
}

function renderBreadcrumbs(current) {
  const parts = current ? current.split("/") : [];
  const crumbs = [{ label: state.selectedDrive.name, path: "" }];
  parts.forEach((part, index) => crumbs.push({ label: part, path: parts.slice(0, index + 1).join("/") }));
  $("#breadcrumbs").hidden = !parts.length;
  $("#breadcrumbs").innerHTML = crumbs.map((crumb, index) => `${index ? "<span>/</span>" : ""}<button data-crumb-path="${escapeHTML(crumb.path)}">${escapeHTML(crumb.label)}</button>`).join("");
  $$("#breadcrumbs button").forEach((button) => button.addEventListener("click", () => loadEntries(button.dataset.crumbPath)));
}

async function loadSnapshots() {
  if (!state.selectedDrive) return;
  try { state.snapshots = await api(`/api/drives/${encodeURIComponent(state.selectedDrive.id)}/snapshots`); }
  catch { state.snapshots = []; }
}

async function toggleHistory() {
  const panel = $("#history-panel");
  panel.classList.toggle("hidden");
  if (panel.classList.contains("hidden")) return;
  const complete = state.snapshots.filter((snapshot) => snapshot.status === "complete");
  panel.innerHTML = `<div class="panel-heading"><h2>${t("Snapshot history")}</h2>${complete.length >= 2 ? `<button id="compare-latest" class="button">${t("Compare latest two")}</button>` : ""}</div>
    <div class="snapshot-list">${state.snapshots.map((snapshot) => `<div class="snapshot-row"><code>#${snapshot.id}</code><div><strong>${formatDate(snapshot.completed_at || snapshot.started_at)}</strong><div class="subtle">${plural(snapshot.file_count, "{n} file", "{n} files")} · ${formatBytes(snapshot.total_bytes)} · ${snapshot.error_count > 0 ? `<button type="button" class="text-button" data-snapshot-errors="${snapshot.id}" aria-expanded="false" aria-controls="snapshot-errors-${snapshot.id}">${readErrorsLabel(snapshot.error_count)}</button>` : readErrorsLabel(0)}</div></div><span class="status-chip">${t(snapshot.status)}</span>${snapshot.error_count > 0 ? `<div id="snapshot-errors-${snapshot.id}" class="diff-list snapshot-errors" hidden></div>` : ""}</div>`).join("") || `<p class="subtle">${t("No snapshots yet.")}</p>`}</div><div id="diff-results" class="diff-list"></div>`;
  if (complete.length >= 2) $("#compare-latest").addEventListener("click", () => compareSnapshots(complete[1].id, complete[0].id));
  panel.querySelectorAll("[data-snapshot-errors]").forEach((button) => button.addEventListener("click", () => toggleSnapshotErrors(button)));
}

function readErrorsLabel(count) {
  return plural(count, "{n} read error", "{n} read errors");
}

async function toggleSnapshotErrors(button) {
  const target = document.getElementById(button.getAttribute("aria-controls"));
  const open = button.getAttribute("aria-expanded") !== "true";
  button.setAttribute("aria-expanded", String(open));
  target.hidden = !open;
  if (!open || target.dataset.loaded) return;
  target.innerHTML = `<p class="subtle">${t("Loading read errors…")}</p>`;
  try {
    const report = await api(`/api/snapshots/${encodeURIComponent(button.dataset.snapshotErrors)}/errors?limit=200`);
    target.innerHTML = scanErrorsHTML(report);
    target.dataset.loaded = "true";
  } catch (error) { target.innerHTML = `<p class="subtle">${escapeHTML(error.message)}</p>`; }
}

function scanErrorsHTML(report) {
  const rows = report.errors.map((item) => `<div class="diff-item"><strong>${escapeHTML(item.op)}</strong><span>${escapeHTML(item.path || t("(drive root)"))}<small class="subtle">${escapeHTML(item.message)}</small></span></div>`);
  if (report.errors.length < report.stored) rows.push(`<p class="subtle">${escapeHTML(t("Showing {shown} of {total}. Run \"coldshelf errors\" with --snapshot {id} to list all.", { shown: report.errors.length, total: report.stored, id: report.snapshot_id }))}</p>`);
  const unstored = report.error_count - report.stored;
  if (unstored > 0) rows.push(`<p class="subtle">${t("{what} counted without a stored path.", { what: readErrorsLabel(unstored) })}</p>`);
  return rows.join("");
}

async function compareSnapshots(from, to) {
  const target = $("#diff-results");
  target.innerHTML = `<p class="subtle">${t("Comparing snapshots…")}</p>`;
  try {
    const items = await api(`/api/drives/${encodeURIComponent(state.selectedDrive.id)}/diff?from=${from}&to=${to}&limit=1000`);
    target.innerHTML = items.length ? items.map((item) => `<div class="diff-item"><strong>${t(item.change)}</strong><span>${escapeHTML(item.path)}</span></div>`).join("") : `<p class="subtle">${t("No file-level changes between these snapshots.")}</p>`;
  } catch (error) { target.innerHTML = `<p class="subtle">${escapeHTML(error.message)}</p>`; }
}

// Exact duplicates, biggest saving first: each group is one content (same
// full SHA-256) and every place it is stored.
function duplicateSummary(groups) {
  const copies = groups.reduce((sum, group) => sum + group.files.length, 0);
  const repeated = groups.reduce((sum, group) => sum + group.size * (group.files.length - 1), 0);
  return { groups: groups.length, copies, repeated };
}

function duplicatesHTML(groups, drives = []) {
  if (!groups.length) return `<div class="empty-card"><h3>${t("No exact duplicates yet.")}</h3><p>${t("Choose “Full SHA-256” during a scan to prove which files are byte-for-byte identical.")}</p></div>`;
  const where = Object.fromEntries(drives.map((drive) => [drive.id, drive.location]));
  const sorted = [...groups].sort((a, b) => b.size * (b.files.length - 1) - a.size * (a.files.length - 1));
  const summary = duplicateSummary(groups);
  const head = `<div class="dup-summary">
    <div><span>${t("Repeated contents")}</span><strong>${formatCount(summary.groups)}</strong></div>
    <div><span>${t("Files involved")}</span><strong>${formatCount(summary.copies)}</strong></div>
    <div><span>${t("Space taken by the extra copies")}</span><strong>${formatBytes(summary.repeated)}</strong></div></div>`;
  return head + sorted.map((group, groupIndex) => {
    const first = group.files[0].path;
    const name = first.split("/").at(-1);
    const extension = name.includes(".") ? name.split(".").at(-1) : "";
    const sameDrive = new Set(group.files.map((file) => file.drive_id)).size < group.files.length;
    return `<article class="dup">
      <div class="dup-head">${categoryDot(extension)}<h2>${escapeHTML(name)}</h2>
        <span class="saving"><b>${formatBytes(group.size * (group.files.length - 1))}</b><small>${t("in extra copies")}</small></span></div>
      <p class="dup-meta">${t("{size} each · {n} copies", { size: formatBytes(group.size), n: group.files.length })}${sameDrive ? ` · <span class="warn">${t("some on the same drive")}</span>` : ""} · <span class="mono" title="${escapeHTML(group.hash)}">${escapeHTML(group.hash.replace(/^sha256:/, "").slice(0, 12))}…</span></p>
      <ol class="dup-copies">${group.files.map((file, index) => `<li><span class="n">${index + 1}</span>
        <span class="where"><strong>${escapeHTML(file.drive_name)}</strong><small>${escapeHTML(where[file.drive_id] || t("Location not recorded"))}</small></span>
        <span class="path-content"><span class="path-text" title="${escapeHTML(file.path)}">${escapeHTML(file.path)}</span><button type="button" class="copy-path-button" data-dup-copy="${groupIndex}:${index}"><svg class="icon" aria-hidden="true"><use href="#i-copy"/></svg>${t("Copy")}</button></span>
        <button type="button" class="button" data-dup-open="${groupIndex}:${index}">${t("Open folder")}</button></li>`).join("")}</ol></article>`;
  }).join("");
}

async function loadDuplicates() {
  const target = $("#duplicate-list");
  target.innerHTML = `<div class="empty-card"><p>${t("Checking full SHA-256 fingerprints…")}</p></div>`;
  try {
    const groups = await api("/api/duplicates?limit=100");
    const sorted = [...groups].sort((a, b) => b.size * (b.files.length - 1) - a.size * (a.files.length - 1));
    $("#duplicates-summary").textContent = groups.length >= 100 ? t("the 100 largest groups") : "";
    target.innerHTML = duplicatesHTML(sorted, state.drives);
    const fileAt = (key) => { const [g, f] = key.split(":").map(Number); return sorted[g].files[f]; };
    target.querySelectorAll("[data-dup-open]").forEach((button) => button.addEventListener("click", () => {
      const file = fileAt(button.dataset.dupOpen);
      openDrive(file.drive_id, file.path.split("/").slice(0, -1).join("/"));
    }));
    target.querySelectorAll("[data-dup-copy]").forEach((button) => {
      const file = fileAt(button.dataset.dupCopy);
      button.setAttribute("aria-label", t("Copy path: {path}", { path: file.path }));
      button.addEventListener("click", () => copyPath(file.path, button.closest(".path-content").querySelector(".path-text")));
    });
  } catch (error) { target.innerHTML = `<div class="empty-card"><p>${escapeHTML(error.message)}</p></div>`; }
}

function openScanDialog(drive = null) {
  const dialog = $("#scan-dialog");
  $("#scan-form").reset();
  $("#scan-drive-id").value = drive?.id || "";
  $("#scan-name").value = drive?.name || "";
  $("#scan-location").value = drive?.location || "";
  $("#scan-path").value = drive?.source_path || "";
  $("#scan-name").disabled = Boolean(drive);
  // A scan still running in the background keeps its progress and Stop.
  $("#scan-progress").classList.toggle("hidden", !state.scanJob);
  $("#start-scan").disabled = Boolean(state.scanJob);
  dialog.showModal();
  if (!state.scanJob) adoptRunningScan();
}

function activeScanJob(jobs) {
  return jobs.find((job) => job.kind === "scan" && !finishedJobStatuses.includes(job.status)) || null;
}

// adoptRunningScan picks up a scan this server is still running (after a
// page reload, say), so its progress and Stop are back in the dialog.
async function adoptRunningScan() {
  let job;
  try { job = activeScanJob(await api("/api/jobs")); } catch { return; } // the dialog works without it
  if (!job || state.scanJob) return;
  setScanJob(job.id);
  $("#scan-progress").classList.remove("hidden");
  $("#start-scan").disabled = true;
  pollJob(job.id);
}

function setScanJob(id) {
  state.scanJob = id;
  $("#cancel-scan").textContent = t(id ? "Stop scan" : "Cancel");
}

async function stopScanOrClose() {
  if (!state.scanJob) {
    $("#scan-dialog").close();
    return;
  }
  if (await cancelJob(state.scanJob)) $("#scan-progress-label").textContent = t("Stopping the scan…");
}

async function submitScan(event) {
  event.preventDefault();
  const payload = {
    drive_id: $("#scan-drive-id").value,
    path: $("#scan-path").value,
    name: $("#scan-name").value,
    location: $("#scan-location").value,
    tags: $("#scan-tags").value.split(",").map((tag) => tag.trim()).filter(Boolean),
    hash_mode: $("#scan-hash").value,
  };
  $("#start-scan").disabled = true;
  $("#scan-progress").classList.remove("hidden");
  try {
    const job = await api("/api/scans", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(payload) });
    setScanJob(job.id);
    pollJob(job.id);
  } catch (error) {
    $("#start-scan").disabled = false;
    $("#scan-progress").classList.add("hidden");
    showToast(t("Scan could not start: {error}", { error: error.message }));
  }
}

async function pollJob(id) {
  try {
    const job = await api(`/api/jobs/${encodeURIComponent(id)}`);
    $("#scan-progress-label").textContent = job.cancel_requested ? t("Stopping the scan…") : job.progress.current_path || t("Reading the drive…");
    $("#scan-progress-count").textContent = t("{files} files · {bytes}", { files: formatCount(job.progress.files), bytes: formatBytes(job.progress.bytes) });
    if (finishedJobStatuses.includes(job.status)) setScanJob(null);
    if (job.status === "complete") {
      $("#scan-dialog").close();
      showToast(t("Scan complete: {n} files cataloged.", { n: formatCount(job.progress.files) }));
      await loadLibrary();
      const drive = state.drives.find((item) => item.id === job.drive_id);
      if (drive) openDrive(drive.id);
      return;
    }
    if (job.status === "failed" || job.status === "interrupted") {
      $("#start-scan").disabled = false;
      $("#scan-progress").classList.add("hidden");
      showToast(job.status === "interrupted"
        ? t("Scan stopped. What it read is kept: continue it with coldshelf scan --resume. The drive keeps its last complete snapshot.")
        : t("Scan failed: {error}", { error: job.error }));
      return;
    }
    setTimeout(() => pollJob(id), 500);
  } catch (error) { showToast(t("Lost scan status: {error}", { error: error.message })); }
}

// Projects: read-only views of `coldshelf project` data (edits stay in the CLI).
// Copy buckets: rust steps below the project minimum (the risk), a sequential
// ink ramp at or above it (more copies = darker); the legend names each one.
const copyTones = { below: ["#a5452a", "#c2593a", "#d36a47", "#d36a47"], met: ["#7f8d7e", "#7f8d7e", "#55645a", "#172019"] };
let projectRequest = 0;

function rootLabel(root) {
  return `${root.drive.name}:/${root.path}`;
}

function projectDates(project) {
  if (project.started_on && project.ended_on) return t("{from} to {to}", { from: project.started_on, to: project.ended_on });
  if (project.started_on) return t("since {date}", { date: project.started_on });
  if (project.ended_on) return t("until {date}", { date: project.ended_on });
  return "";
}

function projectMeta(project) {
  return [project.description, projectDates(project), project.tags.join(" · ")].filter(Boolean).join(" · ");
}

function projectListHTML(projects) {
  if (!projects.length) {
    return `<div class="empty-card"><h3>${t("No projects yet.")}</h3><p>${t("Create one in a terminal with <code>coldshelf project create NAME</code>, then add folders with <code>coldshelf project add-root NAME DRIVE PATH</code>.")}</p></div>`;
  }
  const rows = projects.map((project) => {
    const roots = project.roots.slice(0, 3).map((root) => `<span>${escapeHTML(rootLabel(root))}</span>`);
    if (project.roots.length > 3) roots.push(`<span class="subtle">${t("{n} more", { n: project.roots.length - 3 })}</span>`);
    return `<tr><td><button type="button" class="text-button project-open" data-project-id="${escapeHTML(project.id)}">${escapeHTML(project.name)}</button></td>
      <td class="project-roots">${roots.length ? roots.join("") : `<span class="subtle">${t("No folders yet")}</span>`}</td>
      <td>${escapeHTML(project.tags.join(", ")) || "—"}</td><td>${escapeHTML(projectDates(project)) || "—"}</td></tr>`;
  });
  return `<div class="table-wrap"><table><thead><tr><th>${t("Project")}</th><th>${t("Folders")}</th><th>${t("Tags")}</th><th>${t("Dates")}</th></tr></thead><tbody>${rows.join("")}</tbody></table></div>`;
}

function copyBuckets(copies, minCopies) {
  const labels = ["No valid copy", "1 copy", "2 copies", "3+ copies"];
  const totalBytes = copies.by_copies.reduce((sum, bucket) => sum + bucket.bytes, 0);
  const total = totalBytes || copies.contents || 1;
  return copies.by_copies.map((bucket, index) => ({
    label: t(labels[index]), contents: bucket.contents, files: bucket.files, bytes: bucket.bytes,
    share: ((totalBytes ? bucket.bytes : bucket.contents) / total) * 100,
    below: index < minCopies, tone: (index < minCopies ? copyTones.below : copyTones.met)[index],
  })).filter((bucket) => bucket.contents > 0);
}

function projectVerdict(report) {
  const copies = report.copies;
  if (!report.roots.length) return { alarm: false, text: t("This project has no folders yet.") };
  if (!copies.contents) return { alarm: true, text: t("No file under these folders has a full SHA-256, so no copy can be proven yet.") };
  const parts = [];
  const empty = report.root_reports.filter((root) => !root.scanned || !root.total.files).length;
  if (empty) parts.push(plural(empty, "{n} folder not scanned or matching no file", "{n} folders not scanned or matching no file"));
  if (copies.under_min_copies.contents) parts.push(t("{under} of {total} distinct files have fewer than {min} copies", { under: formatCount(copies.under_min_copies.contents), total: formatCount(copies.contents), min: report.min_copies }));
  if (report.damaged) parts.push(plural(report.damaged, "{n} damaged file", "{n} damaged files"));
  const alarm = parts.length > 0;
  if (report.unhashed.files) parts.push(t("{n} without a SHA-256 cannot be verified", { n: formatCount(report.unhashed.files) }));
  if (!parts.length) return { alarm: false, text: t("Every file has at least {min} copies on distinct drives.", { min: report.min_copies }) };
  return { alarm, text: parts.join(" · ") };
}

function integritySummary(item) {
  if (!item.scanned) return t("Not scanned yet");
  const parts = [item.last_verify ? verificationSummary(item.last_verify) : t("Never verified")];
  if (item.last_verify && !item.current) parts.push(t("against an older snapshot"));
  if (item.retired) parts.push(t("retired, its copies do not count"));
  return parts.join(" · ");
}

function projectDetailHTML(report) {
  const verdict = projectVerdict(report);
  const copies = report.copies;
  const under = copies.under_min_copies;
  const buckets = copyBuckets(copies, report.min_copies);
  const html = [`<p class="project-verdict${verdict.alarm ? " alarm" : ""}">${escapeHTML(verdict.text)}</p>`];
  if (report.roots.length) {
    html.push(`<div class="drive-info-strip project-strip">
      <div><span>${t("Files")}</span><strong>${formatCount(report.total.files)} · ${formatBytes(report.total.bytes)}</strong></div>
      <div><span>${t("Fewest copies")}</span><strong>${copies.lowest_copies ?? "—"}</strong></div>
      <div><span>${t("Below {n} copies", { n: report.min_copies })}</span><strong>${t("{n} distinct · {bytes}", { n: formatCount(under.contents), bytes: formatBytes(under.bytes) })}</strong></div>
      <div><span>${t("Damaged · unhashed")}</span><strong>${formatCount(report.damaged)} · ${formatCount(report.unhashed.files)}</strong></div>
    </div>`);
  }
  if (buckets.length) {
    const describe = (bucket) => `${bucket.label}: ${plural(bucket.contents, "{n} distinct file", "{n} distinct files")}, ${formatBytes(bucket.bytes)}`;
    html.push(`<section class="project-section"><h2>${t("Copies per file")}</h2>
      <div class="copy-bar" role="img" aria-label="${escapeHTML(buckets.map(describe).join("; "))}">${buckets.map((bucket) => `<span style="flex-grow:${bucket.share};--tone:${bucket.tone}" title="${escapeHTML(describe(bucket))}"></span>`).join("")}</div>
      <ul class="copy-legend">${buckets.map((bucket) => `<li><i style="--tone:${bucket.tone}"></i><strong>${bucket.label}</strong><span>${formatCount(bucket.contents)} · ${formatBytes(bucket.bytes)}${bucket.below ? ` · ${t("below minimum")}` : ""}</span></li>`).join("")}</ul>
      <p class="subtle">${t("Valid copies on distinct drives anywhere in the catalog. Retired drives and files a verification found damaged do not count.")}</p></section>`);
  }
  const roots = report.root_reports.map((root) => `<tr><td>${escapeHTML(t(root.role))}</td><td class="path-cell"><span class="path-text" title="${escapeHTML(rootLabel(root))}">${escapeHTML(rootLabel(root))}</span></td>
    ${root.scanned ? `<td>${formatCount(root.total.files)}</td><td>${formatBytes(root.total.bytes)}</td><td>${formatCount(root.unhashed.files)}</td><td>${formatCount(root.damaged)}</td>` : `<td colspan="4" class="subtle">${t("Drive not scanned yet")}</td>`}</tr>`);
  html.push(`<section class="project-section"><h2>${t("Folders")}</h2><div class="table-wrap"><table><thead><tr><th>${t("Role")}</th><th>${t("Folder")}</th><th>${t("Files")}</th><th>${t("Size")}</th><th>${t("Unhashed")}</th><th>${t("Damaged")}</th></tr></thead>
    <tbody>${roots.join("") || `<tr class="empty-row"><td colspan="6">${t("No folders yet. Add one with <code>coldshelf project add-root</code>.")}</td></tr>`}</tbody></table></div></section>`);
  if (report.drives.length) {
    html.push(`<section class="project-section"><h2>${t("Integrity")}</h2><div class="verify-summary project-integrity">${report.drives.map((item) => `<p><button type="button" class="text-button" data-project-drive="${escapeHTML(item.drive.id)}">${escapeHTML(item.drive.name)}</button><span>${escapeHTML(integritySummary(item))}</span></p>`).join("")}</div></section>`);
  }
  if (under.contents) {
    const rows = copies.under.map((item) => `<div class="diff-item"><strong>${plural(item.copies, "{n} copy", "{n} copies")}</strong><span>${escapeHTML(rootLabel(item))}<small class="subtle">${formatBytes(item.size)}</small></span></div>`);
    if (copies.under.length < under.contents) rows.push(`<p class="subtle">${t("Showing the {shown} largest of {total}.", { shown: copies.under.length, total: formatCount(under.contents) })}</p>`);
    html.push(`<section class="project-section"><h2>${t("Fewer than {n} copies", { n: report.min_copies })}</h2><div class="diff-list">${rows.join("")}</div></section>`);
  }
  if (report.damaged) {
    const rows = report.problems.map((item) => {
      const outcome = ["corrupt", "modified", "missing", "unreadable"].includes(item.outcome) ? item.outcome : "unknown";
      return `<div class="diff-item" data-outcome="${outcome}"><strong>${t(outcome)}</strong><span>${escapeHTML(rootLabel(item))}</span></div>`;
    });
    if (report.problems.length < report.damaged) rows.push(`<p class="subtle">${t("Showing {shown} of {total}.", { shown: report.problems.length, total: formatCount(report.damaged) })}</p>`);
    html.push(`<section class="project-section"><h2>${t("Damaged files")}</h2><div class="diff-list verify-problems">${rows.join("")}</div></section>`);
  }
  return html.join("");
}

async function loadProjects() {
  const target = $("#project-list");
  try {
    const projects = await api("/api/projects");
    target.innerHTML = projectListHTML(projects);
    target.querySelectorAll("[data-project-id]").forEach((button) => button.addEventListener("click", () => openProject(button.dataset.projectId)));
  } catch (error) {
    target.innerHTML = `<div class="empty-card"><p>${escapeHTML(error.message)}</p></div>`;
  }
}

async function openProject(id) {
  const request = ++projectRequest;
  const target = $("#project-detail");
  $("#project-title").textContent = t("Loading…");
  $("#project-meta").textContent = "";
  target.innerHTML = "";
  showView("project");
  try {
    const report = await api(`/api/projects/${encodeURIComponent(id)}?limit=200`);
    if (request !== projectRequest) return;
    $("#project-title").textContent = report.name;
    $("#project-meta").textContent = projectMeta(report);
    target.innerHTML = projectDetailHTML(report);
    target.querySelectorAll("[data-project-drive]").forEach((button) => button.addEventListener("click", () => openDrive(button.dataset.projectDrive)));
  } catch (error) {
    if (request !== projectRequest) return;
    $("#project-title").textContent = t("Project");
    target.innerHTML = `<div class="empty-card"><p>${escapeHTML(error.message)}</p></div>`;
  }
}

// LAN mode (docs/LAN.md): show how this browser reached the catalog, offer
// sign-out for a session, and hide write controls on a read-only connection.
async function loadAccess() {
  try {
    const { lan } = await api("/api/health");
    if (!lan) return;
    if (lan.remote) {
      $("#access-title").textContent = t("Shared on your network");
      $("#access-note").textContent = t(lan.read_only ? "LAN · read-only" : "LAN · changes allowed");
    } else {
      $("#access-title").textContent = t("This machine");
      $("#access-note").textContent = t("LAN mode on · local access");
    }
    $("#signout-form").hidden = !lan.session;
    document.body.classList.toggle("read-only", Boolean(lan.read_only));
  } catch {}
}

function bindEvents() {
  $$("[data-view]").forEach((button) => button.addEventListener("click", () => showView(button.dataset.view)));
  $("#scan-button").addEventListener("click", () => openScanDialog());
  // fetch, not a plain form post: the page's no-referrer policy would make
  // the browser send "Origin: null", which the server refuses.
  $("#signout-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    try { await fetch("/logout", { method: "POST" }); } catch {}
    location.assign("/login");
  });
  $("#refresh-library").addEventListener("click", loadLibrary);
  $("#space-period").addEventListener("change", loadSpaceChart);
  $$("[data-theme-set]").forEach((button) => button.addEventListener("click", () => setTheme(button.dataset.themeSet)));
  bindTips();
  $("#export-json").addEventListener("click", () => { location.href = "/api/export?format=json"; });
  $("#export-csv").addEventListener("click", () => { location.href = "/api/export?format=csv"; });
  $("#show-history").addEventListener("click", toggleHistory);
  $("#rescan-drive").addEventListener("click", () => openScanDialog(state.selectedDrive));
  $("#drive-find-toggle").addEventListener("click", () => toggleFind($("#drive-find").hidden));
  $("#close-scan").addEventListener("click", () => $("#scan-dialog").close());
  $("#cancel-scan").addEventListener("click", stopScanOrClose);
  $("#scan-form").addEventListener("submit", submitScan);
  $("#verify-form").addEventListener("submit", (event) => {
    event.preventDefault();
    startVerification($("#verify-start").dataset.resume === "true");
  });
  $("#verify-restart").addEventListener("click", () => startVerification(false));
  $("#verify-force").addEventListener("click", () => startVerification($("#verify-force").dataset.resume === "true", true));
  // The override applies only to the mount that was refused.
  $("#verify-mount").addEventListener("input", () => { $("#verify-force").hidden = true; });
  $("#verify-cancel").addEventListener("click", cancelVerification);

  const queueSearch = () => {
    clearTimeout(state.searchTimer);
    state.searchTimer = setTimeout(runSearch, 140);
  };
  $("#global-search").addEventListener("input", queueSearch);
  $("#search-drive").addEventListener("change", queueSearch);
  $("#search-type").addEventListener("change", queueSearch);
  document.addEventListener("keydown", (event) => {
    if (event.key === "/" && !["INPUT", "TEXTAREA", "SELECT"].includes(document.activeElement.tagName)) {
      event.preventDefault();
      $("#global-search").focus();
    }
  });
}

bindEvents();
translateStatic();
loadAccess();
markTheme();
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", markTheme);
loadLibrary();
const initialView = location.hash.slice(1);
if (["dashboard", "stats", "duplicates", "projects"].includes(initialView)) showView(initialView);
else showView("dashboard");
