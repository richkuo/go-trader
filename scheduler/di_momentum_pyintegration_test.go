//go:build pyintegration

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"trading-scheduler/internal/notifybroker"
)

type diMomCandle struct {
	T  int64  `json:"t"`
	TC int64  `json:"T"`
	O  string `json:"o"`
	H  string `json:"h"`
	L  string `json:"l"`
	C  string `json:"c"`
	V  string `json:"v"`
}

func diMomLoadCandles(t *testing.T, tf string) []feedBar {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("scheduler", "testdata", "di_momentum", "ETH_"+tf+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var cs []diMomCandle
	if err := json.Unmarshal(raw, &cs); err != nil {
		t.Fatal(err)
	}
	f := func(s string) float64 {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	out := make([]feedBar, 0, len(cs))
	for _, c := range cs {
		out = append(out, feedBar{OpenMs: c.T, CloseMs: c.TC, HasClose: true, Open: f(c.O), High: f(c.H), Low: f(c.L), Close: f(c.C), Volume: f(c.V)})
	}
	return out
}

func diMomBarsAt(all []feedBar, intervalMs, cutoffMs int64) []feedBar {
	var out []feedBar
	for _, b := range all {
		switch {
		case b.OpenMs+intervalMs <= cutoffMs:
			out = append(out, b)
		case b.OpenMs <= cutoffMs:
			forming := b
			forming.HasClose = false
			out = append(out, forming)
		}
	}
	return out
}

type diMomFixture struct {
	bars map[string][]feedBar
}

func (fx diMomFixture) snapshot(cutoffMs int64, symbols ...string) *marketSnapshot {
	snap := &marketSnapshot{SealedAt: time.UnixMilli(cutoffMs).UTC(), keys: make(map[marketFeedKey]*marketSnapshotKey)}
	for _, sym := range symbols {
		for tf, all := range fx.bars {
			interval, _ := hlCandleIntervalMs(tf)
			bars := diMomBarsAt(all, interval, cutoffMs)
			key := feedKeyFor(sym, tf)
			snap.keys[key] = &marketSnapshotKey{Key: key, IntervalMs: interval, Bars: bars,
				Readiness: feedKeyReadiness{Key: key, Ready: true, Required: len(bars), Bars: len(bars)}}
		}
	}
	return snap
}

type diMomSend struct {
	Backend string
	Dest    string
	DM      bool
	Content string
}

type diMomFakeNotifier struct {
	name      string
	mu        sync.Mutex
	outcome   string
	refuse    string
	hold      chan struct{}
	sends     []diMomSend
	broadcast int
}

func (f *diMomFakeNotifier) SendMessage(string, string) error {
	f.mu.Lock()
	f.broadcast++
	f.mu.Unlock()
	return nil
}
func (f *diMomFakeNotifier) SendDM(string, string) error { return f.SendMessage("", "") }
func (f *diMomFakeNotifier) AskDM(string, string, time.Duration) (string, error) {
	return "", errors.New("unused")
}
func (f *diMomFakeNotifier) Close() {}
func (f *diMomFakeNotifier) sendOnce(ctx context.Context, dest string, dm bool, content string) notifybroker.SendOnceResponse {
	f.mu.Lock()
	f.sends = append(f.sends, diMomSend{Backend: f.name, Dest: dest, DM: dm, Content: content})
	outcome, hold := f.outcome, f.hold
	if f.refuse != "" && strings.Contains(content, f.refuse) {
		outcome = notifybroker.SendOutcomeFailed
	}
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeUnknown, Detail: ctx.Err().Error()}
		}
	}
	if outcome != "" {
		return notifybroker.SendOnceResponse{Outcome: outcome, Detail: "fake " + outcome}
	}
	return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeDelivered}
}
func (f *diMomFakeNotifier) snapshot() ([]diMomSend, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]diMomSend(nil), f.sends...), f.broadcast
}

type diMomHarness struct {
	t        *testing.T
	cfg      *Config
	state    *AppState
	mu       sync.RWMutex
	store    *StateStore
	worker   *diMomentumWorker
	registry *diMomentumRegistry
	views    *diMomentumViewStore
	discord  *diMomFakeNotifier
	telegram *diMomFakeNotifier
	fx       diMomFixture
	now      time.Time
	logs     []string
	logMu    sync.Mutex
	children []int
	engine   diMomentumEngineSelection
}

func diMomRepoRoot(t *testing.T) {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	fx := filepath.Join(root, "scheduler", "testdata", "di_momentum")
	if _, err := os.Stat(filepath.Join(root, ".venv", "bin", "python3")); err != nil {
		t.Skip("no project virtualenv")
	}
	t.Chdir(root)
	if _, err := os.Stat(fx); err != nil {
		t.Fatal(err)
	}
}

func diMomThreshold(v float64) *float64 { return &v }

func diMomStrategy(id, mode, source string, profiles ...DIMomentumProfile) StrategyConfig {
	return StrategyConfig{ID: id, Type: "perps", Platform: "hyperliquid", Script: hyperliquidCheckScript,
		Args: []string{"sma", "ETH", "5m", "--mode=" + mode}, PaperSource: source,
		DIMomentumAlert: &DIMomentumAlertConfig{Enabled: true, Profiles: profiles}}
}

var (
	diMomProfile5m  = DIMomentumProfile{Name: "5m_24", Timeframe: "5m", Period: 24, ADXThreshold: diMomThreshold(20)}
	diMomProfile30m = DIMomentumProfile{Name: "30m_28", Timeframe: "30m", Period: 28, ADXThreshold: diMomThreshold(18)}
)

func newDIMomHarness(t *testing.T, strategies []StrategyConfig, discord, telegram notifierBackend) *diMomHarness {
	t.Helper()
	dir := t.TempDir()
	return newDIMomHarnessFor(t, &Config{
		DBFile: filepath.Join(dir, "live.db"), PaperDBFile: filepath.Join(dir, "paper.db"),
		PaperSources: []PaperSourceConfig{{ID: "src", DBFile: filepath.Join(dir, "src.db")}, {ID: "nod", DBFile: filepath.Join(dir, "nod.db")}},
		MarketFeed:   marketFeedWebsocket, Strategies: strategies,
	}, discord, telegram)
}

func newDIMomHarnessFor(t *testing.T, cfg *Config, discord, telegram notifierBackend) *diMomHarness {
	t.Helper()
	diMomRepoRoot(t)
	strategies := cfg.Strategies
	h := &diMomHarness{t: t, discord: discord.notifier.(*diMomFakeNotifier), telegram: telegram.notifier.(*diMomFakeNotifier)}
	h.fx = diMomFixture{bars: map[string][]feedBar{"5m": diMomLoadCandles(t, "5m"), "30m": diMomLoadCandles(t, "30m")}}
	h.cfg = cfg
	h.store = openSplitStore(t, h.cfg)
	h.state = NewAppState()
	for _, sc := range strategies {
		h.state.Strategies[sc.ID] = &StrategyState{ID: sc.ID, Type: sc.Type, Platform: sc.Platform, Cash: 1000, InitialCapital: 1000,
			Positions: map[string]*Position{}, OptionPositions: map[string]*OptionPosition{}}
	}
	notifier := NewMultiNotifier(discord, telegram)
	notifier.ReloadConfig(h.cfg)
	h.registry = newDIMomentumRegistry(h.cfg)
	h.views = newDIMomentumViewStore()
	child := diMomComparedChild(t)
	h.worker = newDIMomentumWorker(diMomentumDeps{
		Mu: &h.mu, State: h.state, Config: h.cfg, Store: newDIMomentumStore(h.store), Notifier: notifier, Delivery: newAlertDeliveryService(h.logf),
		Registry: h.registry, Views: h.views, Now: func() time.Time { return h.now },
		RunPython: func(ctx context.Context, stdin []byte) ([]byte, error) {
			var env struct {
				Jobs []json.RawMessage `json:"jobs"`
			}
			_ = json.Unmarshal(stdin, &env)
			h.children = append(h.children, len(env.Jobs))
			return child(ctx, stdin)
		},
		Logf: h.logf,
	})
	t.Cleanup(h.worker.deps.Delivery.stop)
	return h
}

