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

function fileIcon(kind, extension = "") {
  if (kind === "directory") return "▰";
  const known = { jpg: "◉", jpeg: "◉", png: "◉", gif: "◉", mp4: "▶", mov: "▶", mkv: "▶", pdf: "P", zip: "Z", txt: "T", md: "M" };
  return known[extension] || "·";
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

function showView(name) {
  $$(".view").forEach((view) => view.classList.toggle("active", view.id === `view-${name}`));
  const section = name === "project" ? "projects" : name;
  $$(".nav-item").forEach((button) => button.classList.toggle("active", button.dataset.view === section));
  if (name === "search") setTimeout(() => $("#search-stage-input").focus(), 60);
  if (name === "duplicates") loadDuplicates();
  if (name === "projects") loadProjects();
  history.replaceState(null, "", `#${name}`);
}

async function loadLibrary() {
  try {
    const [drives, stats, extensions] = await Promise.all([
      api("/api/drives"), api("/api/stats"), api("/api/extensions"),
    ]);
    state.drives = drives;
    state.stats = stats;
    renderStats(stats);
    renderDrives(drives);
    renderDriveNav(drives);
    renderExtensions(extensions);
    loadCare();
  } catch (error) {
    showToast(t("Could not load catalog: {error}", { error: error.message }));
  }
}

function renderStats(stats) {
  $("#metric-drives").textContent = formatCount(stats.drive_count);
  $("#metric-files").textContent = formatCount(stats.file_count);
  $("#metric-bytes").textContent = formatBytes(stats.total_bytes);
  $("#metric-snapshots").textContent = formatCount(stats.snapshot_count);
  $("#drive-count-badge").textContent = stats.drive_count;
}

function renderDrives(drives) {
  const grid = $("#drive-grid");
  if (!drives.length) {
    grid.innerHTML = `<div class="empty-card"><h3>${t("Your shelf is empty.")}</h3><p>${t("Connect one external drive, scan it once, then unplug it. ColdShelf keeps the searchable map—not your files.")}</p><button class="button primary" data-open-scan>${t("Scan your first drive")}</button></div>`;
    grid.querySelector("[data-open-scan]").addEventListener("click", () => openScanDialog());
    return;
  }
  const colors = ["#759db0", "#d36a47", "#9dbf35", "#8d7fb9"];
  grid.innerHTML = drives.map((drive, index) => `
    <article class="drive-card" data-drive-id="${escapeHTML(drive.id)}" tabindex="0" role="button" style="--card-color:${colors[index % colors.length]}">
      <div class="drive-card-top"><span class="status-chip">${t(drive.latest_snapshot_id ? "Catalog ready" : "Awaiting scan")}</span><span class="drive-chip">${escapeHTML(drive.id.replace("drv_", "#"))}</span></div>
      <h3>${escapeHTML(drive.name)}</h3>
      <div class="location">${escapeHTML(drive.location || t("Location not recorded"))}</div>
      <div class="drive-card-stats"><div><span>${t("Files")}</span><strong>${formatCount(drive.file_count)}</strong></div><div><span>${t("Size")}</span><strong>${formatBytes(drive.total_bytes)}</strong></div><div><span>${t("Scanned")}</span><strong>${formatDate(drive.last_scanned_at)}</strong></div></div>
    </article>`).join("");
  grid.querySelectorAll(".drive-card").forEach((card) => {
    const open = () => openDrive(card.dataset.driveId);
    card.addEventListener("click", open);
    card.addEventListener("keydown", (event) => { if (event.key === "Enter" || event.key === " ") open(); });
  });
}

function renderDriveNav(drives) {
  const nav = $("#drive-nav");
  nav.innerHTML = drives.map((drive) => `<button data-drive-id="${escapeHTML(drive.id)}"><span class="drive-dot"></span><span>${escapeHTML(drive.name)}</span></button>`).join("");
  nav.querySelectorAll("button").forEach((button) => button.addEventListener("click", () => openDrive(button.dataset.driveId)));
}

function renderExtensions(items) {
  const chart = $("#extension-chart");
  if (!items.length) {
    chart.innerHTML = `<div class="empty-card"><p>${t("File-type distribution appears after the first scan.")}</p></div>`;
    return;
  }
  const max = Math.max(...items.map((item) => item.bytes), 1);
  const colors = ["#172019", "#d36a47", "#759db0", "#9dbf35", "#8d7fb9"];
  chart.innerHTML = items.map((item, index) => `<div class="extension-bar" title="${escapeHTML(item.extension)} · ${formatBytes(item.bytes)} · ${escapeHTML(plural(item.count, "{n} file", "{n} files"))}"><span style="height:${Math.max(4, item.bytes / max * 135)}px;--bar-color:${colors[index % colors.length]}"></span><small>${escapeHTML(item.extension)}</small></div>`).join("");
}

async function runSearch(query) {
  const body = $("#search-results");
  query = query.trim();
  if (!query) {
    $("#search-summary").textContent = t("Start typing to search all latest snapshots.");
    body.innerHTML = "";
    return;
  }
  try {
    const hits = await api(`/api/search?q=${encodeURIComponent(query)}&limit=200`);
    $("#search-summary").textContent = plural(hits.length, "{n} result for “{query}”", "{n} results for “{query}”", { query });
    body.innerHTML = hits.length ? hits.map((hit, index) => `<tr>
      <td><span class="file-name"><span class="file-icon">${fileIcon(hit.kind, hit.extension)}</span>${escapeHTML(hit.name)}</span></td>
      <td><button class="text-button" data-result-drive="${escapeHTML(hit.drive_id)}">${escapeHTML(hit.drive_name)}</button></td>
      <td class="path-cell"><span class="path-content"><span class="path-text" title="${escapeHTML(hit.path)}">${escapeHTML(hit.path)}</span><button type="button" class="copy-path-button" data-copy-path-index="${index}">${t("Copy")}</button></span></td>
      <td>${hit.kind === "file" ? formatBytes(hit.size) : "—"}</td><td>${formatDate(hit.modified_at)}</td>
    </tr>`).join("") : `<tr class="empty-row"><td colspan="5">${t("Nothing matched. Try fewer or shorter words.")}</td></tr>`;
    body.querySelectorAll("[data-result-drive]").forEach((button) => button.addEventListener("click", () => openDrive(button.dataset.resultDrive)));
    body.querySelectorAll("[data-copy-path-index]").forEach((button) => {
      const index = Number(button.dataset.copyPathIndex);
      const hit = hits[index];
      const pathNode = button.closest(".path-content").querySelector(".path-text");
      button.setAttribute("aria-label", t("Copy path: {path}", { path: hit.path }));
      button.addEventListener("click", () => copyPath(hit.path, pathNode));
    });
  } catch (error) {
    showToast(t("Search failed: {error}", { error: error.message }));
  }
}

async function openDrive(id, path = "") {
  const drive = state.drives.find((item) => item.id === id);
  if (!drive) return;
  state.selectedDrive = drive;
  state.currentPath = path;
  $("#drive-title").textContent = drive.name;
  $("#drive-id").textContent = `${t("Offline drive")} · ${drive.id}`;
  $("#drive-meta").textContent = `${plural(drive.file_count, "{n} file", "{n} files")} · ${formatBytes(drive.total_bytes)} · ${drive.tags.length ? drive.tags.join(" · ") : t("untagged")}`;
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
    body.innerHTML = entries.length ? entries.map((entry) => `<tr class="${entry.kind === "directory" ? "clickable" : ""}" ${entry.kind === "directory" ? `data-entry-path="${escapeHTML(entry.path)}"` : ""}>
      <td><span class="file-name"><span class="file-icon">${fileIcon(entry.kind, entry.extension)}</span>${escapeHTML(entry.name)}</span></td>
      <td>${t(entry.kind)}</td><td>${entry.kind === "file" ? formatBytes(entry.size) : "—"}</td><td>${formatDate(entry.modified_at)}</td><td class="hash-cell" title="${escapeHTML(entry.hash)}">${escapeHTML(entry.hash || "—")}</td>
    </tr>`).join("") : `<tr class="empty-row"><td colspan="5">${t("This folder is empty in the selected snapshot.")}</td></tr>`;
    body.querySelectorAll("[data-entry-path]").forEach((row) => row.addEventListener("click", () => loadEntries(row.dataset.entryPath)));
  } catch (error) {
    body.innerHTML = `<tr class="empty-row"><td colspan="5">${escapeHTML(error.message)}</td></tr>`;
  }
}

