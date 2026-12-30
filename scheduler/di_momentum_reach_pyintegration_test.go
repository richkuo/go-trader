//go:build pyintegration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var diMomReachProfile = DIMomentumProfile{Name: "5m_5", Timeframe: "5m", Period: 5, ADXThreshold: diMomThreshold(20)}

type diMomReachStudyOut struct {
	artifact []byte
	report   []byte
}

func diMomReachRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "backtest", "di_momentum_reach_study.py")); err != nil {
		root = filepath.Dir(root)
	}
	if _, err := os.Stat(filepath.Join(root, ".venv", "bin", "python3")); err != nil {
		t.Skip("no project virtualenv")
	}
	return root
}

func diMomReachRunStudy(t *testing.T) diMomReachStudyOut {
	t.Helper()
	root := diMomReachRepoRoot(t)
	out := t.TempDir()
	fx := filepath.Join(root, "backtest", "testdata", "di_momentum_reach")
	cmd := exec.Command(filepath.Join(root, ".venv", "bin", "python3"), filepath.Join(root, "backtest", "di_momentum_reach_study.py"), "run",
		"--manifest", filepath.Join(fx, "inputs_manifest.json"), "--protocol", filepath.Join(fx, "protocol.json"), "--out-dir", out)
	cmd.Dir = root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("study: %v\n%s", err, b)
	}
	a, err := os.ReadFile(filepath.Join(out, "artifact.json"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := os.ReadFile(filepath.Join(out, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	return diMomReachStudyOut{artifact: a, report: r}
}

func diMomReachMarshal(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func diMomReachRewrite(t *testing.T, raw []byte, rehashMeasurement, rehashBody bool, mutate func(top, body map[string]any)) []byte {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var top map[string]any
	if err := dec.Decode(&top); err != nil {
		t.Fatal(err)
	}
	body := top["body"].(map[string]any)
	mutate(top, body)
	if rehashMeasurement {
		msha := diMomentumSHA256Hex(diMomReachMarshal(t, body["measurement"]))
		body["measurement_sha256"] = msha
		for _, c := range body["cells"].([]any) {
			c.(map[string]any)["key"].(map[string]any)["measurement_sha256"] = msha
		}
	}
	bb := diMomReachMarshal(t, body)
	if rehashBody {
		top["content_sha256"] = diMomentumSHA256Hex(bb)
	}
	top["body"] = json.RawMessage(bb)
	return diMomReachMarshal(t, top)
}

func diMomReachWrite(t *testing.T, raw []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "reach.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func diMomReachLoad(t *testing.T, path string, read func(string, bool) (*diMomentumReachTable, error), timeout time.Duration) (*diMomentumReachHolder, *[]string) {
	t.Helper()
	h := newDIMomentumReachHolder()
	h.allowFixture = true
	if read != nil {
		h.read = read
	}
	var mu sync.Mutex
	logs := &[]string{}
	h.start(path, timeout, func(f string, a ...any) {
		mu.Lock()
		*logs = append(*logs, fmt.Sprintf(f, a...))
		mu.Unlock()
	})
	return h, logs
}

func diMomReachWaitState(t *testing.T, h *diMomentumReachHolder, want string) *diMomentumReachTable {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if state, table := h.snapshot(); state == want {
			return table
		}
		time.Sleep(5 * time.Millisecond)
	}
	state, _ := h.snapshot()
	t.Fatalf("reach holder state %q, want %q", state, want)
	return nil
}

func TestDIMomentumReachArtifactLoadAndRefusals(t *testing.T) {
	study := diMomReachRunStudy(t)
	table, err := parseDIMomentumReachArtifact(study.artifact, true)
	if err != nil {
		t.Fatalf("the study-built artifact must load: %v", err)
	}
	if len(table.cells) != 4 || table.ProvenanceKind != diMomentumReachProvenanceFixture {
		t.Fatalf("cells=%d provenance=%s", len(table.cells), table.ProvenanceKind)
	}
	if _, err := parseDIMomentumReachArtifact(study.artifact, false); err == nil || !strings.Contains(err.Error(), "fixture") {
		t.Fatalf("the production loader must refuse fixture evidence, got %v", err)
	}
	h, logs := diMomReachLoad(t, diMomReachWrite(t, study.artifact), nil, diMomentumReachLoadTimeout)
	diMomReachWaitState(t, h, diMomentumReachLoaded)
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "reach artifact loaded") {
		t.Fatalf("one load line, got %v", *logs)
	}

	firstCell := func(body map[string]any) map[string]any { return body["cells"].([]any)[0].(map[string]any) }
	cases := []struct {
		name   string
		raw    []byte
		path   string
		reason string
	}{
		{name: "unsupported version", raw: diMomReachRewrite(t, study.artifact, false, true, func(top, _ map[string]any) { top["version"] = 2 }), reason: "unsupported version"},
		{name: "content identity", raw: diMomReachRewrite(t, study.artifact, false, false, func(_, body map[string]any) { body["published_at_ms"] = json.Number("1796000000001") }), reason: "content identity mismatch"},
		{name: "unknown top field", raw: diMomReachRewrite(t, study.artifact, false, true, func(top, _ map[string]any) { top["extra"] = 1 }), reason: "malformed"},
		{name: "unknown cell field", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) { firstCell(body)["extra"] = 1 }), reason: "malformed body"},
		{name: "duplicate key", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
			body["cells"] = append(body["cells"].([]any), firstCell(body))
		}), reason: "duplicate key"},
		{name: "unknown measurement key", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
			firstCell(body)["key"].(map[string]any)["measurement_sha256"] = strings.Repeat("e", 64)
		}), reason: "another measurement protocol"},
		{name: "unsupported measurement", raw: diMomReachRewrite(t, study.artifact, true, true, func(_, body map[string]any) {
			body["measurement"].(map[string]any)["version"] = "di_momentum_reach.v2"
		}), reason: "unsupported measurement version"},
		{name: "measurement identity", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
			body["measurement"].(map[string]any)["seed"] = "other"
		}), reason: "measurement identity mismatch"},
		{name: "invalid dates", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) { body["expires_at_ms"] = body["published_at_ms"] }), reason: "invalid dates"},
		{name: "non-positive distance", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
			firstCell(body)["table"].([]any)[0].(map[string]any)["d"] = 0
		}), reason: "non-positive distance"},
		{name: "unordered table", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
			tb := firstCell(body)["table"].([]any)
			tb[0], tb[1] = tb[1], tb[0]
		}), reason: "unordered table"},
		{name: "count above determinate", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
			firstCell(body)["table"].([]any)[0].(map[string]any)["n"] = 100000
		}), reason: "outside 0.."},
		{name: "non-finite value", raw: diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
			firstCell(body)["supported_max_atr"] = json.Number("1e999")
		}), reason: "malformed body"},
		{name: "oversized", raw: append(append([]byte(nil), study.artifact...), bytes.Repeat([]byte(" "), diMomentumReachMaxBytes)...), reason: "oversized"},
		{name: "not a regular file", path: t.TempDir(), reason: "not a regular file"},
		{name: "missing file", path: filepath.Join(t.TempDir(), "absent.json"), reason: "unreadable"},
	}
	for _, c := range cases {
		path := c.path
		if path == "" {
			path = diMomReachWrite(t, c.raw)
		}
		h, logs := diMomReachLoad(t, path, nil, diMomentumReachLoadTimeout)
		diMomReachWaitState(t, h, diMomentumReachFailed)
		time.Sleep(10 * time.Millisecond)
		if len(*logs) != 1 || !strings.Contains((*logs)[0], c.reason) {
			t.Fatalf("%s: want exactly one log line naming %q, got %v", c.name, c.reason, *logs)
		}
		if h.loaded() != nil {
			t.Fatalf("%s: a refused artifact must not publish a table", c.name)
		}
	}

	release := make(chan struct{})
	slow := func(path string, allow bool) (*diMomentumReachTable, error) {
		<-release
		return readDIMomentumReachArtifact(path, allow)
	}
	h, logs = diMomReachLoad(t, diMomReachWrite(t, study.artifact), slow, 50*time.Millisecond)
	diMomReachWaitState(t, h, diMomentumReachFailed)
	close(release)
	time.Sleep(50 * time.Millisecond)
	if state, _ := h.snapshot(); state != diMomentumReachFailed || len(*logs) != 1 || !strings.Contains((*logs)[0], "within") {
		t.Fatalf("a load past its bound fails once and discards the late result: state %s logs %v", state, *logs)
	}

	var report struct {
		Lookups []struct {
			Key         diMomentumReachCellKey `json:"key"`
			Determinate int64                  `json:"determinate"`
			Levels      []struct {
				Num, Den int64
				D        *float64 `json:"d"`
				N        *int64   `json:"n"`
			} `json:"levels"`
			Shares []struct {
				DistanceATR float64 `json:"distance_atr"`
				N           *int64  `json:"n"`
			} `json:"shares"`
		} `json:"lookups"`
	}
	if err := json.Unmarshal(study.report, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Lookups) != len(table.cells) {
		t.Fatalf("report lookups %d, cells %d", len(report.Lookups), len(table.cells))
	}
	for _, lk := range report.Lookups {
		cell, ok := table.lookup(lk.Key)
		if !ok || cell.Counts.Full.Determinate != lk.Determinate {
			t.Fatalf("report cell %+v is not in the artifact", lk.Key)
		}
		for i, l := range lk.Levels {
			e, found := cell.levelFor(diMomentumReachRates[i][0], diMomentumReachRates[i][1])
			if found != (l.D != nil) || (found && (e.D != *l.D || e.N != *l.N)) {
				t.Fatalf("level %d/%d: Go %+v found=%v, study %v", l.Num, l.Den, e, found, l.D)
			}
		}
		for _, s := range lk.Shares {
			n, found := cell.shareAt(s.DistanceATR)
			if found != (s.N != nil) || (found && n != *s.N) {
				t.Fatalf("share at %g: Go %d found=%v, study %v", s.DistanceATR, n, found, s.N)
			}
		}
	}

	var okx diMomentumReachCellKey
	var hlDown diMomentumReachCellKey
	for k := range table.cells {
		if k.Venue == candleVenueOKX {
			okx = k
		}
		if k.Venue == candleVenueHyperliquid && k.Timeframe == "5m" && k.Direction == "down" {
			hlDown = k
		}
	}
	if okx.Venue == "" || hlDown.Venue == "" {
		t.Fatal("the fixture must publish an OKX research cell and a Hyperliquid 5m down cell")
	}
	asHL := okx
	asHL.Venue, asHL.Network = candleVenueHyperliquid, candleNetworkMainnet
	if c, ok := table.lookup(asHL); ok && c.Key.Venue == candleVenueOKX {
		t.Fatal("an OKX cell must never answer a Hyperliquid key")
	}

	bar := int64(1_796_432_100_000)
	calc := diMomentumCalc{FeedKey: feedKeyFor("ETH", "5m"), Result: diMomentumCalcResult{ATR: 10, Close: 1500, BarOpenMs: bar, BoundaryMs: bar + 300000,
		CalcVersion: hlDown.Signal.CalcVersion, ClosureRule: hlDown.Signal.ClosureRule, ATRPeriod: hlDown.Signal.ATRPeriod, ATRMethod: hlDown.Signal.ATRMethod, Rows: hlDown.Signal.Rows}}
	pos := diMomentumPositionCopy{PositionID: "p", Side: "long", Quantity: 1}
	now := time.UnixMilli(bar + 301000)
	if d, why := buildDIMomentumReachDraft(table, calc, diMomReachProfile, pos, nil, now); d == nil {
		t.Fatalf("the matching key must draft: %s", why)
	}
	other := func(name string, mut func(c *diMomentumCalc, p *DIMomentumProfile)) {
		c, p := calc, diMomReachProfile
		mut(&c, &p)
		if d, _ := buildDIMomentumReachDraft(table, c, p, pos, nil, now); d != nil {
			t.Fatalf("%s must not match a cell", name)
		}
	}
	other("network", func(c *diMomentumCalc, _ *DIMomentumProfile) { c.FeedKey.Host = hlTestnetURL })
	other("instrument class", func(c *diMomentumCalc, _ *DIMomentumProfile) { c.FeedKey.Namespace = "spot" })
	other("symbol", func(c *diMomentumCalc, _ *DIMomentumProfile) { c.FeedKey.Symbol = "BTC" })
	other("timeframe", func(c *diMomentumCalc, _ *DIMomentumProfile) { c.FeedKey.Timeframe = "30m" })
	other("period", func(_ *diMomentumCalc, p *DIMomentumProfile) { p.Period = 6 })
	other("threshold", func(_ *diMomentumCalc, p *DIMomentumProfile) { p.ADXThreshold = diMomThreshold(21) })
	other("closure rule", func(c *diMomentumCalc, _ *DIMomentumProfile) { c.Result.ClosureRule = "opening_time_fixed_duration" })
	other("atr method", func(c *diMomentumCalc, _ *DIMomentumProfile) { c.Result.ATRMethod = "wilder" })
	other("calculation version", func(c *diMomentumCalc, _ *DIMomentumProfile) { c.Result.CalcVersion = "di_momentum.v2" })
	other("zero ATR", func(c *diMomentumCalc, _ *DIMomentumProfile) { c.ReachReason = "the ATR is zero" })
	other("stale artifact", func(_ *diMomentumCalc, _ *DIMomentumProfile) { now = time.UnixMilli(table.ExpiresAtMs) })
}

