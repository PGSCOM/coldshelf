import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const appSource = fs
  .readFileSync(new URL("./static/app.js", import.meta.url), "utf8")
  .split("\nbindEvents();")[0];

function createHarness(writeText, language) {
  let selectedNode = null;
  const toast = {
    textContent: "",
    classList: { add() {}, remove() {} },
  };
  const selection = {
    removeAllRanges() {},
    addRange(range) { selectedNode = range.node; },
  };
  const document = {
    querySelector(selector) {
      if (selector === "#toast") return toast;
      throw new Error(`Unexpected selector: ${selector}`);
    },
    querySelectorAll() { return []; },
    createRange() {
      return { selectNodeContents(node) { this.node = node; } };
    },
  };
  const context = {
    clearTimeout() {},
    document,
    fetch: async () => { throw new Error("Unexpected fetch"); },
    history: { replaceState() {} },
    Intl,
    location: { hash: "" },
    navigator: { language, ...(writeText ? { clipboard: { writeText } } : {}) },
    setTimeout() { return 1; },
    URLSearchParams,
    window: { getSelection: () => selection },
  };
  vm.createContext(context);
  if (language) vm.runInContext(fs.readFileSync(new URL("./static/es.js", import.meta.url), "utf8"), context);
  vm.runInContext(appSource, context);
  return { context, selectedNode: () => selectedNode, toast };
}

test("copyPath copies special characters literally", async () => {
  let copied = "";
  const harness = createHarness(async (value) => { copied = value; });
  const pathNode = {};
  const path = '客户 "North <Draft>"/报价 "final" <signed>.pdf';

  await harness.context.copyPath(path, pathNode);

  assert.equal(copied, path);
  assert.equal(harness.toast.textContent, "Path copied.");
  assert.equal(harness.selectedNode(), null);
});

test("copyPath selects the visible path when permission is denied", async () => {
  const harness = createHarness(async () => { throw new Error("denied"); });
  const pathNode = {};

  await harness.context.copyPath("Documents/report.pdf", pathNode);

  assert.equal(harness.selectedNode(), pathNode);
  assert.equal(harness.toast.textContent, "Could not copy the path. It is selected for manual copying.");
});

test("copyPath selects the visible path when the API is unavailable", async () => {
  const harness = createHarness();
  const pathNode = {};

  await harness.context.copyPath("Documents/report.pdf", pathNode);

  assert.equal(harness.selectedNode(), pathNode);
  assert.equal(harness.toast.textContent, "Clipboard access is unavailable. Select the path and copy it manually.");
});

test("escapeHTML keeps a quoted name inside its attribute", () => {
  const harness = createHarness();
  const escape = harness.context.escapeHTML;

  // A folder named Fotos "2019" used to end data-entry-path at the first quote.
  assert.equal(escape(`Fotos "2019" & <'raw'>`), "Fotos &quot;2019&quot; &amp; &lt;&#39;raw&#39;&gt;");
  assert.equal(escape(null), "");
  assert.equal(escape(undefined), "");
  assert.equal(escape(0), "0");
  const report = projectReport();
  report.root_reports[0].path = `x" onmouseover="alert(1)`;
  const html = harness.context.projectDetailHTML(report);
  assert.ok(!html.includes(`x" onmouseover`));
  assert.match(html, /title="Alpha:\/x&quot; onmouseover=&quot;alert\(1\)"/);
});

test("scanErrorsHTML escapes untrusted paths and reports unstored errors", () => {
  const harness = createHarness();
  const html = harness.context.scanErrorsHTML({
    snapshot_id: 7, error_count: 3, stored: 2,
    errors: [{ op: "hash", path: "<img src=x onerror=alert(1)>.jpg", message: "open: permission denied & more" }],
  });

  assert.ok(!html.includes("<img"));
  assert.match(html, /&lt;img src=x onerror=alert\(1\)&gt;\.jpg/);
  assert.match(html, /permission denied &amp; more/);
  assert.match(html, /Showing 1 of 2\./);
  assert.match(html, /1 read error counted without a stored path\./);
});