func (h *diMomHarness) logf(format string, a ...any) {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	h.logs = append(h.logs, strings.ReplaceAll(fmt.Sprintf(format, a...), "\n", " "))
}

func (h *diMomHarness) logged(needle string) int {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	n := 0
	for _, line := range h.logs {
		if strings.Contains(line, needle) {
			n++
		}
	}
	return n
}

func (h *diMomHarness) setPosition(id string, pos *Position) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.state.Strategies[id]
	if pos == nil {
		delete(s.Positions, "ETH")
		return
	}
	pos.Symbol = "ETH"
	s.Positions["ETH"] = pos
}

func (h *diMomHarness) cycle(cutoffMs int64) {
	h.t.Helper()
	h.now = time.UnixMilli(cutoffMs + 1000).UTC()
	evaluated := make(map[string]bool)
	for _, sc := range h.cfg.Strategies {
		evaluated[sc.ID] = true
	}
	h.mu.Lock()
	items := captureDIMomentumItems(h.cfg, h.state, evaluated, map[string]float64{"ETH": 1500}, nil, h.registry)
	h.mu.Unlock()
	snap := h.fx.snapshot(cutoffMs, "ETH")
	frames, cut := buildDIMomentumFrames(items, diMomentumFrameSource{Snapshot: snap}, time.Now)
	h.worker.process(context.Background(), diMomentumJob{CutoffMs: cut, Engine: h.engine, Items: items, Frames: frames})
}

func (h *diMomHarness) waitSettled() {
	h.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		pending := 0
		paths := []string{h.cfg.DBFile, h.cfg.PaperDBFile}
		for _, ps := range h.cfg.PaperSources {
			paths = append(paths, ps.DBFile)
		}
		for _, path := range paths {
			db := diMomentumRawFile(h.t, path)
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'reserved'`).Scan(&n); err == nil {
				pending += n
			}
		}
		if pending == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatal("attempts stayed reserved")
}

func (h *diMomHarness) view(id, profile string) (diMomentumProfileView, bool) {
	for _, v := range h.views.strategyViews(id) {
		if v.Profile == profile {
			return v, true
		}
	}
	return diMomentumProfileView{}, false
}

func diMomCutoff(bars []feedBar, i int) int64 {
	return bars[i].OpenMs + 300000
}

func diMomBackends() (notifierBackend, notifierBackend) {
	d := &diMomFakeNotifier{name: "discord"}
	tg := &diMomFakeNotifier{name: "telegram"}
	return notifierBackend{notifier: d, service: "discord"}, notifierBackend{notifier: tg, plainText: true, service: "telegram"}
}

func diMomWithEachEngine(t *testing.T, run func(t *testing.T, engine diMomentumEngineSelection)) {
	t.Helper()
	for _, engine := range []diMomentumEngineSelection{diMomPython, diMomGo} {
		t.Run(engine.Mode, func(t *testing.T) { run(t, engine) })
	}
}

func TestDIMomentumRecordedFramesLongShortAndTransitions(t *testing.T) {
	diMomWithEachEngine(t, diMomRecordedFrames)
	t.Run("a real scheduler with both engines", diMomEngineDaemon)
}

func diMomRecordedFrames(t *testing.T, engine diMomentumEngineSelection) {
	db, tg := diMomBackends()
	strategies := []StrategyConfig{
		diMomStrategy("hl-long", "live", "", diMomProfile5m, diMomProfile30m),
		diMomStrategy("hl-short", "paper", "", diMomProfile5m),
		diMomStrategy("hl-flat", "live", "", diMomProfile5m),
		diMomStrategy("hl-noid", "live", "", diMomProfile5m),
		diMomStrategy("hl-late", "live", "", diMomProfile5m),
	}
	prevViews := globalDIMomentumViews
	globalDIMomentumViews = newDIMomentumViewStore()
	t.Cleanup(func() { globalDIMomentumViews = prevViews })
	h := newDIMomHarness(t, strategies, db, tg)
	h.engine = engine
	h.views = globalDIMomentumViews
	h.worker.deps.Views = globalDIMomentumViews
	h.cfg.Discord = DiscordConfig{DMChannels: map[string]string{"hyperliquid": "900000000000000001"}, Channels: map[string]string{"hyperliquid-paper": "700000000000000001"}}
	h.cfg.Telegram = TelegramConfig{DMChannels: map[string]string{"hyperliquid": "555"}, Channels: map[string]string{}}
	h.worker.deps.Notifier.ReloadConfig(h.cfg)
	bars := h.fx.bars["5m"]

	h.setPosition("hl-short", &Position{TradePositionID: "short-1", Side: "short", Quantity: 2, AvgCost: 1500, OpenedAt: time.UnixMilli(diMomCutoff(bars, 70)).UTC(), StopLossTriggerPx: 1600})
	h.cycle(diMomCutoff(bars, 76))
	if v, ok := h.view("hl-short", "5m_24"); !ok || v.State != diMomentumStateNeutral {
		t.Fatalf("short at bar 76: want neutral, got %+v", v)
	}

	open := time.UnixMilli(diMomCutoff(bars, 77) - 60000).UTC()
	h.setPosition("hl-long", &Position{TradePositionID: "long-1", Side: "long", Quantity: 1.5, AvgCost: 1500, OpenedAt: open, StopLossTriggerPx: 1400})
	h.setPosition("hl-noid", &Position{Side: "long", Quantity: 1, AvgCost: 1500, OpenedAt: open})
	h.setPosition("hl-late", &Position{TradePositionID: "late-1", Side: "long", Quantity: 1, AvgCost: 1500, OpenedAt: time.UnixMilli(diMomCutoff(bars, 77) + 60000).UTC()})
	h.cycle(diMomCutoff(bars, 77))
	h.cycle(diMomCutoff(bars, 77))
	h.waitSettled()

	long, ok := h.view("hl-long", "5m_24")
	if !ok || long.State != diMomentumStateAgainst || long.Direction != "down" || long.ADX == nil || *long.ADX <= 20 {
		t.Fatalf("long at bar 77: want against (down, ADX above 20), got %+v", long)
	}
	if long.Symbol != "ETH" || long.Mark != 1500 {
		t.Fatalf("long view must name the args coin and its mark, got symbol %q mark %v", long.Symbol, long.Mark)
	}
	if long.Stop != nil {
		t.Fatalf("a live stop with no exchange order id must be omitted, got %+v", long.Stop)
	}
	if v, ok := h.view("hl-long", "30m_28"); !ok || v.ADX == nil || v.State != diMomentumStateUnavailable || !strings.Contains(v.Reason, "since the position opened") {
		t.Fatalf("30m_28 before a 30m bar closes after the open: want unavailable with values, got %+v", v)
	}
	if v, ok := h.view("hl-short", "5m_24"); !ok || v.State != diMomentumStateWith || v.Stop == nil || v.Stop.Kind != "paper_trigger" || v.Stop.DistancePct == nil {
		t.Fatalf("short at bar 77: want with and a labelled paper stop, got %+v", v)
	}
	if _, ok := h.view("hl-flat", "5m_24"); ok {
		t.Fatal("a flat strategy must publish no result")
	}
	if v, ok := h.view("hl-noid", "5m_24"); !ok || v.State != diMomentumStateUnavailable {
		t.Fatalf("missing position id: want unavailable, got %+v", v)
	}
	if v, ok := h.view("hl-late", "5m_24"); !ok || v.State != diMomentumStateUnavailable || !strings.Contains(v.Reason, "since the position opened") {
		t.Fatalf("bar closed before the open: want unavailable, got %+v", v)
	}

	h.expectStatus(map[string]string{"hl-long/5m_24": "against", "hl-long/30m_28": "unavailable", "hl-short/5m_24": "with", "hl-noid/5m_24": "unavailable"})

	ds, dBroadcast := h.discord.snapshot()
	ts, tBroadcast := h.telegram.snapshot()
	if len(ds) != 1 || len(ts) != 1 || dBroadcast != 0 || tBroadcast != 0 {
		t.Fatalf("one adverse alert per approved destination: discord=%+v telegram=%+v broadcasts=%d/%d", ds, ts, dBroadcast, tBroadcast)
	}
	if !ds[0].DM || ds[0].Dest != "900000000000000001" || ts[0].Dest != "555" {
		t.Fatalf("live alerts go only to each backend's owner direct message, got %+v %+v", ds[0], ts[0])
	}
	if !strings.Contains(ds[0].Content, "Momentum warning (LIVE): hl-long ETH LONG") || strings.Contains(ds[0].Content, "stop (") || !strings.Contains(ds[0].Content, "ADX ") || !strings.Contains(ds[0].Content, "Mark: 1500") {
		t.Fatalf("adverse message content: %q", ds[0].Content)
	}

	h.cycle(diMomCutoff(bars, 80))
	h.cycle(diMomCutoff(bars, 87))
	h.cycle(diMomCutoff(bars, 88))
	h.waitSettled()
	ds, _ = h.discord.snapshot()
	ts, _ = h.telegram.snapshot()
	count := func(sends []diMomSend, prefix string) int {
		n := 0
		for _, s := range sends {
			if strings.HasPrefix(s.Content, prefix) {
				n++
			}
		}
		return n
	}
	for _, sends := range [][]diMomSend{ds, ts} {
		if count(sends, "Momentum warning (LIVE): hl-long") != 1 || count(sends, "Momentum recovery (LIVE): hl-long") != 1 {
			t.Fatalf("hl-long: want one adverse and one recovery per destination, got %+v", sends)
		}
		if count(sends, "Momentum warning (LIVE): hl-late") != 1 || count(sends, "Momentum recovery (LIVE): hl-late") != 1 || len(sends) != 4 {
			t.Fatalf("hl-late warns on its first eligible adverse bar after the open and recovers once, got %+v", sends)
		}
	}
	if v, ok := h.view("hl-long", "30m_28"); !ok || v.State != diMomentumStateNeutral || v.ADX == nil || *v.ADX > 18 {
		t.Fatalf("30m_28 on the recorded 30m frame after the open: want neutral below ADX 18, got %+v", v)
	}
	h.expectStatus(map[string]string{"hl-long/5m_24": "neutral", "hl-long/30m_28": "neutral"})
	wantChildren := 6
	if engine.useGo() {
		wantChildren = 0
	}
	if n := len(h.children); n != wantChildren || int(h.worker.children.Load()) != wantChildren {
		t.Fatalf("the %s engine must start %d advisory children for 6 processed cycles: got %d", engine.Mode, wantChildren, n)
	}
	for i, jobs := range h.children {
		want := 2
		if i == 0 {
			want = 1
		}
		if jobs != want {
			t.Fatalf("cycle %d sent %d calculations, want %d (5m_24 shared by every open strategy, 30m_28 once)", i, jobs, want)
		}
	}
	live := diMomentumRawFile(t, h.cfg.DBFile)
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'delivered'`); n != 8 {
		t.Fatalf("delivered attempts = %d, want 8", n)
	}
}

