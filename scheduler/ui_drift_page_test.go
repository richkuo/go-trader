package main

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func TestBacktestDriftPage(t *testing.T) {
	t.Run("DashboardServesDriftPanel", func(t *testing.T) {
		ss := &StatusServer{}
		rr := httptest.NewRecorder()
		ss.handleDashboard(rr, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /dashboard status = %d, want 200", rr.Code)
		}
		body := rr.Body.String()
		for _, want := range []string{
			`id="drift-panel"`,
			`id="drift-form"`,
			`id="drift-mode"`,
			`id="drift-market-source"`,
			`id="drift-interval-kind"`,
			`id="drift-launch-btn"`,
			`id="drift-runs-body"`,
			`id="drift-results-body"`,
			`id="drift-report-pre"`,
			`id="strategy-drift-panel"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("dashboard HTML missing %q", want)
			}
		}
	})

	t.Run("PureDriftLogicInNode", func(t *testing.T) {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node is unavailable")
		}
		const script = `
const assert = require("assert");
const logic = require("./static/ui/app.js");

// 1. driftResultLabel: strict vs approximate never conflates approximate with strict consistent.
assert.strictEqual(logic.driftResultLabel({ verdict: "consistent", approximate: false }), "Consistent");
assert.strictEqual(logic.driftResultLabel({ verdict: "consistent", approximate: true }), "Consistent (approximate)");
assert.strictEqual(logic.driftResultLabel({ verdict: "no_trades", approximate: false }), "No trades");
assert.strictEqual(logic.driftResultLabel({ verdict: "drift", approximate: false }), "Drift");
assert.strictEqual(logic.driftResultLabel({ verdict: "drift", approximate: true }), "Drift (approximate)");
assert.strictEqual(logic.driftResultLabel({ verdict: "incomplete", approximate: true }), "Incomplete (approximate)");
assert.strictEqual(logic.driftResultLabel({ verdict: "refused", approximate: false }), "Refused");
assert.strictEqual(logic.driftResultLabel({ verdict: "unsupported", approximate: false }), "Unsupported");

// 2. driftRowView: null bps renders "-", finite bps renders signed 2dp, reasons & report flags preserved.
const refusedRow = logic.driftRowView({
  index: 0,
  strategy_id: "hl-ev",
  partition: "paper",
  verdict: "refused",
  approximate: false,
  reason_codes: ["capability_portfolio_controls"],
  summary: { net_drift_bps_of_notional: null },
  interval: { kind: "auto", start: "2026-01-04T04:00:00Z", end: "2026-01-06T20:00:00Z" },
  market: { source: "frozen" },
  report: { file: "report_1.json" },
});
assert.strictEqual(refusedRow.label, "Refused");
assert.strictEqual(refusedRow.net_drift_text, "-");
assert.strictEqual(refusedRow.reason_summary, "capability_portfolio_controls");
assert.strictEqual(refusedRow.has_report, true);
assert.strictEqual(refusedRow.market_source, "frozen");

const approxRow = logic.driftRowView({
  index: 1,
  strategy_id: "hl-ev",
  partition: "paper",
  verdict: "incomplete",
  approximate: true,
  summary: { net_drift_bps_of_notional: 38.3772 },
  market: { source: "venue" },
});
assert.strictEqual(approxRow.label, "Incomplete (approximate)");
assert.strictEqual(approxRow.net_drift_text, "+38.38 bps");
assert.strictEqual(approxRow.has_report, false);

// 3. driftDetailView: cancellable iff queued or running.
const runningDetail = logic.driftDetailView({
  run: { id: "r1", status: "running", partition: "paper", mode: "strict" },
  summary: { strategies: [{ index: 0, strategy_id: "hl-ev", verdict: "running" }] },
});
assert.strictEqual(runningDetail.cancellable, true);
assert.strictEqual(runningDetail.rows.length, 1);

const doneDetail = logic.driftDetailView({
  run: { id: "r2", status: "completed", partition: "paper", mode: "strict" },
  summary: { strategies: [] },
});
assert.strictEqual(doneDetail.cancellable, false);

// 4. driftRequestBody: validates partition, mode, market_source, explicit interval.
assert.ok(logic.driftRequestBody({ partition: "all" }).error);
assert.ok(logic.driftRequestBody({ partition: "paper", interval_kind: "explicit", interval_start: "2026-01-05T00:00:00Z" }).error);
const autoReq = logic.driftRequestBody({ partition: "paper", mode: "strict", market_source: "frozen", interval_kind: "auto" });
assert.strictEqual(autoReq.error, undefined);
assert.deepStrictEqual(autoReq.body, {
  partition: "paper",
  mode: "strict",
  market_source: "frozen",
  interval: { kind: "auto" },
});
const explicitReq = logic.driftRequestBody({
  partition: "live",
  strategy_ids: ["hl-btc"],
  mode: "approximate",
  market_source: "auto",
  interval_kind: "explicit",
  interval_start: "2026-01-05T00:00:00Z",
  interval_end: "2026-01-06T20:00:00Z",
});
assert.deepStrictEqual(explicitReq.body.strategy_ids, ["hl-btc"]);
assert.strictEqual(explicitReq.body.interval.kind, "explicit");

// 5. driftLaunchState: disables on "all", full queue, busy, or disabled; reports venue mode & lockout.
assert.strictEqual(logic.driftLaunchState("all", { enabled: true, queued: 0, queue_capacity: 8, venue_mode: "frozen_only" }, false).enabled, false);
const okState = logic.driftLaunchState("paper", { enabled: true, queued: 1, running: 1, queue_capacity: 8, venue_mode: "budgeted_venue", lockout_until: "2026-01-09T01:00:00Z" }, false);
assert.strictEqual(okState.enabled, true);
assert.ok(okState.venue_note.includes("budgeted"));
assert.ok(okState.venue_note.includes("2026-01-09T01:00:00Z"));
assert.strictEqual(logic.driftLaunchState("paper", { enabled: true, queued: 8, queue_capacity: 8 }, false).enabled, false);
assert.strictEqual(logic.driftLaunchState("paper", { enabled: false }, false).enabled, false);

// 6. driftAcceptResponse: rejects stale sequence or switched partition.
assert.strictEqual(logic.driftAcceptResponse(2, 2, "paper", "paper"), true);
assert.strictEqual(logic.driftAcceptResponse(1, 2, "paper", "paper"), false);
assert.strictEqual(logic.driftAcceptResponse(2, 2, "paper", "live"), false);
`
		cmd := exec.Command("node", "-e", script)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node drift page assertions failed: %v\n%s", err, string(out))
		}
	})
}