test("scanErrorsHTML names the drive root", () => {
  const harness = createHarness();
  const html = harness.context.scanErrorsHTML({ snapshot_id: 1, error_count: 1, stored: 1, errors: [{ op: "walk", path: "", message: "gone" }] });

  assert.match(html, /\(drive root\)/);
  assert.ok(!html.includes("Showing"));
  assert.ok(!html.includes("without a stored path"));
});

test("verificationSummary reports never verified and counts problems", () => {
  const harness = createHarness();
  assert.equal(harness.context.verificationSummary(undefined), "Never verified");
  const summary = harness.context.verificationSummary({
    status: "complete", updated_at: "2026-11-30T10:00:00Z", completed_at: "2026-11-30T10:00:00Z",
    files_ok: 9, files_corrupt: 1, files_modified: 0, files_missing: 0, files_unreadable: 0, files_unhashed: 2,
  });
  assert.match(summary, /complete · 9 OK · 1 problem · 2 unhashed$/);
});

test("verifyProblemsHTML escapes untrusted paths and messages", () => {
  const harness = createHarness();
  const html = harness.context.verifyProblemsHTML({
    total: 2,
    results: [{ outcome: "unreadable", path: "<b>x</b>.mov", message: "open: <denied>" }],
  });
  assert.ok(!html.includes("<b>"));
  assert.match(html, /&lt;b&gt;x&lt;\/b&gt;\.mov/);
  assert.match(html, /open: &lt;denied&gt;/);
  assert.match(html, /Showing 1 of 2 problem files\./);
});

test("verifyProblemsHTML tags each row with a known outcome only", () => {
  const harness = createHarness();
  const html = harness.context.verifyProblemsHTML({
    total: 2,
    results: [
      { outcome: "modified", path: "a.txt", expected_size: 1, actual_size: 1 },
      { outcome: 'x" onmouseover="alert(1)', path: "b.txt" },
    ],
  });
  assert.match(html, /data-outcome="modified"/);
  assert.match(html, /Content and modification time changed\./);
  assert.match(html, /data-outcome="unknown"/);
  assert.ok(!html.includes('data-outcome="x'));
});

test("identitySummary shows the strongest identities and names conflicts", () => {
  const harness = createHarness();
  assert.match(harness.context.identitySummary({ stored: [{ kind: "fs_label", value: "BACKUP", strong: false }], conflicts: 0 }), /^Not recorded yet/);
  const summary = harness.context.identitySummary({
    conflicts: 1,
    stored: [
      { kind: "wwn", value: "0x5000", strong: true, conflict: false, shared_with: [{ id: "drv_3", name: "Other partition" }] },
      { kind: "fs_uuid", value: "1234-ABCD", strong: true, conflict: true, shared_with: [{ id: "drv_2", name: "Clone" }] },
      { kind: "part_uuid", value: "p-1", strong: true, conflict: false },
      { kind: "fs_label", value: "BACKUP", strong: false, conflict: false },
    ],
  });
  assert.equal(summary, "wwn 0x5000 · fs uuid 1234-ABCD · 1 more · Conflict: 1 shared with Clone, not used to identify");
  // Partitions of one disk share disk identities: not a conflict.
  const partitions = harness.context.identitySummary({
    conflicts: 0,
    stored: [{ kind: "wwn", value: "0x5000", strong: true, conflict: false, shared_with: [{ id: "drv_3", name: "Other partition" }] }],
  });
  assert.equal(partitions, "wwn 0x5000");
});

test("verifyProgressView adds resumed counts and measures bytes", () => {
  const harness = createHarness();
  const view = harness.context.verifyProgressView({
    status: "verifying",
    verify: { path: "docs/a.txt", files: 2, bytes: 250, prior_files: 3, prior_bytes: 250, total_files: 10, total_bytes: 1000 },
  });
  assert.equal(view.label, "Checking docs/a.txt");
  assert.equal(view.count, "5 of 10 files · 500 B of 1.00 KB");
  assert.equal(view.percent, 50);
});

