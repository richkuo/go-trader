package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"trading-scheduler/internal/notifybroker"
)

type diMomReachLimitNotifier struct{ limit int }

func (n diMomReachLimitNotifier) SendMessage(string, string) error { return nil }
func (n diMomReachLimitNotifier) SendDM(string, string) error      { return nil }
func (n diMomReachLimitNotifier) AskDM(string, string, time.Duration) (string, error) {
	return "", errors.New("unused")
}
func (n diMomReachLimitNotifier) Close()                      {}
func (n diMomReachLimitNotifier) diMomentumContentLimit() int { return n.limit }
func (n diMomReachLimitNotifier) diMomentumSendOnce(context.Context, string, bool, string) notifybroker.SendOnceResponse {
	return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeDelivered}
}

func diMomReachSyntheticTable(dir string) (*diMomentumReachTable, diMomentumCalc, DIMomentumProfile) {
	threshold := 20.0
	p := DIMomentumProfile{Name: "5m_5", Timeframe: "5m", Period: 5, ADXThreshold: &threshold}
	bar := int64(1_796_432_100_000)
	calc := diMomentumCalc{FeedKey: feedKeyFor("ETH", "5m"), Result: diMomentumCalcResult{
		ADX: 30, PlusDI: 10, MinusDI: 20, ATR: 10, Close: 1500, BarOpenMs: bar, BoundaryMs: bar + 300000, Rows: 15,
		CalcVersion: diMomentumCalcVersion, Period: 5, ClosureRule: marketFrameTimingRuleHyperliquid, ATRPeriod: 14, ATRMethod: "simple"}}
	measurement := strings.Repeat("c", 64)
	key, _, _ := diMomentumReachKeyFor(calc, p, map[string]string{"down": "long", "up": "short"}[dir], measurement)
	cell := &diMomentumReachCell{Key: key, SupportedMaxATR: 3,
		Table: []diMomentumReachEntry{{D: 0.5, N: 30}, {D: 1.0, N: 17}, {D: 2.0, N: 9}, {D: 3.0, N: 4}}}
	cell.Counts.Full = diMomentumReachCounts{Selected: 40, Determinate: 34, Ambiguous: 6}
	return &diMomentumReachTable{SHA256: strings.Repeat("d", 64), PublishedAtMs: bar - 1, ExpiresAtMs: bar + 86_400_000,
		MeasurementSHA256: measurement, ProvenanceKind: diMomentumReachProvenanceVenue,
		cells: map[diMomentumReachCellKey]*diMomentumReachCell{key: cell}}, calc, p
}

func TestDIMomentumReachStopRowsAndDelivery(t *testing.T) {
	type stopCase struct {
		name    string
		live    bool
		oid     int64
		trigger float64
		omitted string
		count   int64
	}
	for _, side := range []string{"long", "short"} {
		dir := diMomentumReachDirection(side)
		table, calc, p := diMomReachSyntheticTable(dir)
		now := time.UnixMilli(calc.Result.BoundaryMs + 1000)
		sign := 1.0
		if side == "short" {
			sign = -1
		}
		px := func(d float64) float64 { return 1500 - sign*d*10 }
		cases := []stopCase{
			{"confirmed live", true, 7, px(1.5), "", 9},
			{"live without exchange confirmation", true, 0, px(1.5), diMomentumReachStopNone, 0},
			{"active paper trigger", false, 0, px(1.5), "", 9},
			{"wrong direction", true, 7, px(-1), diMomentumReachStopNotAdverse, 0},
			{"zero distance", true, 7, 1500, diMomentumReachStopZeroDistance, 0},
			{"outside the supported range", false, 0, px(4), diMomentumReachStopOutOfRange, 0},
			{"no stop", false, 0, 0, diMomentumReachStopNone, 0},
		}
		for _, c := range cases {
			pos := diMomentumPositionCopy{PositionID: "p1", Side: side, Quantity: 1, StopLossOID: c.oid, StopLossTriggerPx: c.trigger, CopiedAt: now.Add(-time.Second)}
			stop := diMomentumStopFor(c.live, pos, 1500)
			draft, why := buildDIMomentumReachDraft(table, calc, p, pos, stop, now)
			if draft == nil {
				t.Fatalf("%s %s: no draft (%s)", side, c.name, why)
			}
			wantPrices := []float64{px(1), px(2), px(3)}
			if len(draft.Levels) != 3 {
				t.Fatalf("%s: levels %+v", side, draft.Levels)
			}
			for i, l := range draft.Levels {
				if l.Price != wantPrices[i] || l.RatePct != []int64{50, 25, 10}[i] {
					t.Fatalf("%s level %d: %+v, want price %g", side, i, l, wantPrices[i])
				}
			}
			if draft.Stop.Omitted != c.omitted {
				t.Fatalf("%s %s: omitted %q, want %q (%+v)", side, c.name, draft.Stop.Omitted, c.omitted, draft.Stop)
			}
			if c.omitted == "" {
				if draft.Stop.Count == nil || *draft.Stop.Count != c.count || draft.Stop.CopiedAtMs != pos.CopiedAt.UnixMilli() || draft.Stop.Label != "stop recorded at the warning" {
					t.Fatalf("%s %s: stop row %+v", side, c.name, draft.Stop)
				}
			} else if draft.Stop.Count != nil {
				t.Fatalf("%s %s: an omitted stop must carry no share", side, c.name)
			}
			in := diMomentumMessageInput{StrategyID: "hl-x", Symbol: "ETH", Side: side, Quantity: 1, Live: c.live, Profile: p,
				Obs: diMomentumObservation{BarOpenMs: calc.Result.BarOpenMs, BoundaryMs: calc.Result.BoundaryMs, ADX: 30}, Mark: 1500, Stop: stop}
			base := formatDIMomentumMessage(diMomentumEventAdverse, in)
			enriched := diMomentumEnrichedMessage(base, draft)
			if !strings.HasPrefix(enriched, base+"\n") || !strings.HasSuffix(enriched, "no forecast, target price or stop advice.") {
				t.Fatalf("%s %s: the enriched text must be the base text plus rows: %q", side, c.name, enriched)
			}
			if c.omitted == "" && !strings.Contains(enriched, fmt.Sprintf("Stop recorded at the warning %s: 1.50 ATR", formatDIMomentumPrice(c.trigger))) {
				t.Fatalf("%s %s: stop row text: %q", side, c.name, enriched)
			}
			if c.omitted == diMomentumReachStopNone && strings.Contains(enriched, "Stop recorded") {
				t.Fatalf("%s %s: no recorded stop must add no stop row: %q", side, c.name, enriched)
			}
		}
	}

	table, calc, p := diMomReachSyntheticTable("down")
	holder := newDIMomentumReachHolder()
	holder.state, holder.table = diMomentumReachLoaded, table
	var logs []string
	w := newDIMomentumWorker(diMomentumDeps{Reach: holder, Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }})
	it := diMomentumItem{StrategyID: "hl-x", Symbol: "ETH", Live: true, Position: diMomentumPositionCopy{PositionID: "p1", Side: "long", Quantity: 1}}
	ip := diMomentumItemProfile{Profile: p}
	in := diMomentumMessageInput{StrategyID: "hl-x", Symbol: "ETH", Side: "long", Quantity: 1, Live: true, Profile: p, Obs: diMomentumObservation{BoundaryMs: calc.Result.BoundaryMs}}
	now := time.UnixMilli(calc.Result.BoundaryMs + 1000)
	fits := []diMomentumDestination{{notifier: diMomReachLimitNotifier{limit: 4096}}, {notifier: diMomReachLimitNotifier{limit: 2000}}}
	if d := w.reachDraft(it, ip, calc, nil, now, in, fits); d == nil {
		t.Fatalf("rows that fit every approved destination: want a draft, logs %v", logs)
	}
	tight := append(fits, diMomentumDestination{notifier: diMomReachLimitNotifier{limit: 300}})
	if d := w.reachDraft(it, ip, calc, nil, now, in, tight); d != nil || !strings.Contains(logs[len(logs)-1], "does not fit the 300 byte limit") {
		t.Fatalf("rows that do not fit the smallest approved limit: want base text only, got %+v (%v)", d, logs)
	}
	if limit := diMomentumContentLimitFor([]diMomentumDestination{{notifier: &DiscordNotifier{}}, {notifier: &TelegramNotifier{}}}); limit != 2000 {
		t.Fatalf("Discord and Telegram limit = %d, want 2000", limit)
	}
}