func TestDIMomentumSuppressedFramesHoldTransitions(t *testing.T) {
	db, tg := diMomBackends()
	strategies := []StrategyConfig{diMomStrategy("hl-long", "live", "", diMomProfile5m)}
	h := newDIMomHarness(t, strategies, db, tg)
	h.cfg.Discord = DiscordConfig{DMChannels: map[string]string{"hyperliquid": "900000000000000001"}}
	h.worker.deps.Notifier.ReloadConfig(h.cfg)
	bars := h.fx.bars["5m"]
	h.cycle(diMomCutoff(bars, 76))
	h.setPosition("hl-long", &Position{TradePositionID: "long-1", Side: "long", Quantity: 1, AvgCost: 1500, OpenedAt: time.UnixMilli(diMomCutoff(bars, 76)).UTC()})

	cut := diMomCutoff(bars, 77)
	key := feedKeyFor("ETH", "5m")
	mutate := map[string]func(ref *diMomentumFrameRef, job *diMomentumJob){
		"timing proof": func(ref *diMomentumFrameRef, _ *diMomentumJob) { ref.Frame.Timing = nil },
		"gap": func(ref *diMomentumFrameRef, _ *diMomentumJob) {
			n := len(ref.Frame.Rows)
			ref.Frame.Rows = append(append([]hlCandleRow(nil), ref.Frame.Rows[:n-5]...), ref.Frame.Rows[n-4:]...)
			ref.Frame.Timing.Bars = append(append([][3]any(nil), ref.Frame.Timing.Bars[:n-5]...), ref.Frame.Timing.Bars[n-4:]...)
		},
		"bad close": func(ref *diMomentumFrameRef, _ *diMomentumJob) {
			rows := append([]hlCandleRow(nil), ref.Frame.Rows...)
			rows[len(rows)-2].Close = 0
			ref.Frame.Rows = rows
		},
		"stale close": func(_ *diMomentumFrameRef, job *diMomentumJob) { job.CutoffMs += 600000 },
	}
	for name, fn := range mutate {
		h.now = time.UnixMilli(cut + 1000).UTC()
		evaluated := map[string]bool{"hl-long": true}
		h.mu.Lock()
		items := captureDIMomentumItems(h.cfg, h.state, evaluated, map[string]float64{"ETH": 1500}, nil, h.registry)
		h.mu.Unlock()
		frames, cutoff := buildDIMomentumFrames(items, diMomentumFrameSource{Snapshot: h.fx.snapshot(cut, "ETH")}, time.Now)
		job := diMomentumJob{CutoffMs: cutoff, Items: items, Frames: frames}
		ref := *frames[key]
		ref.Frame.Timing = &marketFrameTiming{Rule: ref.Frame.Timing.Rule, IntervalMs: ref.Frame.Timing.IntervalMs, Bars: append([][3]any(nil), ref.Frame.Timing.Bars...)}
		fn(&ref, &job)
		job.Frames = map[marketFeedKey]*diMomentumFrameRef{key: &ref}
		h.worker.process(context.Background(), job)
		if v, ok := h.view("hl-long", "5m_24"); !ok || v.State != diMomentumStateUnavailable {
			t.Fatalf("%s: want unavailable, got %+v", name, v)
		}
	}
	if s, _ := h.discord.snapshot(); len(s) != 0 {
		t.Fatalf("suppressed frames sent %d alerts", len(s))
	}

	h.worker.deps.RunPython = func(context.Context, []byte) ([]byte, error) { return []byte("{not json"), nil }
	h.cycle(cut)
	if v, _ := h.view("hl-long", "5m_24"); v.State != diMomentumStateUnavailable {
		t.Fatalf("invalid child output: want unavailable, got %+v", v)
	}
	h.worker.deps.RunPython = func(context.Context, []byte) ([]byte, error) { return nil, context.DeadlineExceeded }
	h.cycle(cut)
	if s, _ := h.discord.snapshot(); len(s) != 0 {
		t.Fatalf("timeout sent %d alerts", len(s))
	}
	h.worker.deps.RunPython = runDIMomentumChild
	h.cycle(cut)
	h.waitSettled()
	if s, _ := h.discord.snapshot(); len(s) != 1 {
		t.Fatalf("after the failures a valid adverse bar alerts once, got %d", len(s))
	}
	episodes := 0
	for _, l := range h.logs {
		if strings.Contains(l, "logged once until a valid result") {
			episodes++
		}
	}
	if episodes != 1 {
		t.Fatalf("consecutive failures logged %d episode lines, want 1", episodes)
	}
}