test("verifyProgressView is indeterminate until totals are known and caps at 100", () => {
  const harness = createHarness();
  const starting = harness.context.verifyProgressView({ status: "queued", verify: { prior_files: 4, prior_bytes: 10 } });
  assert.equal(starting.percent, null);
  assert.equal(starting.label, "Starting…");
  assert.equal(starting.count, "4 files · 10 B");
  // Files that grew are read past the catalog total; a reference without
  // hashed bytes falls back to the file count.
  assert.equal(harness.context.verifyProgressView({ status: "verifying", verify: { bytes: 2000, total_files: 1, total_bytes: 1000 } }).percent, 100);
  assert.equal(harness.context.verifyProgressView({ status: "verifying", verify: { files: 1, total_files: 4, total_bytes: 0 } }).percent, 25);
  const stopping = harness.context.verifyProgressView({ status: "verifying", cancel_requested: true, verify: { path: "x" } });
  assert.equal(stopping.label, "Stopping after the current read…");
});

test("activeVerifyJob finds only a running verify of the drive", () => {
  const harness = createHarness();
  const jobs = [
    { id: "a", kind: "verify", drive_id: "drv_1", status: "interrupted" },
    { id: "b", kind: "scan", drive_id: "drv_1", status: "scanning" },
    { id: "c", kind: "verify", drive_id: "drv_2", status: "verifying" },
    { id: "d", kind: "verify", drive_id: "drv_1", status: "verifying" },
  ];
  assert.equal(harness.context.activeVerifyJob(jobs, "drv_1").id, "d");
  assert.equal(harness.context.activeVerifyJob(jobs.slice(0, 3), "drv_1"), null);
});

test("verifyFormMode never offers Resume on a run a live process owns", () => {
  const harness = createHarness();
  const now = Date.parse("2026-12-01T10:00:00Z");
  const run = (status, updated) => ({ status, updated_at: new Date(now + updated * 1000).toISOString() });
  assert.equal(harness.context.verifyFormMode(undefined, now), "new");
  assert.equal(harness.context.verifyFormMode(run("complete", -10), now), "new");
  assert.equal(harness.context.verifyFormMode(run("interrupted", -10), now), "resume");
  assert.equal(harness.context.verifyFormMode(run("running", -10), now), "busy");
  assert.equal(harness.context.verifyFormMode(run("running", 120), now), "busy");
  assert.equal(harness.context.verifyFormMode(run("running", -301), now), "resume");
  assert.equal(harness.context.verifyFormMode(run("running", 86400), now), "resume");
});

test("activeScanJob finds a scan still running after a reload", () => {
  const harness = createHarness();
  assert.equal(harness.context.activeScanJob([{ id: "s1", kind: "scan", status: "failed" }, { id: "v", kind: "verify", status: "verifying" }]), null);
  assert.equal(harness.context.activeScanJob([{ id: "s1", kind: "scan", status: "failed" }, { id: "s2", kind: "scan", status: "scanning" }]).id, "s2");
});

test("verifyJobMessage follows the job state", () => {
  const harness = createHarness();
  assert.equal(harness.context.verifyJobMessage({ status: "complete" }), "Verification complete.");
  assert.match(harness.context.verifyJobMessage({ status: "interrupted", cancel_requested: true }), /^Verification stopped\./);
  assert.match(harness.context.verifyJobMessage({ status: "interrupted", cancel_requested: true, error: "database is locked; run 3 keeps its last committed state but could not be released" }), /^Verification interrupted: database is locked/);
  assert.equal(harness.context.verifyJobMessage({ status: "interrupted", error: "drive root unavailable" }), "Verification interrupted: drive root unavailable");
});

test("api keeps the error payload so only identity refusals offer the override", async () => {
  const harness = createHarness();
  const refuse = (payload) => {
    harness.context.fetch = async () => ({ ok: false, status: 400, statusText: "Bad Request", json: async () => payload });
    return harness.context.api("/api/drives/drv_1/verifications").then(() => assert.fail("expected a refusal"), (error) => error);
  };
  const identity = await refuse({ error: "drive identity check failed: /mnt/b is not drive \"A\"", identity_refused: true });
  assert.equal(identity.message, "drive identity check failed: /mnt/b is not drive \"A\"");
  assert.equal(harness.context.isIdentityRefusal(identity), true);
  const other = await refuse({ error: "verification refused: nothing to resume" });
  assert.equal(harness.context.isIdentityRefusal(other), false);
  assert.equal(harness.context.isIdentityRefusal(new Error("network down")), false);
});

