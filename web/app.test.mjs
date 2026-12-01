import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const appSource = fs
  .readFileSync(new URL("./static/app.js", import.meta.url), "utf8")
  .split("\nbindEvents();")[0];

function createHarness(writeText) {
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
    createElement() {
      return {
        // Serialize like a browser text node: &, < and > are escaped.
        set textContent(value) { this.value = String(value).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;"); },
        get innerHTML() { return this.value; },
      };
    },
  };
  const context = {
    clearTimeout() {},
    document,
    fetch: async () => { throw new Error("Unexpected fetch"); },
    history: { replaceState() {} },
    Intl,
    location: { hash: "" },
    navigator: writeText ? { clipboard: { writeText } } : {},
    setTimeout() { return 1; },
    URLSearchParams,
    window: { getSelection: () => selection },
  };
  vm.createContext(context);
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