func TestDIMomentumFormingRowIsExcluded(t *testing.T) {
	diMomRepoRoot(t)
	t.Run("both engines give the same warning values", diMomWarningEnginesAgree)
	bars := diMomLoadCandles(t, "5m")
	cut := diMomCutoff(bars, 120)
	interval := int64(300000)
	build := func(withForming bool) marketFrame {
		all := diMomBarsAt(bars, interval, cut)
		if !withForming {
			all = all[:len(all)-1]
		}
		snap := &marketSnapshot{SealedAt: time.UnixMilli(cut), keys: map[marketFeedKey]*marketSnapshotKey{}}
		key := feedKeyFor("ETH", "5m")
		snap.keys[key] = &marketSnapshotKey{Key: key, IntervalMs: interval, Bars: all, Readiness: feedKeyReadiness{Ready: true, Required: len(all)}}
		need := diMomentumRequiredRows(24) + 1
		if !withForming {
			need--
		}
		f, ok := snap.frameWithTiming(key, need, true)
		if !ok {
			t.Fatal("frame")
		}
		return f
	}
	w := newDIMomentumWorker(diMomentumDeps{})
	run := func(f marketFrame) diMomentumCalc {
		key := feedKeyFor("ETH", "5m")
		job := diMomentumJob{CutoffMs: cut, Items: []diMomentumItem{{FeedSymbol: "ETH", Profiles: []diMomentumItemProfile{{Profile: diMomProfile5m}}}},
			Frames: map[marketFeedKey]*diMomentumFrameRef{key: {Key: key, Provenance: diMomentumProvenanceSnapshot, Frame: f}}}
		return w.calculate(context.Background(), job)[diMomentumCalcKey{Key: key, Period: 24}]
	}
	with, without := run(build(true)), run(build(false))
	if with.Reason != "" || without.Reason != "" {
		t.Fatalf("reasons: %q %q", with.Reason, without.Reason)
	}
	if with.Result.FormingRowsDropped != 1 || without.Result.FormingRowsDropped != 0 {
		t.Fatalf("forming rows dropped: %d %d", with.Result.FormingRowsDropped, without.Result.FormingRowsDropped)
	}
	if with.Result.ADX != without.Result.ADX || with.Result.PlusDI != without.Result.PlusDI || with.Result.InputSHA256 != without.Result.InputSHA256 {
		t.Fatalf("a forming row changed the calculation: %+v vs %+v", with.Result, without.Result)
	}
}

func TestDIMomentumRacesRoutesAndReloads(t *testing.T) {
	t.Run("routes and reloads", diMomRoutesAndReloads)
	t.Run("a saturated lane", diMomSaturatedLane)
	t.Run("a restart with unfinished attempts", diMomUnfinishedRestart)
	t.Run("queued batches and reloads of the engine", diMomQueuedEngine)
	t.Run("failed Go calculations", diMomGoWarningFailures)
	t.Run("input limits of both engines", diMomWarningLimits)
	t.Run("one outcome row through both engines", diMomOneRowThroughBothEngines)
}

func diMomRoutesAndReloads(t *testing.T) {
	db, tg := diMomBackends()
	tg.notifier.(*diMomFakeNotifier).outcome = notifybroker.SendOutcomeFailed
	strategies := []StrategyConfig{
		diMomStrategy("hl-live", "live", "", diMomProfile5m),
		diMomStrategy("hl-paper", "paper", "", diMomProfile5m),
		diMomStrategy("hl-src", "paper", "src", diMomProfile5m),
		diMomStrategy("hl-src2", "paper", "src", diMomProfile5m),
		diMomStrategy("hl-nod", "paper", "nod", diMomProfile5m),
	}
	h := newDIMomHarness(t, strategies, db, tg)
	h.cfg.Discord = DiscordConfig{
		DMChannels:         map[string]string{"hyperliquid": "900000000000000001"},
		Channels:           map[string]string{"hyperliquid": "100000000000000001", "hyperliquid-paper": "100000000000000002", "hyperliquid-paper:src": "100000000000000003"},
		TradeAlertChannels: map[string]string{"hyperliquid-paper": "200000000000000002", "hyperliquid-paper:src": "200000000000000003"},
	}
	h.cfg.Telegram = TelegramConfig{DMChannels: map[string]string{"hyperliquid": "555"}, Channels: map[string]string{"hyperliquid-paper": "555", "hyperliquid-paper:src": "-1001"}}
	h.worker.deps.Notifier.ReloadConfig(h.cfg)
	bars := h.fx.bars["5m"]
	h.cycle(diMomCutoff(bars, 76))
	open := time.UnixMilli(diMomCutoff(bars, 77) - 60000).UTC()
	for _, id := range []string{"hl-live", "hl-paper", "hl-src", "hl-src2", "hl-nod"} {
		h.setPosition(id, &Position{TradePositionID: id + "-1", Side: "long", Quantity: 1, AvgCost: 1500, OpenedAt: open})
	}

	var once sync.Once
	h.worker.deps.Hook = func(stage string, key diMomentumProfileKey) {
		if stage == "before_handoff" && key.StrategyID == "hl-src2" {
			once.Do(func() { h.setPosition("hl-src2", nil) })
		}
	}
	h.cycle(diMomCutoff(bars, 77))
	h.waitSettled()
	ds, _ := h.discord.snapshot()
	ts, _ := h.telegram.snapshot()
	got := map[string]int{}
	for _, s := range append(ds, ts...) {
		got[s.Backend+"/"+s.Dest]++
	}
	want := map[string]int{"discord/900000000000000001": 1, "telegram/555": 1, "discord/200000000000000003": 1, "telegram/-1001": 1}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("destinations: got %v want %v", got, want)
	}
	paper := diMomentumRawFile(t, h.cfg.PaperDBFile)
	if n := diMomentumCount(t, paper, `SELECT COUNT(*) FROM di_momentum_attempts`); n != 0 {
		t.Fatalf("default paper destinations are refused (discord inherited by the nod source, telegram aliases a live destination), got %d attempts", n)
	}
	if n := diMomentumCount(t, paper, `SELECT COUNT(*) FROM di_momentum_events WHERE outcome = 'no_destination' AND detail LIKE '%shared with another paper partition%' AND detail LIKE '%aliases a live destination%'`); n != 1 {
		t.Fatalf("default paper event must record no_destination with both reasons, got %d", n)
	}
	live := diMomentumRawFile(t, h.cfg.DBFile)
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE backend = 'telegram' AND outcome = 'failed'`); n != 1 {
		t.Fatalf("a failing backend records its own failed attempt: %d", n)
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE backend = 'discord' AND outcome = 'delivered'`); n != 1 {
		t.Fatalf("the other backend still delivers: %d", n)
	}
	src := diMomentumRawFile(t, h.cfg.PaperSources[0].DBFile)
	if n := diMomentumCount(t, src, `SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'skipped'`); n != 2 {
		t.Fatalf("a position closed before handoff must record skipped attempts with no send, got %d", n)
	}
	nod := diMomentumRawFile(t, h.cfg.PaperSources[1].DBFile)
	if n := diMomentumCount(t, nod, `SELECT COUNT(*) FROM di_momentum_events WHERE outcome = 'no_destination' AND detail LIKE '%hyperliquid-paper:nod%'`); n != 1 {
		t.Fatalf("a paper source with no exact key records no_destination, got %d", n)
	}

	h.worker.deps.Hook = nil
	h.mu.Lock()
	h.cfg.Strategies[1].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: true, Profiles: []DIMomentumProfile{{Name: "5m_24", Timeframe: "5m", Period: 24, ADXThreshold: diMomThreshold(19)}}}
	h.cfg.Strategies[0].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: false, Profiles: []DIMomentumProfile{diMomProfile5m}}
	h.views.clearKeys(h.registry.rebuild(h.cfg))
	h.cfg.Strategies[0].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: true, Profiles: []DIMomentumProfile{diMomProfile5m}}
	changed := h.registry.rebuild(h.cfg)
	h.views.clearKeys(changed)
	h.mu.Unlock()
	if len(changed) != 1 || changed[0].StrategyID != "hl-live" {
		t.Fatalf("re-enable changes only hl-live: %v", changed)
	}
	if e, _ := h.registry.lookup(diMomentumProfileKey{StrategyID: "hl-src", Profile: "5m_24"}); !e.Startup {
		t.Fatal("an unchanged profile keeps its startup activation")
	}
	before := len(ds) + len(ts)
	h.cycle(diMomCutoff(bars, 78))
	h.waitSettled()
	ds, _ = h.discord.snapshot()
	ts, _ = h.telegram.snapshot()
	if len(ds)+len(ts) != before {
		t.Fatalf("changed and re-enabled profiles must seed silently: %d new sends", len(ds)+len(ts)-before)
	}
	var mode string
	if err := live.QueryRow(`SELECT mode FROM di_momentum_activations WHERE active = 1`).Scan(&mode); err != nil || mode != diMomentumModeSilent {
		t.Fatalf("re-enabled profile activation mode = %q (%v)", mode, err)
	}
	if v, _ := h.view("hl-src", "5m_24"); v.State != diMomentumStateAgainst {
		t.Fatalf("an unchanged profile keeps its state: %+v", v)
	}

	h.mu.Lock()
	h.cfg.Strategies[2].DIMomentumAlert = &DIMomentumAlertConfig{Enabled: true, Profiles: []DIMomentumProfile{{Name: "5m_24", Timeframe: "5m", Period: 24, ADXThreshold: diMomThreshold(25)}}}
	h.mu.Unlock()
	h.worker.deps.Hook = func(stage string, key diMomentumProfileKey) {
		if stage == "before_recheck" && key.StrategyID == "hl-src" {
			h.mu.Lock()
			h.views.clearKeys(h.registry.rebuild(h.cfg))
			h.mu.Unlock()
		}
	}
	var lastBefore, lastAfter int64
	_ = src.QueryRow(`SELECT MAX(last_bar_open_ms) FROM di_momentum_activations WHERE strategy_id = 'hl-src'`).Scan(&lastBefore)
	h.cycle(diMomCutoff(bars, 79))
	_ = src.QueryRow(`SELECT MAX(last_bar_open_ms) FROM di_momentum_activations WHERE strategy_id = 'hl-src'`).Scan(&lastAfter)
	if lastAfter != lastBefore {
		t.Fatal("a reload during a queued observation must stop it before commit")
	}
	_ = sql.ErrNoRows
}