test("smartSummary presents SMART as an indicator and lists warnings", () => {
  const harness = createHarness();
  assert.match(harness.context.smartSummary([]), /^Never read/);
  const base = { captured_at: "2026-11-30T10:00:00Z", available: true, warnings: [], power_on_hours: 1234, temperature_c: 34 };
  const none = { captured_at: "2026-12-01T10:00:00Z", available: false, warnings: [] };
  assert.match(harness.context.smartSummary([base]), / · no warnings · 1\D?234 h on · 34 °C · an indicator, not a guarantee$/);
  assert.match(harness.context.smartSummary([none]), /^Latest read .* not available through this connection; try --type sat$/);
  const failing = { ...base, warnings: ["8 reallocated sectors", "2 pending sectors"] };
  const warned = harness.context.smartSummary([failing]);
  assert.match(warned, / · 8 reallocated sectors · 2 pending sectors$/);
  assert.doesNotMatch(warned, /guarantee/);
  // A later read without SMART data never hides the last real warnings.
  assert.match(harness.context.smartSummary([none, failing]), / · 8 reallocated sectors · 2 pending sectors · latest read .* not available through this connection/);
  // Values smartctl did not report are left out, never shown as zero.
  assert.doesNotMatch(harness.context.smartSummary([{ ...base, power_on_hours: null, temperature_c: null }]), / h on|°C/);
});

test("eventsSummary puts one event per line", () => {
  const harness = createHarness();
  assert.equal(harness.context.eventsSummary([]), "None recorded yet");
  const lines = harness.context.eventsSummary([
    { at: "2026-11-30T10:00:00Z", kind: "verified", summary: "Verification 2 complete: 9 OK, 0 problems, 0 unhashed" },
    { at: "2026-11-29T10:00:00Z", kind: "scanned", summary: "" },
  ]).split("\n");
  assert.equal(lines.length, 2);
  assert.match(lines[0], / · Verification 2 complete/);
  assert.match(lines[1], / · scanned$/);
});

test("policySummary states the cadence, the next date and retirement", () => {
  const { policySummary } = createHarness().context;
  const schedule = {
    policy: { site: "offsite", media_type: "hdd", verify_every_days: null, purchased_on: "2019-03-01" },
    cadence_days: 180, cadence_source: "aged", due_at: "2026-06-01T00:00:00Z", reasons: ["overdue"],
  };
  assert.match(policySummary(schedule), /^Off-site · HDD · Verify every 180 days \(drive over 5 years old\) · Bought 2019-03-01 · Overdue since /);
  assert.match(policySummary({ ...schedule, due_at: undefined, reasons: ["never_verified"] }), /Never verified completely$/);
  const retired = policySummary({ ...schedule, policy: { ...schedule.policy, retired_at: "2026-01-02T00:00:00Z" } });
  assert.match(retired, /^Off-site · HDD · Retired .*, no longer counts as a copy$/);
  assert.doesNotMatch(retired, /Verify every/);
  const skewed = policySummary({ ...schedule, last_verified_at: "2036-01-01T00:00:00Z", reasons: ["clock_skew"] });
  assert.match(skewed, /Last verification dated .*, in the future: verify again$/);
  assert.match(policySummary({ ...schedule, cadence_source: "invalid_purchase_date" }), /purchase date unreadable, treated as old/);
});

test("dueText lists the most urgent reason first", () => {
  const { dueText, dueUrgent } = createHarness().context;
  const item = { reasons: ["overdue", "unfinished", "problems"], last_complete_problems: 1, latest_run: { status: "interrupted" }, due_at: "2026-06-01T00:00:00Z" };
  assert.match(dueText(item), /^1 problem file found · Last run interrupted, resume it · Overdue since /);
  assert.equal(dueText({ reasons: ["never_verified"] }), "Never verified");
  assert.equal(dueUrgent(item), true);
  assert.equal(dueUrgent({ reasons: ["due_soon"] }), false);
  assert.equal(dueText({ reasons: ["unfinished"], latest_run: { status: "running" } }), "Verification still marked running");
  assert.equal(dueText({ reasons: ["clock_skew"] }), "Last verification dated in the future");
  assert.equal(dueUrgent({ reasons: ["clock_skew"] }), true);
});