function renderBreadcrumbs(current) {
  const parts = current ? current.split("/") : [];
  const crumbs = [{ label: state.selectedDrive.name, path: "" }];
  parts.forEach((part, index) => crumbs.push({ label: part, path: parts.slice(0, index + 1).join("/") }));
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
  panel.innerHTML = `<div class="panel-heading"><div><p class="eyebrow">${t("Change memory")}</p><h2>${t("Snapshot history")}</h2></div>${complete.length >= 2 ? `<button id="compare-latest" class="button secondary">${t("Compare latest two")}</button>` : ""}</div>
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

async function loadDuplicates() {
  const target = $("#duplicate-list");
  target.innerHTML = `<div class="empty-card"><p>${t("Checking full SHA-256 fingerprints…")}</p></div>`;
  try {
    const groups = await api("/api/duplicates?limit=100");
    target.innerHTML = groups.length ? groups.map((group) => `<article class="duplicate-group"><div class="duplicate-group-head"><strong>${escapeHTML(group.hash.slice(0, 27))}…</strong><span>${t("{size} each · {n} copies", { size: formatBytes(group.size), n: group.files.length })}</span></div>${group.files.map((file) => `<div class="duplicate-file"><strong>${escapeHTML(file.drive_name)}</strong><span title="${escapeHTML(file.path)}">${escapeHTML(file.path)}</span></div>`).join("")}</article>`).join("") : `<div class="empty-card"><h3>${t("No exact duplicates yet.")}</h3><p>${t("Choose “Full SHA-256” during a scan to prove which files are byte-for-byte identical.")}</p></div>`;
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
  $("#field-note-action").addEventListener("click", () => state.drives.length ? openDrive(state.drives[0].id) : openScanDialog());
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

  const queueSearch = (value) => {
    clearTimeout(state.searchTimer);
    state.searchTimer = setTimeout(() => runSearch(value), 140);
  };
  $("#search-stage-input").addEventListener("input", (event) => queueSearch(event.target.value));
  $("#global-search").addEventListener("input", (event) => {
    $("#search-stage-input").value = event.target.value;
    showView("search");
    queueSearch(event.target.value);
  });
  document.addEventListener("keydown", (event) => {
    if (event.key === "/" && !["INPUT", "TEXTAREA", "SELECT"].includes(document.activeElement.tagName)) {
      event.preventDefault();
      showView("search");
    }
  });
}

bindEvents();
translateStatic();
loadAccess();
loadLibrary();
const initialView = location.hash.slice(1);
if (["dashboard", "search", "duplicates", "projects"].includes(initialView)) showView(initialView);