const (
	diMomDiscordOwner  = "900000000000000001"
	diMomTelegramOwner = "555"
)

func newDIMomOwnerHarness(t *testing.T, strategies []StrategyConfig) *diMomHarness {
	t.Helper()
	db, tg := diMomBackends()
	db.ownerID, tg.ownerID = diMomDiscordOwner, diMomTelegramOwner
	h := newDIMomHarness(t, strategies, db, tg)
	h.cfg.Discord = DiscordConfig{DMChannels: map[string]string{"hyperliquid": diMomDiscordOwner}}
	h.cfg.Telegram = TelegramConfig{DMChannels: map[string]string{"hyperliquid": diMomTelegramOwner}}
	h.worker.deps.Notifier.ReloadConfig(h.cfg)
	h.worker.deps.Delivery.attemptLimit = 5 * time.Minute
	h.discord.hold = make(chan struct{})
	bars := h.fx.bars["5m"]
	h.cycle(diMomCutoff(bars, 76))
	for _, sc := range strategies {
		h.setPosition(sc.ID, &Position{TradePositionID: sc.ID + "-1", Side: "long", Quantity: 1, AvgCost: 1500, OpenedAt: time.UnixMilli(diMomCutoff(bars, 77) - 60000).UTC()})
	}
	return h
}

func diMomSaturatedLane(t *testing.T) {
	const extra = 2
	var strategies []StrategyConfig
	for i := range 1 + alertMomentumQueueLimit + extra {
		strategies = append(strategies, diMomStrategy(fmt.Sprintf("hl-s%02d", i), "live", "", diMomProfile5m))
	}
	h := newDIMomOwnerHarness(t, strategies)
	h.discord.refuse, h.telegram.refuse = "hl-s03 ", "hl-s05 "
	bars := h.fx.bars["5m"]
	live := diMomentumRawFile(t, h.cfg.DBFile)
	tally := func(backend, outcome string) int {
		t.Helper()
		return diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE backend = ? AND outcome = ?`, backend, outcome)
	}

	h.worker.deps.Store.fault = func(stage string) error {
		if stage == "commit" {
			return errors.New("disk I/O error")
		}
		return nil
	}
	h.cycle(diMomCutoff(bars, 77))
	h.worker.deps.Store.fault = nil
	if ds, _ := h.discord.snapshot(); len(ds) != 0 || h.logged("not recorded: disk I/O error") != len(strategies) {
		t.Fatalf("a failed reservation must send nothing: %d sends, %d logs", len(ds), h.logged("not recorded: disk I/O error"))
	}

	delivery := h.worker.deps.Delivery
	h.worker.deps.Hook = func(stage string, _ diMomentumProfileKey) {
		if stage != "before_handoff" {
			return
		}
		alertWait(t, "room at the healthy destination", func() bool {
			delivery.mu.Lock()
			defer delivery.mu.Unlock()
			for key, lane := range delivery.lanes {
				if key.dest == diMomTelegramOwner && len(lane.pending[alertFeatureMomentum]) > 0 {
					return false
				}
			}
			return true
		})
	}
	h.cycle(diMomCutoff(bars, 78))
	h.worker.deps.Hook = nil
	alerts := feedAlertProducer{delivery: h.worker.deps.Delivery, notifier: h.worker.deps.Notifier, logf: h.logf}
	alerts.send("feed alert")
	monitor := newStateDiskMonitor(h.store.Layout(), h.worker.deps.Notifier, h.worker.deps.Delivery)
	monitor.readFile = func(string) (stateDiskFile, error) { return stateDiskFile{Device: 1, Inode: 1, Size: 1}, nil }
	monitor.readSpace = func(string) (stateDiskSpace, error) { return stateDiskSpace{Available: 1, TotalBlocks: 1}, nil }
	monitor.logf = h.logf
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go monitor.run(ctx)
	alertWait(t, "all three producers at the healthy destination", func() bool {
		ts, _ := h.telegram.snapshot()
		return len(ts) == len(strategies)+2 && tally("telegram", "delivered") == len(strategies)-1
	})
	if ds, _ := h.discord.snapshot(); len(ds) != 1 {
		t.Fatalf("the stalled destination has %d started sends, want 1", len(ds))
	}
	if n := tally("discord", "skipped"); n != extra || tally("discord", "reserved") != 1+alertMomentumQueueLimit {
		t.Fatalf("the full lane: %d skipped and %d reserved attempts", n, tally("discord", "reserved"))
	}
	if n := diMomentumCount(t, live, `SELECT COUNT(*) FROM di_momentum_attempts WHERE outcome = 'skipped' AND detail = 'the sender queue is full'`); n != extra {
		t.Fatalf("%d attempts name the full queue, want %d", n, extra)
	}

	h.mu.Lock()
	for i := range h.cfg.Strategies {
		h.cfg.Strategies[i].DIMomentumAlert = &DIMomentumAlertConfig{Profiles: []DIMomentumProfile{diMomProfile5m}}
	}
	h.views.clearKeys(h.registry.rebuild(h.cfg))
	h.mu.Unlock()
	close(h.discord.hold)
	h.waitSettled()
	alertWait(t, "every message at the released destination", func() bool {
		ds, _ := h.discord.snapshot()
		return len(ds) == 1+alertMomentumQueueLimit+2
	})
	ds, _ := h.discord.snapshot()
	if !strings.HasPrefix(ds[1].Content, "**STATE DISK SPACE CRITICAL**") || ds[2].Content != "feed alert" {
		t.Fatalf("the features must take turns: %q then %q", ds[1].Content, ds[2].Content)
	}
	seen := map[string]bool{}
	for _, s := range ds {
		if seen[s.Content] || s.Dest != diMomDiscordOwner || !s.DM {
			t.Fatalf("a repeated or redirected send: %+v", s)
		}
		seen[s.Content] = true
	}
	for backend, refused := range map[string]string{"discord": "hl-s03", "telegram": "hl-s05"} {
		var got string
		if err := live.QueryRow(`SELECT group_concat(v.strategy_id) FROM di_momentum_attempts a JOIN di_momentum_events e USING (event_id) JOIN di_momentum_activations v USING (activation_id)
WHERE a.backend = ? AND a.outcome = 'failed'`, backend).Scan(&got); err != nil || got != refused {
			t.Fatalf("%s: the failed result belongs to %q (%v), want %s", backend, got, err, refused)
		}
	}
	if n := tally("discord", "delivered"); n != alertMomentumQueueLimit {
		t.Fatalf("a reload after the handoff lost results: %d delivered, want %d", n, alertMomentumQueueLimit)
	}
}

func diMomUnfinishedRestart(t *testing.T) {
	h := newDIMomOwnerHarness(t, []StrategyConfig{diMomStrategy("hl-live", "live", "", diMomProfile5m)})
	bars := h.fx.bars["5m"]
	h.cycle(diMomCutoff(bars, 77))
	live := diMomentumRawFile(t, h.cfg.DBFile)
	outcome := func(backend string) (out string) {
		t.Helper()
		if err := live.QueryRow(`SELECT outcome FROM di_momentum_attempts WHERE backend = ?`, backend).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	alertWait(t, "the healthy result", func() bool { return outcome("telegram") == "delivered" })

	deps := h.worker.deps
	h.registry = newDIMomentumRegistry(h.cfg)
	deps.Store, deps.Registry, deps.Delivery = newDIMomentumStore(h.store), h.registry, newAlertDeliveryService(h.logf)
	t.Cleanup(deps.Delivery.stop)
	h.worker = newDIMomentumWorker(deps)
	h.cycle(diMomCutoff(bars, 77))
	if d, tg := outcome("discord"), outcome("telegram"); d != "unknown" || tg != "delivered" {
		t.Fatalf("after a restart: discord %s, telegram %s", d, tg)
	}
	close(h.discord.hold)
	alertWait(t, "the late result of the earlier run", func() bool { return h.logged("not recorded: no matching reserved attempt exists") == 1 })
	ds, _ := h.discord.snapshot()
	ts, _ := h.telegram.snapshot()
	if len(ds) != 1 || len(ts) != 1 || outcome("discord") != "unknown" {
		t.Fatalf("a restart must not send again: %d discord and %d telegram sends, outcome %s", len(ds), len(ts), outcome("discord"))
	}
}

func (h *diMomHarness) expectStatus(want map[string]string) {
	h.t.Helper()
	ss := NewStatusServer(h.state, &h.mu, "", h.cfg.Strategies, nil)
	ss.SetConfigContext("", h.cfg)
	rec := httptest.NewRecorder()
	ss.handleStatus(rec, httptest.NewRequest("GET", "/status", nil))
	var resp struct {
		Strategies map[string]struct {
			DIMomentum []diMomentumProfileView `json:"di_momentum"`
		} `json:"strategies"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		h.t.Fatalf("/status: %v", err)
	}
	for k, state := range want {
		id, profile, _ := strings.Cut(k, "/")
		found := ""
		for _, v := range resp.Strategies[id].DIMomentum {
			if v.Profile == profile {
				found = v.State
			}
		}
		if found != state {
			h.t.Fatalf("/status %s: state %q, want %q", k, found, state)
		}
		rec := httptest.NewRecorder()
		ss.handleAPIStrategyStatus(rec, httptest.NewRequest("GET", "/api/strategies/"+id+"/status", nil), id)
		var ui UIStrategyStatus
		if err := json.NewDecoder(rec.Body).Decode(&ui); err != nil || rec.Code != 200 {
			h.t.Fatalf("dashboard status %s: code %d err %v", id, rec.Code, err)
		}
		found = ""
		for _, v := range ui.DIMomentum {
			if v.Profile == profile {
				found = v.State
			}
		}
		if found != state {
			h.t.Fatalf("dashboard %s: state %q, want %q", k, found, state)
		}
	}
}