test("copiesRows flags single copies and names the biggest single points of failure", () => {
  const { copiesRows } = createHarness().context;
  const totals = (contents, files, bytes) => ({ contents, files, bytes });
  const report = {
    min_copies: 2, drives: 3, offsite_drives: 1,
    hashed: totals(10, 14, 5000), single_copy: totals(3, 4, 300), no_valid_copy: totals(0, 0, 0),
    three_two_one: { met: totals(2, 6, 20) }, unknown: totals(0, 1, 7), under_min_verified_copies: totals(8, 9, 400),
    shared_disks: [{ drives: [{ id: "drv_p1", name: "P1" }, { id: "drv_p2", name: "P2" }], identities: [{ kind: "wwn", value: "0x1" }] }],
    per_drive: [
      { drive: { id: "drv_a", name: "A" }, only_here: totals(1, 1, 10) },
      { drive: { id: "drv_b", name: "B" }, only_here: totals(2, 3, 290) },
      { drive: { id: "drv_c", name: "C" }, only_here: totals(0, 0, 0) },
    ],
  };
  const rows = copiesRows(report);
  assert.deepEqual(Array.from(rows, (row) => row.label), ["One copy only", "Under 2 verified copies", "3-2-1 met", "Unknown, no SHA-256", "Same disk, one copy", "Only on B", "Only on A"]);
  assert.equal(rows[0].alarm, true);
  assert.equal(rows[0].value, "4 files · 300 B");
  assert.equal(rows[1].alarm, true);
  assert.equal(rows[2].value, "2 of 10 contents");
  assert.equal(rows[3].alarm, true); // unknown copies are a warning, not fine
  assert.equal(rows[4].value, "P1, P2");
  assert.equal(rows[5].driveId, "drv_b");
  const withLost = copiesRows({ ...report, no_valid_copy: totals(1, 0, 500) });
  assert.equal(withLost[1].label, "No valid copy");
  assert.match(withLost[1].value, /^1 file · /);
  assert.equal(copiesRows({ ...report, hashed: totals(0, 0, 0), unknown: totals(0, 0, 0) }).length, 0);
});

function projectReport(overrides = {}) {
  return {
    id: "prj_1", name: "Thesis", description: "", tags: [], min_copies: 2, roots: [{ drive: { id: "drv_a", name: "Alpha" }, path: "work", role: "master" }],
    root_reports: [{ drive: { id: "drv_a", name: "Alpha" }, path: "work", role: "master", scanned: true, total: { files: 3, bytes: 30 }, unhashed: { files: 1, bytes: 5 }, damaged: 0 }],
    total: { files: 3, bytes: 30 }, unhashed: { files: 1, bytes: 5 }, damaged: 1,
    copies: {
      contents: 2, lowest_copies: 1,
      under_min_copies: { contents: 1, files: 1, bytes: 20 },
      by_copies: [{ contents: 0, files: 0, bytes: 0 }, { contents: 1, files: 1, bytes: 20 }, { contents: 1, files: 1, bytes: 5 }, { contents: 0, files: 0, bytes: 0 }],
      under: [{ hash: "sha256:x", size: 20, copies: 1, drive: { id: "drv_a", name: "Alpha" }, path: "work/<i>big</i>.mov" }],
    },
    drives: [{ drive: { id: "drv_a", name: "Alpha" }, scanned: true, current: false, last_verify: { status: "complete", updated_at: "2026-11-30T10:00:00Z", completed_at: "2026-11-30T10:00:00Z", files_ok: 2, files_corrupt: 1, files_modified: 0, files_missing: 0, files_unreadable: 0, files_unhashed: 1 } }],
    problems: [{ drive: { id: "drv_a", name: "Alpha" }, path: "work/a.txt", outcome: 'corrupt" onclick="x' }],
    ...overrides,
  };
}