type diMomReachRig struct {
	h     *diMomHarness
	study diMomReachStudyOut
	reach *diMomentumReachHolder
	table *diMomentumReachTable
	bars  []feedBar
}

func newDIMomReachRig(t *testing.T, strategies []StrategyConfig, study diMomReachStudyOut, artifact []byte) *diMomReachRig {
	t.Helper()
	db, tg := diMomBackends()
	h := newDIMomHarness(t, strategies, db, tg)
	prev := globalDIMomentumViews
	globalDIMomentumViews = h.views
	t.Cleanup(func() { globalDIMomentumViews = prev })
	h.views.bindRegistry(h.registry)
	h.cfg.Discord = DiscordConfig{DMChannels: map[string]string{"hyperliquid": "900000000000000001"}, Channels: map[string]string{"hyperliquid-paper": "700000000000000001"}}
	h.cfg.Telegram = TelegramConfig{DMChannels: map[string]string{"hyperliquid": "555"}, Channels: map[string]string{"hyperliquid-paper": "-1002"}}
	h.worker.deps.Notifier.ReloadConfig(h.cfg)
	rig := &diMomReachRig{h: h, study: study, bars: h.fx.bars["5m"]}
	if artifact == nil {
		artifact = study.artifact
	}
	rig.reach, _ = diMomReachLoad(t, diMomReachWrite(t, artifact), nil, diMomentumReachLoadTimeout)
	rig.table = diMomReachWaitState(t, rig.reach, diMomentumReachLoaded)
	h.worker.deps.Reach = rig.reach
	return rig
}