func diMomManualEntry(id, mode string, profiles ...DIMomentumProfile) map[string]any {
	sc := map[string]any{"id": id, "type": "manual", "platform": "hyperliquid", "symbol": "ETH", "timeframe": "5m",
		"leverage": 1.0, "capital": 1000.0, "allow_no_edge": true}
	if mode == "paper" {
		sc["args"] = []any{"hold", "ETH", "5m", "--mode=paper"}
	}
	if len(profiles) > 0 {
		sc["di_momentum_alert"] = map[string]any{"enabled": true, "profiles": profiles}
	}
	return sc
}

func diMomManualLoad(t *testing.T, path string, strategies ...map[string]any) (*Config, error) {
	t.Helper()
	dir := filepath.Dir(path)
	doc := map[string]any{
		"config_version": CurrentConfigVersion, "interval_seconds": 300, "market_feed": marketFeedWebsocket,
		"db_file": filepath.Join(dir, "live.db"), "paper_db_file": filepath.Join(dir, "paper.db"),
		"discord":    map[string]any{"channels": map[string]string{"hyperliquid-paper": "700000000000000001"}, "dm_channels": map[string]string{"hyperliquid": "900000000000000001"}},
		"telegram":   map[string]any{"channels": map[string]string{}, "dm_channels": map[string]string{"hyperliquid": "555"}},
		"strategies": strategies,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	type loader struct {
		name string
		load func(string) (*Config, error)
	}
	loaders := []loader{
		{"probe", LoadConfigForProbe},
		{"read-only", LoadConfigReadOnly},
		{"feed consumer", loadConsumerConfigForFeed},
		{"reload", func(p string) (*Config, error) { return LoadConfigWithRegimeSideEvidence(p, nil) }},
	}
	cfg, loadErr := LoadConfig(path)
	for _, l := range loaders {
		other, err := l.load(path)
		if (err == nil) != (loadErr == nil) {
			t.Fatalf("%s loader err=%v, startup loader err=%v", l.name, err, loadErr)
		}
		if err != nil {
			continue
		}
		for i, sc := range cfg.Strategies {
			o := other.Strategies[i]
			if o.ID != sc.ID || o.Script != sc.Script || o.Symbol != sc.Symbol || !reflect.DeepEqual(o.Args, sc.Args) || !reflect.DeepEqual(o.DIMomentumAlert, sc.DIMomentumAlert) {
				t.Fatalf("%s loader identity for %s differs from startup: %q %q %v vs %q %q %v", l.name, sc.ID, o.Script, o.Symbol, o.Args, sc.Script, sc.Symbol, sc.Args)
			}
		}
	}
	return cfg, loadErr
}

func (h *diMomHarness) drainManual(actions ...PendingManualAction) {
	h.t.Helper()
	for _, a := range actions {
		if err := h.store.InsertPendingManualAction(a); err != nil {
			h.t.Fatalf("queue %s %s: %v", a.Action, a.StrategyID, err)
		}
	}
	h.mu.Lock()
	_, criticals := drainPendingManualActions(h.state, h.cfg, h.store)
	h.mu.Unlock()
	if len(criticals) != 0 {
		h.t.Fatalf("manual drain criticals: %v", criticals)
	}
}

type diMomBookCopy struct {
	positions map[string]Position
	trades    int
	cash      float64
}

func (h *diMomHarness) bookCopy() map[string]diMomBookCopy {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]diMomBookCopy)
	for id, s := range h.state.Strategies {
		c := diMomBookCopy{positions: map[string]Position{}, trades: len(s.TradeHistory), cash: s.Cash}
		for sym, p := range s.Positions {
			c.positions[sym] = *p
		}
		out[id] = c
	}
	return out
}

func TestDIMomentumManualStrategiesBookedIdentityRoutesAndReload(t *testing.T) {
	diMomWithEachEngine(t, diMomManualStrategies)
}

