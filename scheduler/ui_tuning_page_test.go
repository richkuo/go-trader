package main

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func getTuningPage(t *testing.T, path, method string) *httptest.ResponseRecorder {
	t.Helper()
	ss := &StatusServer{}
	rr := httptest.NewRecorder()
	ss.handleTuning(rr, httptest.NewRequest(method, path, nil))
	return rr
}

func TestTuningPage(t *testing.T) {
	t.Run("TuningPageServesDedicatedApp", func(t *testing.T) {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rr := getTuningPage(t, "/tuning", method)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s status = %d, want 200", method, rr.Code)
			}
			if got := rr.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
				t.Errorf("%s content type = %q, want text/html", method, got)
			}
			if method == http.MethodGet {
				body := rr.Body.String()
				for _, want := range []string{
					`data-page="tuning"`,
					`id="tuning-launch-form"`,
					`id="tuning-runs"`,
					`id="tuning-results"`,
					`src="/dashboard/app.js"`,
				} {
					if !strings.Contains(body, want) {
						t.Errorf("tuning page missing %q", want)
					}
				}
			}
		}
	})
	t.Run("TuningPageRoutingGuards", func(t *testing.T) {
		if rr := getTuningPage(t, "/tuning/unknown", http.MethodGet); rr.Code != http.StatusNotFound {
			t.Errorf("unknown path status = %d, want 404", rr.Code)
		}
		if rr := getTuningPage(t, "/tuning", http.MethodPost); rr.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST status = %d, want 405", rr.Code)
		}

		shutdownDraining.Store(true)
		defer shutdownDraining.Store(false)
		if rr := getTuningPage(t, "/tuning", http.MethodGet); rr.Code != http.StatusServiceUnavailable {
			t.Errorf("draining status = %d, want 503", rr.Code)
		}
	})
	t.Run("TuningDiffAndBaselineStates", func(t *testing.T) {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node is unavailable")
		}
		const script = `
const assert = require("assert");
const logic = require("./static/ui/app.js");

let diff = logic.paramDiff({params: {fast: 20}}, {fast: 10, slow: 50});
assert.deepStrictEqual(diff.keys, ["fast"]);
assert.strictEqual(diff.replacement, false);

diff = logic.paramDiff({params: {fast: 10}}, {fast: 10, slow: 50});
assert.deepStrictEqual(diff.keys, []);

diff = logic.paramDiff({patch: {open_strategy: {params: {fast: 20, slow: 50}}}}, {fast: 10, slow: 50});
assert.deepStrictEqual(diff.keys, ["fast"]);

diff = logic.paramDiff({patch: {open_strategy: {params: {fast: 10, slow: 50}}}}, {fast: 10, slow: 50});
assert.deepStrictEqual(diff.keys, []);

diff = logic.paramDiff({patch: {open_strategy: {params: {fast: 20}}}}, {fast: 10, slow: 50});
assert.deepStrictEqual(diff.keys, ["fast", "slow"]);
assert.strictEqual(diff.proposed.slow, undefined);
assert.strictEqual(diff.replacement, true);

assert.strictEqual(logic.baselineState({}, {name: "sma", params: {fast: 10}}), "unknown");
assert.strictEqual(logic.baselineState({open_strategy: "sma"}, {name: "sma", params: {fast: 10}}), "unknown");
assert.strictEqual(logic.baselineState(
  {open_strategy: "sma", baseline_params: {fast: 10}},
  {name: "sma", params: {fast: 10}}
), "current");
assert.strictEqual(logic.baselineState(
  {open_strategy: "sma", baseline_params: {}},
  {name: "sma", params: {}}
), "current");
assert.strictEqual(logic.baselineState(
  {open_strategy: "sma", baseline_params: {fast: 11}},
  {name: "sma", params: {fast: 10}}
), "drifted");

const defaults = {fast: 10, slow: 50};
assert.strictEqual(logic.baselineState(
  {open_strategy: "sma", baseline_params: {}},
  {name: "sma", params: {fast: 10, slow: 50}},
  defaults
), "current");
assert.strictEqual(logic.baselineState(
  {open_strategy: "sma", baseline_params: {fast: 11}},
  {name: "sma", params: {fast: 11, slow: 50}},
  defaults
), "current");
assert.strictEqual(logic.baselineState(
  {open_strategy: "sma", baseline_params: {}},
  {name: "sma", params: {fast: 11, slow: 50}},
  defaults
), "drifted");

assert.strictEqual(logic.detailLoadAction("", false, ""), "idle");
assert.strictEqual(logic.detailLoadAction("run-a", false, ""), "start");
assert.strictEqual(logic.detailLoadAction("run-a", true, "run-a"), "skip");
assert.strictEqual(logic.detailLoadAction("run-b", true, "run-a"), "queue");

let apply = logic.applyButtonState("eligible");
assert.strictEqual(apply.enabled, true);
assert.strictEqual(apply.label, "Apply");

apply = logic.applyButtonState("already_applied", "2026-07-20T12:00:00Z");
assert.strictEqual(apply.enabled, false);
assert.ok(String(apply.reason).includes("2026-07-20T12:00:00Z"));

apply = logic.applyButtonState("baseline_drifted");
assert.strictEqual(apply.enabled, false);
assert.ok(String(apply.reason).includes("Re-run tuning"));

apply = logic.applyButtonState("legacy_artifact");
assert.strictEqual(apply.enabled, false);

apply = logic.applyButtonState("not_survivor");
assert.strictEqual(apply.enabled, false);

let confirm = logic.applyConfirmMessage("spot-a", "cand_1", {has_open_position: false});
assert.ok(confirm.includes("spot-a"));
assert.ok(!confirm.includes("open trade"));

confirm = logic.applyConfirmMessage("spot-a", "cand_1", {
  has_open_position: true,
  close_strategy: {name: "tiered_tp_atr"}
});
assert.ok(!confirm.includes("open trade"));

confirm = logic.applyConfirmMessage("spot-a", "cand_1", {has_open_position: true});
assert.ok(confirm.includes("open trade"));
assert.ok(confirm.includes("exits"));

assert.strictEqual(logic.launchEntry("open", {params: {}, freeze: {}}), null);
assert.deepStrictEqual(logic.launchEntry("open", {params: {fast: "[5, 8]"}, freeze: {slow: true}}), {params: {fast: [5, 8]}, freeze: ["slow"]});
assert.deepStrictEqual(logic.launchEntry("exit", {exitGrid: ""}), {dimension: "exit"});
assert.deepStrictEqual(logic.launchEntry("gate", {gateGrid: '[["ranging"]]', params: {fast: "[1]"}}), {dimension: "gate", gate_grid: [["ranging"]]});
assert.throws(function () { logic.launchEntry("exit", {exitGrid: "[]"}); }, /non-empty/);

const rows = logic.typedChangeRows({
  set: {close_strategy: {name: "tiered_tp_atr"}, stop_loss_atr_mult: 2.5},
  removals: ["trailing_stop_atr_mult"],
  live: {stop_loss_atr_mult: {present: true, value: 2}, trailing_stop_atr_mult: {present: true, value: 1}, close_strategy: {present: false}},
});
assert.deepStrictEqual(rows.map(function (r) { return r.field + ":" + r.action; }),
  ["close_strategy:set", "stop_loss_atr_mult:set", "trailing_stop_atr_mult:remove"]);
assert.strictEqual(rows[0].livePresent, false);

for (const elig of ["awaiting_reload", "manual_review", "evidence_incomplete", "unsupported_patch", "activation_held", "activation_unavailable"]) {
  apply = logic.applyButtonState(elig);
  assert.strictEqual(apply.enabled, false, elig);
  assert.ok(apply.reason.length > 0, elig);
}
assert.ok(logic.typedConfirmMessage("hl-a", "x0", "exit").includes("paused and flat"));
`
		cmd := exec.Command("node", "-e", script)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tuning logic checks failed: %v\n%s", err, output)
		}
	})
}