func (r *diMomReachRig) open(id, side string, oid int64, cutoffIdx int) {
	r.h.setPosition(id, &Position{TradePositionID: id + "-1", Side: side, Quantity: 1, AvgCost: 1500, StopLossOID: oid,
		OpenedAt: time.UnixMilli(diMomCutoff(r.bars, cutoffIdx) - 60000).UTC()})
}

func (r *diMomReachRig) setStops(i int) {
	r.h.mu.Lock()
	defer r.h.mu.Unlock()
	for _, s := range r.h.state.Strategies {
		if pos := s.Positions["ETH"]; pos != nil {
			if pos.Side == "long" {
				pos.StopLossTriggerPx = r.bars[i].Close * 0.997
			} else {
				pos.StopLossTriggerPx = r.bars[i].Close * 1.003
			}
		}
	}
}

func (r *diMomReachRig) warnings(prefix string) []diMomSend {
	ds, _ := r.h.discord.snapshot()
	ts, _ := r.h.telegram.snapshot()
	var out []diMomSend
	for _, s := range append(ds, ts...) {
		if strings.HasPrefix(s.Content, prefix) {
			out = append(out, s)
		}
	}
	return out
}

func (r *diMomReachRig) runUntil(t *testing.T, from int, prefixes ...string) int {
	t.Helper()
	for i := from; i < len(r.bars); i++ {
		r.setStops(i)
		r.h.cycle(diMomCutoff(r.bars, i))
		r.h.waitSettled()
		done := true
		for _, p := range prefixes {
			if len(r.warnings(p)) == 0 {
				done = false
			}
		}
		if done {
			return i
		}
	}
	t.Fatalf("no adverse warning for %v in the recorded frames", prefixes)
	return -1
}