func diMomManualStrategies(t *testing.T, engine diMomentumEngineSelection) {
	setNoEdgeLiveCredentials(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if _, err := diMomManualLoad(t, filepath.Join(t.TempDir(), "mismatch.json"), func() map[string]any {
		sc := diMomManualEntry("hl-man-btc", "live", diMomProfile5m)
		sc["args"] = []any{"hold", "BTC", "5m", "--mode=live"}
		return sc
	}()); err == nil || !strings.Contains(err.Error(), `strategy[hl-man-btc]: di_momentum_alert: a manual strategy's feed symbol "BTC" (args) must equal its position symbol "ETH"`) {
		t.Fatalf("an enabled manual advisory reading another asset's candles must be refused, got %v", err)
	}
	disabledMismatch := diMomManualEntry("hl-man-btc", "live")
	disabledMismatch["args"] = []any{"hold", "BTC", "5m", "--mode=live"}
	disabledMismatch["di_momentum_alert"] = map[string]any{"enabled": false, "profiles": []DIMomentumProfile{diMomProfile5m}}
	if _, err := diMomManualLoad(t, filepath.Join(t.TempDir(), "disabled.json"), disabledMismatch); err != nil {
		t.Fatalf("a disabled advisory adds no symbol refusal: %v", err)
	}

	perps := noEdgeHLStrategy("hl-perps", "sma_crossover", "ETH", "5m", "--mode=paper")
	perps["symbol"] = "ETH"
	perps["allow_no_edge"] = true
	perps["di_momentum_alert"] = map[string]any{"enabled": true, "profiles": []DIMomentumProfile{diMomProfile5m}}
	entries := []map[string]any{
		diMomManualEntry("hl-man-live", "live", diMomProfile5m),
		diMomManualEntry("hl-man-ext", "live", diMomProfile5m),
		diMomManualEntry("hl-man-limit", "live", diMomProfile5m),
		diMomManualEntry("hl-man-paper", "paper", diMomProfile5m, diMomProfile30m, DIMomentumProfile{Name: "1h_14", Timeframe: "1h", Period: 14, ADXThreshold: diMomThreshold(20)}),
		diMomManualEntry("hl-man-foreign", "paper", diMomProfile5m),
		diMomManualEntry("hl-man-hedge", "paper", diMomProfile5m),
		diMomManualEntry("hl-man-noid", "paper", diMomProfile5m),
		diMomManualEntry("hl-man-later", "paper"),
		perps,
	}
	cfg, err := diMomManualLoad(t, path, entries...)
	if err != nil {
		t.Fatalf("valid manual advisory configs must load: %v", err)
	}
	for _, sc := range cfg.Strategies {
		if sc.Type != "manual" {
			continue
		}
		mode := "live"
		if sc.ID != "hl-man-live" && sc.ID != "hl-man-ext" && sc.ID != "hl-man-limit" {
			mode = "paper"
		}
		if sc.Script != hyperliquidCheckScript || !reflect.DeepEqual(sc.Args, []string{"hold", "ETH", "5m", "--mode=" + mode}) {
			t.Fatalf("%s: loader-filled identity %q %v", sc.ID, sc.Script, sc.Args)
		}
	}
	withAdvisory, err := deriveFeedRequirements(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stripped := *cfg
	stripped.Strategies = append([]StrategyConfig(nil), cfg.Strategies...)
	for i := range stripped.Strategies {
		stripped.Strategies[i].DIMomentumAlert = nil
	}
	withoutAdvisory, err := deriveFeedRequirements(&stripped)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(withAdvisory, withoutAdvisory) || !reflect.DeepEqual(feedConsumerCadences(cfg), feedConsumerCadences(&stripped)) {
		t.Fatal("enabling the advisory on manual strategies changed feed requirements or cadence")
	}

	db, tg := diMomBackends()
	prevViews := globalDIMomentumViews
	globalDIMomentumViews = newDIMomentumViewStore()
	t.Cleanup(func() { globalDIMomentumViews = prevViews })
	h := newDIMomHarnessFor(t, cfg, db, tg)
	h.engine = engine
	h.views = globalDIMomentumViews
	h.worker.deps.Views = globalDIMomentumViews
	bars := h.fx.bars["5m"]

	h.setPosition("hl-perps", &Position{TradePositionID: "perps-1", Side: "short", Quantity: 3, AvgCost: 1500, OwnerStrategyID: "hl-perps", OpenedAt: time.UnixMilli(diMomCutoff(bars, 70)).UTC(), StopLossTriggerPx: 1600})
	h.cycle(diMomCutoff(bars, 76))

	open := time.UnixMilli(diMomCutoff(bars, 77) - 60000).UTC()
	h.drainManual(
		PendingManualAction{StrategyID: "hl-man-live", Action: "open", Symbol: "ETH", Side: "long", Quantity: 1.5, FillPrice: 1500, ExchangeOrderID: "9001", StopLossOID: 41, StopLossTriggerPx: 1400, EntryATR: 5, CreatedAt: open},
		PendingManualAction{StrategyID: "hl-man-ext", Action: "open", Symbol: "ETH", Side: "long", Quantity: 0.5, FillPrice: 1500, EntryATR: 5, CreatedAt: open},
		PendingManualAction{StrategyID: "hl-man-paper", Action: "open", Symbol: "ETH", Side: "long", Quantity: 2, FillPrice: 1500, EntryATR: 5, CreatedAt: open},
		PendingManualAction{StrategyID: "hl-man-later", Action: "open", Symbol: "ETH", Side: "long", Quantity: 1, FillPrice: 1500, EntryATR: 5, CreatedAt: open},
	)
	var limitSC StrategyConfig
	for _, sc := range cfg.Strategies {
		if sc.ID == "hl-man-limit" {
			limitSC = sc
		}
	}
	h.mu.Lock()
	n, err := applyLimitFillProgress(h.state, limitSC, PendingLimitOrder{StrategyID: "hl-man-limit", Symbol: "ETH", Side: "long", OrderOID: 77, LimitPrice: 1500, OrderSize: 1}, 1, 1500, 0.1, 5, "", open)
	h.mu.Unlock()
	if err != nil || n != 1 {
		t.Fatalf("first adopted limit fill: n=%d err=%v", n, err)
	}
	h.setPosition("hl-man-foreign", &Position{TradePositionID: "foreign-1", Side: "long", Quantity: 1, AvgCost: 1500, OwnerStrategyID: "hl-other", OpenedAt: open})
	h.setPosition("hl-man-hedge", &Position{TradePositionID: "hedge-1", Side: "long", Quantity: 1, AvgCost: 1500, OwnerStrategyID: "hl-man-hedge", HedgeFor: "hl-perps", OpenedAt: open})
	h.setPosition("hl-man-noid", &Position{Side: "long", Quantity: 1, AvgCost: 1500, OwnerStrategyID: "hl-man-noid"})

	identity := map[string]Position{}
	for _, id := range []string{"hl-man-live", "hl-man-ext", "hl-man-limit", "hl-man-paper", "hl-man-later"} {
		pos := h.state.Strategies[id].Positions["ETH"]
		if pos == nil || pos.TradePositionID == "" || !pos.OpenedAt.Equal(open) || pos.OwnerStrategyID != id {
			t.Fatalf("%s: booked identity missing: %+v", id, pos)
		}
		identity[id] = *pos
	}
	h.mu.Lock()
	items := captureDIMomentumItems(h.cfg, h.state, map[string]bool{"hl-man-live": true, "hl-man-limit": true, "hl-perps": true, "hl-man-foreign": true, "hl-man-hedge": true, "hl-man-later": true}, map[string]float64{"ETH": 1500}, nil, h.registry)
	h.mu.Unlock()
	captured := map[string]diMomentumItem{}
	for _, it := range items {
		captured[it.StrategyID] = it
	}
	if len(captured) != 5 || captured["hl-man-later"].StrategyID != "" {
		t.Fatalf("capture takes only evaluated strategies with an enabled profile, got %v", captured)
	}
	for id, it := range captured {
		switch id {
		case "hl-man-foreign", "hl-man-hedge":
			if !it.Flat {
				t.Fatalf("%s: a position with another owner or a hedge leg supplies no position, got %+v", id, it.Position)
			}
		case "hl-perps":
			if it.Flat || it.Position.PositionID != "perps-1" || it.Position.Side != "short" || it.Position.Quantity != 3 {
				t.Fatalf("hl-perps must report its own position: %+v", it.Position)
			}
		default:
			want := identity[id]
			if it.Flat || it.Type != "manual" || it.FeedSymbol != "ETH" || it.Symbol != "ETH" || it.Position.PositionID != want.TradePositionID || !it.Position.OpenedAt.Equal(want.OpenedAt) || it.Position.Quantity != want.Quantity {
				t.Fatalf("%s: capture must copy the booked identity %+v, got %+v", id, want, it)
			}
		}
	}

	before := h.bookCopy()
	h.cycle(diMomCutoff(bars, 77))
	h.waitSettled()
	if after := h.bookCopy(); !reflect.DeepEqual(before, after) {
		t.Fatal("the advisory changed a position, stop, order, trade or cash value")
	}
	h.expectStatus(map[string]string{
		"hl-man-live/5m_24": "against", "hl-man-ext/5m_24": "against", "hl-man-limit/5m_24": "against", "hl-man-paper/5m_24": "against",
		"hl-man-noid/5m_24": "unavailable", "hl-perps/5m_24": "with", "hl-man-foreign/5m_24": "", "hl-man-hedge/5m_24": "",
	})
	if v, _ := h.view("hl-man-noid", "5m_24"); !strings.Contains(v.Reason, "no durable identity") {
		t.Fatalf("a position with no identity stays unavailable: %+v", v)
	}
	for id, side := range map[string]string{"hl-man-paper": "long", "hl-perps": "short"} {
		v, _ := h.view(id, "5m_24")
		if v.Side != side || v.Symbol != "ETH" {
			t.Fatalf("%s: each strategy on the same coin shows its own position, got %+v", id, v)
		}
	}
	if v, _ := h.view("hl-man-live", "5m_24"); v.Stop == nil || v.Stop.Kind != "exchange_confirmed" || v.Quantity != 1.5 {
		t.Fatalf("hl-man-live: the booked exchange stop and quantity must show, got %+v", v)
	}

	h.drainManual(PendingManualAction{StrategyID: "hl-man-live", Action: "add", Symbol: "ETH", Side: "long", Quantity: 0.5, FillPrice: 1490, CreatedAt: open.Add(5 * time.Minute)})
	if pos := h.state.Strategies["hl-man-live"].Positions["ETH"]; pos.TradePositionID != identity["hl-man-live"].TradePositionID || !pos.OpenedAt.Equal(open) || pos.Quantity != 2 {
		t.Fatalf("an add keeps the position id and open time: %+v", pos)
	}
	for _, i := range []int{80, 87, 88} {
		h.cycle(diMomCutoff(bars, i))
	}
	h.waitSettled()

	ds, dBroadcast := h.discord.snapshot()
	ts, tBroadcast := h.telegram.snapshot()
	if dBroadcast != 0 || tBroadcast != 0 {
		t.Fatalf("no broadcast sender may be used: %d %d", dBroadcast, tBroadcast)
	}
	got := map[string]int{}
	for _, s := range append(ds, ts...) {
		kind := strings.SplitN(s.Content, ":", 2)[0]
		fields := strings.Fields(strings.SplitN(s.Content, ":", 2)[1])
		got[s.Backend+"|"+s.Dest+"|"+kind+"|"+fields[0]]++
	}
	want := map[string]int{}
	for _, id := range []string{"hl-man-live", "hl-man-ext", "hl-man-limit"} {
		for _, dest := range []string{"discord|900000000000000001", "telegram|555"} {
			want[dest+"|Momentum warning (LIVE)|"+id]++
			want[dest+"|Momentum recovery (LIVE)|"+id]++
		}
	}
	want["discord|700000000000000001|Momentum warning (PAPER)|hl-man-paper"]++
	want["discord|700000000000000001|Momentum recovery (PAPER)|hl-man-paper"]++
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("one warning and one recovery per approved destination:\ngot  %v\nwant %v", got, want)
	}
	h.expectStatus(map[string]string{"hl-man-live/5m_24": "neutral", "hl-man-paper/5m_24": "neutral", "hl-man-paper/30m_28": "neutral", "hl-man-paper/1h_14": "unavailable"})
	if v, _ := h.view("hl-man-paper", "30m_28"); v.ADX == nil {
		t.Fatalf("a manual profile on another timeframe with maintained coverage computes from that frame: %+v", v)
	}
	if v, _ := h.view("hl-man-paper", "1h_14"); v.ADX != nil || v.Reason == "" {
		t.Fatalf("a manual profile with no coverage shows unavailable with its coverage reason: %+v", v)
	}
	eventsFor := "SELECT COUNT(*) FROM di_momentum_events e JOIN di_momentum_activations a ON a.activation_id = e.activation_id WHERE a.strategy_id = ? AND e.kind IN ('adverse', 'recovery')"
	if n := diMomentumCount(t, diMomentumRawFile(t, cfg.PaperDBFile), eventsFor, "hl-man-paper"); n != 2 {
		t.Fatalf("the paper manual events stay in the paper file, got %d", n)
	}
	if n := diMomentumCount(t, diMomentumRawFile(t, cfg.DBFile), eventsFor, "hl-man-paper"); n != 0 {
		t.Fatalf("no paper manual event may reach the live file, got %d", n)
	}

	sent := len(ds) + len(ts)
	edited := append([]map[string]any(nil), entries...)
	edited[0] = diMomManualEntry("hl-man-live", "live", DIMomentumProfile{Name: "5m_24", Timeframe: "5m", Period: 24, ADXThreshold: diMomThreshold(19)})
	edited[1] = diMomManualEntry("hl-man-ext", "live")
	edited[1]["di_momentum_alert"] = map[string]any{"enabled": false, "profiles": []DIMomentumProfile{diMomProfile5m}}
	edited[7] = diMomManualEntry("hl-man-later", "paper", diMomProfile5m)
	reload := func(next []map[string]any) []string {
		t.Helper()
		nextCfg, err := diMomManualLoad(t, path, next...)
		if err != nil {
			t.Fatalf("reload config: %v", err)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		changes, err := applyHotReloadConfig(h.cfg, nextCfg, h.state, h.worker.deps.Notifier, nil)
		if err != nil {
			t.Fatalf("SIGHUP with open manual positions must apply: %v", err)
		}
		h.views.clearKeys(h.registry.rebuild(h.cfg))
		return changes
	}
	changes := strings.Join(reload(edited), "\n")
	for _, id := range []string{"hl-man-live", "hl-man-ext", "hl-man-later"} {
		if !strings.Contains(changes, "strategy["+id+"].di_momentum_alert") {
			t.Fatalf("reload must report the %s change: %s", id, changes)
		}
	}
	if _, ok := h.registry.lookup(diMomentumProfileKey{StrategyID: "hl-man-ext", Profile: "5m_24"}); ok {
		t.Fatal("a disabled manual profile must leave the registry")
	}
	if _, ok := h.view("hl-man-ext", "5m_24"); ok {
		t.Fatal("a disabled manual profile must clear its view")
	}
	for _, id := range []string{"hl-man-live", "hl-man-later"} {
		if e, ok := h.registry.lookup(diMomentumProfileKey{StrategyID: id, Profile: "5m_24"}); !ok || e.Startup {
			t.Fatalf("%s: an edited or newly enabled profile is a new non-startup activation: %+v", id, e)
		}
	}
	h.cycle(diMomCutoff(bars, 89))
	h.waitSettled()
	if v, ok := h.view("hl-man-later", "5m_24"); !ok || v.State == "" || v.State == diMomentumStateUnavailable {
		t.Fatalf("a profile enabled by reload on an open manual position computes a state: %+v", v)
	}
	edited[1] = diMomManualEntry("hl-man-ext", "live", diMomProfile5m)
	reload(edited)
	h.cycle(diMomCutoff(bars, 90))
	h.waitSettled()
	ds, _ = h.discord.snapshot()
	ts, _ = h.telegram.snapshot()
	if len(ds)+len(ts) != sent {
		t.Fatalf("edited, enabled and re-enabled profiles seed silently: %d new sends", len(ds)+len(ts)-sent)
	}
	if v, ok := h.view("hl-man-ext", "5m_24"); !ok || v.State == "" {
		t.Fatalf("a re-enabled manual profile publishes again: %+v", v)
	}
}