func TestDIMomentumReachDashboardOverlay(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is unavailable")
	}
	const script = `
const assert = require("assert");
const logic = require("./static/ui/app.js");
const identity = { venue: "hyperliquid", network: "mainnet", instrument_class: "perps", symbol: "ETH", timeframe: "5m" };
const reach = { artifact_sha256: "d".repeat(64), direction: "down", determinate: 34, bar_close_ms: 1796432400000, identity: identity,
  levels: [{ rate_pct: 50, distance_atr: 1, price: 1490, count: 17 }, { rate_pct: 25, distance_atr: 2, price: 1480, count: 9 }],
  stop: { trigger_px: 1485, distance_atr: 1.5, count: 9, share_pct: 26.47 } };
const strategy = { id: "hl-x", partition: "live", symbol: "ETH" };
const status = { id: "hl-x", symbol: "ETH", di_momentum: [{ profile: "5m_5", state: "against", reach: reach }] };
const market = { strategy_id: "hl-x", source: "feed", source_class: "market", identity: Object.assign({}, identity) };

const ok = logic.reachPriceLines(strategy, status, market);
assert.strictEqual(ok.reason, "");
assert.deepStrictEqual(ok.lines.map(function (l) { return l.price; }), [1490, 1480]);
assert.ok(ok.lines[0].title.indexOf("Past reach 50%") === 0);

assert.strictEqual(logic.reachPriceLines(strategy, status, Object.assign({}, market, { source_class: "synthetic" })).lines.length, 0);
assert.strictEqual(logic.reachPriceLines(strategy, status, Object.assign({}, market, { identity: undefined })).lines.length, 0);
for (const f of ["venue", "network", "instrument_class", "symbol", "timeframe"]) {
  const other = Object.assign({}, identity);
  other[f] = f === "timeframe" ? "30m" : "other";
  assert.strictEqual(logic.reachPriceLines(strategy, status, Object.assign({}, market, { identity: other })).reason, "no_matching_reach", f);
}
assert.strictEqual(logic.reachPriceLines(strategy, status, Object.assign({}, market, { strategy_id: "hl-y" })).reason, "strategy_mismatch");
assert.strictEqual(logic.reachPriceLines({ id: "hl-y", partition: "live", symbol: "ETH" }, status, market).reason, "strategy_mismatch");
assert.strictEqual(logic.reachPriceLines(strategy, { id: "hl-x", di_momentum: [{ profile: "5m_5", state: "against" }] }, market).reason, "no_matching_reach");

const text = logic.diMomentumReachText(reach);
assert.ok(text.indexOf("50%: 1.00 ATR down at 1490 (17 of 34)") >= 0, text);
assert.ok(text.indexOf("stop recorded at the warning 1485: 1.50 ATR, 9 of 34") >= 0, text);
assert.ok(text.indexOf("no forecast or stop advice") >= 0, text);
assert.strictEqual(logic.diMomentumReachText(undefined), "");
`
	cmd := exec.Command("node", "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}