func (r *diMomReachRig) statusViews(t *testing.T, token, header, id string) (int, []diMomentumProfileView, int, []diMomentumProfileView) {
	t.Helper()
	ss := NewStatusServer(r.h.state, &r.h.mu, token, r.h.cfg.Strategies, nil)
	ss.SetConfigContext("", r.h.cfg)
	req := httptest.NewRequest("GET", "/status", nil)
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	rec := httptest.NewRecorder()
	ss.handleStatus(rec, req)
	var st struct {
		Strategies map[string]struct {
			DIMomentum []diMomentumProfileView `json:"di_momentum"`
		} `json:"strategies"`
	}
	if rec.Code == http.StatusOK {
		if err := json.NewDecoder(rec.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
	}
	req2 := httptest.NewRequest("GET", "/api/strategies/"+id+"/status", nil)
	if header != "" {
		req2.Header.Set("Authorization", header)
	}
	rec2 := httptest.NewRecorder()
	ss.handleAPIStrategy(rec2, req2)
	var ui UIStrategyStatus
	if rec2.Code == http.StatusOK {
		if err := json.NewDecoder(rec2.Body).Decode(&ui); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, st.Strategies[id].DIMomentum, rec2.Code, ui.DIMomentum
}

func diMomReachOf(views []diMomentumProfileView, profile string) *diMomentumReachSnapshot {
	for _, v := range views {
		if v.Profile == profile {
			return v.Reach
		}
	}
	return nil
}

func diMomReachStoredPayload(t *testing.T, path, eventPrefix string) *diMomentumReachSnapshot {
	t.Helper()
	db := diMomentumRawFile(t, path)
	var payload string
	if err := db.QueryRow(`SELECT payload_json FROM di_momentum_reach_snapshots WHERE event_id LIKE ?`, eventPrefix+"%").Scan(&payload); err != nil {
		t.Fatalf("snapshot row: %v", err)
	}
	var s diMomentumReachSnapshot
	if err := json.Unmarshal([]byte(payload), &s); err != nil {
		t.Fatal(err)
	}
	return &s
}

func TestDIMomentumReachStudyArtifactThroughWorker(t *testing.T) {
	strategies := []StrategyConfig{
		diMomStrategy("hl-long", "live", "", diMomReachProfile),
		diMomStrategy("hl-short", "paper", "", diMomReachProfile),
	}
	r := newDIMomReachRig(t, strategies, diMomReachRunStudy(t), nil)
	r.h.cycle(diMomCutoff(r.bars, 30))
	r.open("hl-long", "long", 11, 31)
	r.open("hl-short", "short", 0, 31)
	longPrefix, shortPrefix := "Momentum warning (LIVE): hl-long", "Momentum warning (PAPER): hl-short"

	seen := map[string]bool{}
	for i := 31; i < len(r.bars) && len(seen) < 2; i++ {
		r.setStops(i)
		r.h.cycle(diMomCutoff(r.bars, i))
		r.h.waitSettled()
		for _, c := range []struct {
			id, prefix, dir, kind, db string
			dm                        bool
		}{{"hl-long", longPrefix, "down", "exchange_confirmed", r.h.cfg.DBFile, true}, {"hl-short", shortPrefix, "up", "paper_trigger", r.h.cfg.PaperDBFile, false}} {
			sends := r.warnings(c.prefix)
			if seen[c.id] || len(sends) == 0 {
				continue
			}
			seen[c.id] = true
			if len(sends) != 2 || sends[0].Content != sends[1].Content || sends[0].DM != c.dm {
				t.Fatalf("%s: one identical warning per approved destination, got %+v", c.id, sends)
			}
			code, sv, code2, uv := r.statusViews(t, "tok", "Bearer tok", c.id)
			a, b := diMomReachOf(sv, "5m_5"), diMomReachOf(uv, "5m_5")
			if code != 200 || code2 != 200 || a == nil || b == nil || !reflect.DeepEqual(a, b) {
				t.Fatalf("%s: both authenticated views must carry the same reach block: %d %d %+v %+v", c.id, code, code2, a, b)
			}
			if a.Direction != c.dir || a.ArtifactSHA256 != r.table.SHA256 || a.Identity.Symbol != "ETH" || a.Identity.Timeframe != "5m" || len(a.Levels) == 0 {
				t.Fatalf("%s: reach block %+v", c.id, a)
			}
			if a.Stop.Kind != c.kind {
				t.Fatalf("%s: the stop row must come from the %s stop: %+v", c.id, c.kind, a.Stop)
			}
			if !strings.HasSuffix(sends[0].Content, "\n"+formatDIMomentumReachLines(a)) {
				t.Fatalf("%s: the sent text and the status views must format the same committed values:\n%s\n---\n%s", c.id, sends[0].Content, formatDIMomentumReachLines(a))
			}
			if stored := diMomReachStoredPayload(t, c.db, a.EventID); !reflect.DeepEqual(stored, a) {
				t.Fatalf("%s: stored %+v, shown %+v", c.id, stored, a)
			}
			for _, l := range a.Levels {
				want := a.AnchorClose - l.DistanceATR*a.ATR
				if c.dir == "up" {
					want = a.AnchorClose + l.DistanceATR*a.ATR
				}
				if l.Price != want {
					t.Fatalf("%s: level price %g, want %g", c.id, l.Price, want)
				}
			}
			if code, sv, code2, uv := r.statusViews(t, "", "", c.id); code != 200 || code2 != 200 || diMomReachOf(sv, "5m_5") != nil || diMomReachOf(uv, "5m_5") != nil {
				t.Fatalf("%s: with no status token both views must omit reach", c.id)
			}
			for _, hdr := range []string{"", "Bearer wrong"} {
				if code, sv, code2, uv := r.statusViews(t, "tok", hdr, c.id); code != 401 || code2 != 401 || sv != nil || uv != nil {
					t.Fatalf("%s: header %q must get 401 from both views, got %d %d", c.id, hdr, code, code2)
				}
			}
			before := *a
			r.h.mu.Lock()
			r.h.state.Strategies[c.id].Positions["ETH"].StopLossTriggerPx *= 1.5
			r.h.mu.Unlock()
			_, sv, _, _ = r.statusViews(t, "tok", "Bearer tok", c.id)
			if now := diMomReachOf(sv, "5m_5"); now != nil && !reflect.DeepEqual(now.Stop, before.Stop) {
				t.Fatalf("%s: a later stop change must not alter the recorded stop row", c.id)
			}
		}
	}
	if len(seen) != 2 {
		t.Fatalf("the recorded frames must give an adverse warning for a long and a short, got %v", seen)
	}
	for _, path := range []string{r.h.cfg.DBFile, r.h.cfg.PaperDBFile} {
		if n := diMomentumCount(t, diMomentumRawFile(t, path), `SELECT COUNT(*) FROM di_momentum_events WHERE kind = 'adverse' AND event_id NOT IN (SELECT event_id FROM di_momentum_reach_snapshots)`); n != 0 {
			t.Fatalf("%s: %d adverse events have no snapshot", path, n)
		}
	}
}

func TestDIMomentumReachBaseWarningFallbacks(t *testing.T) {
	study := diMomReachRunStudy(t)
	unmatched := diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
		for _, c := range body["cells"].([]any) {
			c.(map[string]any)["key"].(map[string]any)["symbol"] = "BTC"
		}
	})
	stale := diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
		body["published_at_ms"] = json.Number("1700000000000")
		body["expires_at_ms"] = json.Number("1700000000001")
	})
	childEdit := func(edit func(m map[string]any)) func(ctx context.Context, stdin []byte) ([]byte, error) {
		return func(ctx context.Context, stdin []byte) ([]byte, error) {
			out, err := runDIMomentumChild(ctx, stdin)
			if err != nil {
				return out, err
			}
			var doc map[string]any
			if err := json.Unmarshal(out, &doc); err != nil {
				return out, err
			}
			for _, res := range doc["results"].([]any) {
				edit(res.(map[string]any))
			}
			return json.Marshal(doc)
		}
	}
	release := make(chan struct{})
	cases := []struct {
		name  string
		setup func(r *diMomReachRig)
	}{
		{"absent", func(r *diMomReachRig) { r.h.worker.deps.Reach = nil }},
		{"pending", func(r *diMomReachRig) {
			h, _ := diMomReachLoad(t, diMomReachWrite(t, study.artifact), func(p string, a bool) (*diMomentumReachTable, error) {
				<-release
				return readDIMomentumReachArtifact(p, a)
			}, time.Minute)
			r.h.worker.deps.Reach = h
		}},
		{"malformed", func(r *diMomReachRig) {
			h, _ := diMomReachLoad(t, diMomReachWrite(t, []byte("{not json")), nil, time.Second)
			diMomReachWaitState(t, h, diMomentumReachFailed)
			r.h.worker.deps.Reach = h
		}},
		{"unreadable", func(r *diMomReachRig) {
			h, _ := diMomReachLoad(t, filepath.Join(t.TempDir(), "missing.json"), nil, time.Second)
			diMomReachWaitState(t, h, diMomentumReachFailed)
			r.h.worker.deps.Reach = h
		}},
		{"stale", func(r *diMomReachRig) {
			h, _ := diMomReachLoad(t, diMomReachWrite(t, stale), nil, time.Second)
			diMomReachWaitState(t, h, diMomentumReachLoaded)
			r.h.worker.deps.Reach = h
		}},
		{"unmatched", func(r *diMomReachRig) {
			h, _ := diMomReachLoad(t, diMomReachWrite(t, unmatched), nil, time.Second)
			diMomReachWaitState(t, h, diMomentumReachLoaded)
			r.h.worker.deps.Reach = h
		}},
		{"zero ATR", func(r *diMomReachRig) { r.h.worker.deps.RunPython = childEdit(func(m map[string]any) { m["atr"] = 0 }) }},
		{"invalid close", func(r *diMomReachRig) {
			r.h.worker.deps.RunPython = childEdit(func(m map[string]any) { m["close"] = m["close"].(float64) + 1 })
		}},
	}
	for _, c := range cases {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			r := newDIMomReachRig(t, []StrategyConfig{diMomStrategy("hl-long", "live", "", diMomReachProfile)}, study, study.artifact)
			c.setup(r)
			r.h.cycle(diMomCutoff(r.bars, 30))
			r.open("hl-long", "long", 11, 31)
			i := r.runUntil(t, 31, "Momentum warning (LIVE): hl-long")
			sends := r.warnings("Momentum warning (LIVE): hl-long")
			if len(sends) != 2 || strings.Contains(sends[0].Content, "Past reach") || !strings.HasSuffix(sends[0].Content, "Advisory only: no order, stop or size was changed.") {
				t.Fatalf("want the base warning once per destination, got %+v", sends)
			}
			if n := diMomReachSnapshotRows(t, diMomentumRawFile(t, r.h.cfg.DBFile)); n != 0 {
				t.Fatalf("a base-only warning wrote %d snapshots", n)
			}
			if _, sv, _, _ := r.statusViews(t, "tok", "Bearer tok", "hl-long"); diMomReachOf(sv, "5m_5") != nil {
				t.Fatal("no reach rows may display for a base-only warning")
			}
			if c.name == "pending" {
				close(release)
				diMomReachWaitState(t, r.h.worker.deps.Reach, diMomentumReachLoaded)
				r.h.cycle(diMomCutoff(r.bars, i))
				if i+1 < len(r.bars) {
					r.h.cycle(diMomCutoff(r.bars, i+1))
				}
				r.h.waitSettled()
				if _, sv, _, _ := r.statusViews(t, "tok", "Bearer tok", "hl-long"); diMomReachOf(sv, "5m_5") != nil {
					t.Fatal("a later load must not enrich an earlier base-only event")
				}
				if n := diMomReachSnapshotRows(t, diMomentumRawFile(t, r.h.cfg.DBFile)); n != 0 {
					t.Fatalf("a later load added %d snapshot rows to an existing event", n)
				}
			}
		})
	}
}