test("projectListHTML escapes names and roots and explains the empty state", () => {
  const harness = createHarness();
  assert.match(harness.context.projectListHTML([]), /coldshelf project create NAME/);
  const html = harness.context.projectListHTML([{
    id: "prj_1", name: "<b>Thesis</b>", tags: ["phd"], started_on: "2020-01-01", ended_on: "",
    roots: [1, 2, 3, 4].map((n) => ({ drive: { id: "d", name: "Alpha" }, path: `<p${n}>`, role: "master" })),
  }]);
  assert.ok(!html.includes("<b>") && !html.includes("<p1>"));
  assert.match(html, /&lt;b&gt;Thesis&lt;\/b&gt;/);
  assert.match(html, /1 more/);
  assert.match(html, /since 2020-01-01/);
});

test("copyBuckets keeps non-empty buckets, shares by bytes and marks those below the minimum", () => {
  const harness = createHarness();
  const buckets = harness.context.copyBuckets(projectReport().copies, 2);
  assert.deepEqual(buckets.map((bucket) => [bucket.label, Math.round(bucket.share), bucket.below, bucket.tone]), [["1 copy", 80, true, "#c2593a"], ["2 copies", 20, false, "#55645a"]]);
});

test("projectVerdict raises the alarm only for proven risks and never calls unhashed data safe", () => {
  const harness = createHarness();
  const risky = harness.context.projectVerdict(projectReport());
  assert.equal(risky.alarm, true);
  assert.equal(risky.text, "1 of 2 distinct files have fewer than 2 copies · 1 damaged file · 1 without a SHA-256 cannot be verified");
  const unhashedOnly = harness.context.projectVerdict(projectReport({ damaged: 0, copies: { ...projectReport().copies, under_min_copies: { contents: 0, files: 0, bytes: 0 } } }));
  assert.equal(unhashedOnly.alarm, false);
  assert.match(unhashedOnly.text, /cannot be verified/);
  const empty = harness.context.projectVerdict(projectReport({ roots: [] }));
  assert.equal(empty.alarm, false);
  assert.equal(empty.text, "This project has no folders yet.");
  const nothing = harness.context.projectVerdict(projectReport({ copies: { ...projectReport().copies, contents: 0 } }));
  assert.equal(nothing.alarm, true);
  const safe = harness.context.projectVerdict(projectReport({ damaged: 0, unhashed: { files: 0, bytes: 0 }, copies: { ...projectReport().copies, under_min_copies: { contents: 0, files: 0, bytes: 0 } } }));
  assert.equal(safe.text, "Every file has at least 2 copies on distinct drives.");
});

test("projectDetailHTML escapes paths and only tags known outcomes", () => {
  const harness = createHarness();
  const html = harness.context.projectDetailHTML(projectReport());
  assert.ok(!html.includes("<i>big"));
  assert.match(html, /work\/&lt;i&gt;big&lt;\/i&gt;\.mov/);
  assert.ok(!html.includes('onclick="x'));
  assert.match(html, /data-outcome="unknown"/);
  assert.match(html, /against an older snapshot/);
  assert.match(html, /Fewer than 2 copies/);
});

test("projectVerdict flags folders on unscanned drives or matching no file", () => {
  const harness = createHarness();
  const report = projectReport({ damaged: 0, unhashed: { files: 0, bytes: 0 } });
  report.copies = { ...report.copies, under_min_copies: { contents: 0, files: 0, bytes: 0 } };
  report.root_reports = [...report.root_reports, { drive: { id: "d", name: "D" }, path: "x", role: "copy", scanned: false, total: { files: 0, bytes: 0 }, unhashed: { files: 0, bytes: 0 }, damaged: 0 }];
  const verdict = harness.context.projectVerdict(report);
  assert.equal(verdict.alarm, true);
  assert.equal(verdict.text, "1 folder not scanned or matching no file");
});

test("a Spanish browser gets Spanish text, with placeholders and plurals filled", () => {
  const { context } = createHarness(undefined, "es-ES");
  assert.equal(context.verificationSummary(undefined), "Nunca verificado");
  assert.equal(context.verifyJobMessage({ status: "interrupted", error: "drive root unavailable" }), "Verificación interrumpida: drive root unavailable");
  assert.equal(context.readErrorsLabel(1), "1 error de lectura");
  assert.equal(context.readErrorsLabel(3), "3 errores de lectura");
  // A string missing from the dictionary falls back to English.
  assert.equal(context.t("Not in the dictionary {n}", { n: 2 }), "Not in the dictionary 2");
});