func TestDIMomentumReachLifecycleRaces(t *testing.T) {
	strategies := func() []StrategyConfig {
		return []StrategyConfig{diMomStrategy("hl-long", "live", "", diMomReachProfile)}
	}
	study := diMomReachRunStudy(t)
	warnBar := -1
	t.Run("expiry_restart_replacement_disable", func(t *testing.T) {
		r := newDIMomReachRig(t, strategies(), study, nil)
		r.h.cycle(diMomCutoff(r.bars, 30))
		r.open("hl-long", "long", 11, 31)
		i := r.runUntil(t, 31, "Momentum warning (LIVE): hl-long")
		reachNow := func() *diMomentumReachSnapshot {
			_, sv, _, _ := r.statusViews(t, "tok", "Bearer tok", "hl-long")
			return diMomReachOf(sv, "5m_5")
		}
		shown := reachNow()
		if shown == nil {
			t.Fatal("the warning's reach rows must display")
		}
		r.h.mu.RLock()
		pos := *r.h.state.Strategies["hl-long"].Positions["ETH"]
		r.h.mu.RUnlock()
		if v := r.h.views.strategyViewsAt("hl-long", &pos, time.UnixMilli(shown.ArtifactExpiresAtMs), true); diMomReachOf(v, "5m_5") != nil {
			t.Fatal("expired rows must be suppressed at readout with no new cycle")
		}
		if v := r.h.views.strategyViewsAt("hl-long", &pos, time.Now(), true); diMomReachOf(v, "5m_5") == nil {
			t.Fatal("the same readout before expiry keeps the rows")
		}

		sentBefore := len(r.warnings("Momentum"))
		restart := func(holder *diMomentumReachHolder) *diMomentumWorker {
			reg := newDIMomentumRegistry(r.h.cfg)
			r.h.registry = reg
			r.h.views.bindRegistry(reg)
			r.h.views.clearKeys([]diMomentumProfileKey{{StrategyID: "hl-long", Profile: "5m_5"}})
			w := newDIMomentumWorker(diMomentumDeps{Mu: &r.h.mu, State: r.h.state, Config: r.h.cfg, Store: newDIMomentumStore(r.h.store),
				Notifier: r.h.worker.deps.Notifier, Delivery: r.h.worker.deps.Delivery, Registry: reg, Views: r.h.views, Reach: holder, Now: func() time.Time { return r.h.now },
				RunPython: runDIMomentumChild, Logf: r.h.worker.deps.Logf})
			r.h.worker = w
			return w
		}
		restart(r.reach)
		r.h.cycle(diMomCutoff(r.bars, i))
		r.h.waitSettled()
		if got := reachNow(); got == nil || !reflect.DeepEqual(got, shown) {
			t.Fatalf("restart with the same artifact restores the committed rows: %+v", got)
		}
		replaced := diMomReachRewrite(t, r.study.artifact, false, true, func(_, body map[string]any) {
			body["provenance"].(map[string]any)["label"] = "replaced"
		})
		other, _ := diMomReachLoad(t, diMomReachWrite(t, replaced), nil, time.Second)
		diMomReachWaitState(t, other, diMomentumReachLoaded)
		restart(other)
		r.h.cycle(diMomCutoff(r.bars, i))
		r.h.waitSettled()
		if got := reachNow(); got != nil {
			t.Fatal("restart with a replaced artifact must not restore the rows")
		}
		if n := len(r.warnings("Momentum")); n != sentBefore {
			t.Fatalf("restarts resent %d messages", n-sentBefore)
		}

		restart(r.reach)
		r.h.cycle(diMomCutoff(r.bars, i))
		if reachNow() == nil {
			t.Fatal("rows restore again with the original artifact")
		}
		r.h.worker.deps.Hook = func(stage string, key diMomentumProfileKey) {
			if stage == "before_recheck" {
				r.h.mu.Lock()
				r.h.state.Strategies["hl-long"].Positions["ETH"].TradePositionID = "hl-long-2"
				r.h.mu.Unlock()
			}
		}
		r.h.cycle(diMomCutoff(r.bars, i+1))
		r.h.worker.deps.Hook = nil
		if reachNow() != nil {
			t.Fatal("a position replaced during delayed work must not keep the overlay")
		}

		r.h.mu.Lock()
		r.h.cfg.Strategies[0].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: false, Profiles: []DIMomentumProfile{diMomReachProfile}}
		r.h.views.clearKeys(r.h.registry.rebuild(r.h.cfg))
		r.h.mu.Unlock()
		if _, sv, _, _ := r.statusViews(t, "tok", "Bearer tok", "hl-long"); len(sv) != 0 {
			t.Fatalf("disable clears the views: %+v", sv)
		}
	})
	t.Run("reload_race", func(t *testing.T) {
		rl := newDIMomReachRig(t, strategies(), study, nil)
		rl.h.cycle(diMomCutoff(rl.bars, 30))
		rl.open("hl-long", "long", 11, 31)
		k := rl.runUntil(t, 31, "Momentum warning (LIVE): hl-long")
		if _, sv, _, _ := rl.statusViews(t, "tok", "Bearer tok", "hl-long"); diMomReachOf(sv, "5m_5") == nil {
			t.Fatal("the warning's reach rows must display before the reload race")
		}
		rl.h.worker.deps.Hook = func(stage string, key diMomentumProfileKey) {
			if stage == "child" {
				rl.h.mu.Lock()
				rl.h.cfg.Strategies[0].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: true, Profiles: []DIMomentumProfile{{Name: "5m_5", Timeframe: "5m", Period: 5, ADXThreshold: diMomThreshold(21)}}}
				rl.h.views.clearKeys(rl.h.registry.rebuild(rl.h.cfg))
				rl.h.mu.Unlock()
			}
		}
		rl.h.cycle(diMomCutoff(rl.bars, k))
		rl.h.worker.deps.Hook = nil
		if _, sv, _, _ := rl.statusViews(t, "tok", "Bearer tok", "hl-long"); diMomReachOf(sv, "5m_5") != nil {
			t.Fatal("a reload while work is queued must not restore an obsolete overlay")
		}
	})
	t.Run("recovery_and_flat", func(t *testing.T) {
		r2 := newDIMomReachRig(t, strategies(), study, nil)
		r2.h.cycle(diMomCutoff(r2.bars, 30))
		r2.open("hl-long", "long", 11, 31)
		j := r2.runUntil(t, 31, "Momentum warning (LIVE): hl-long")
		warnBar = j
		recovered := false
		for k := j + 1; k < len(r2.bars) && !recovered; k++ {
			r2.h.cycle(diMomCutoff(r2.bars, k))
			r2.h.waitSettled()
			if len(r2.warnings("Momentum recovery (LIVE): hl-long")) > 0 {
				recovered = true
				if _, sv, _, _ := r2.statusViews(t, "tok", "Bearer tok", "hl-long"); diMomReachOf(sv, "5m_5") != nil {
					t.Fatal("recovery clears the rows")
				}
			} else if _, sv, _, _ := r2.statusViews(t, "tok", "Bearer tok", "hl-long"); diMomReachOf(sv, "5m_5") == nil && sv[0].State == diMomentumStateAgainst {
				t.Fatal("the rows stay while the same adverse transition is active")
			}
		}
		if !recovered {
			t.Fatal("the recorded frames must recover after the warning")
		}
		r2.h.setPosition("hl-long", nil)
		r2.h.cycle(diMomCutoff(r2.bars, len(r2.bars)-1))
		if _, sv, _, _ := r2.statusViews(t, "tok", "Bearer tok", "hl-long"); len(sv) != 0 {
			t.Fatal("flat clears the views")
		}
	})
	t.Run("expiry_before_handoff", func(t *testing.T) {
		if warnBar < 0 {
			t.Fatal("the recovery subtest must find the warning bar first")
		}
		raw, err := os.ReadFile(filepath.Join(diMomReachRepoRoot(t), "scheduler", "testdata", "di_momentum", "ETH_5m.json"))
		if err != nil {
			t.Fatal(err)
		}
		var candles []diMomCandle
		if err := json.Unmarshal(raw, &candles); err != nil {
			t.Fatal(err)
		}
		expires := candles[warnBar].T + 300000 + 2000
		short := diMomReachRewrite(t, study.artifact, false, true, func(_, body map[string]any) {
			body["expires_at_ms"] = json.Number(fmt.Sprint(expires))
		})
		r := newDIMomReachRig(t, strategies(), study, short)
		r.h.cycle(diMomCutoff(r.bars, 30))
		r.open("hl-long", "long", 11, 31)
		r.h.worker.deps.Hook = func(stage string, key diMomentumProfileKey) {
			if stage == "before_handoff" {
				r.h.now = time.UnixMilli(expires)
			}
		}
		if got := r.runUntil(t, 31, "Momentum warning (LIVE): hl-long"); got != warnBar {
			t.Fatalf("warning bar %d, want %d", got, warnBar)
		}
		sends := r.warnings("Momentum warning (LIVE): hl-long")
		if len(sends) != 2 || strings.Contains(sends[0].Content, "Past reach") {
			t.Fatalf("rows that expire before handoff: want the base text once per destination, got %+v", sends)
		}
		live := diMomentumRawFile(t, r.h.cfg.DBFile)
		if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'delivered' AND detail LIKE '%expired before handoff%'`); n != 2 {
			t.Fatalf("each single attempt must record the base-text fallback, got %d", n)
		}
		if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_events e JOIN di_momentum_reach_snapshots s ON s.event_id = e.event_id WHERE e.message LIKE '%Past reach%'`); n != 1 {
			t.Fatalf("the original event evidence stays, got %d", n)
		}
	})
}
