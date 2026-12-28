//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type latrITEnv struct {
	root   string
	dir    string
	cfg    *Config
	feed   *marketFeedContext
	prices map[string]float64
	log    *bytes.Buffer
	cutMs  int64
}

func latrITSnapshot(price, closedRange, formingRange float64) (*marketSnapshot, int64) {
	sealedAt := time.Now().UTC()
	formingOpen := sealedAt.UnixMilli() / htfITHour * htfITHour
	snap := &marketSnapshot{
		Version:      marketSnapshotVersion,
		EvaluationID: fmt.Sprintf("latr-it/%d", sealedAt.UnixNano()),
		SealedAt:     sealedAt,
		keys:         make(map[marketFeedKey]*marketSnapshotKey),
		mids:         make(map[string]feedMid),
		funding:      make(map[string]feedFunding),
		observations: make(map[feedObservationKey]*marketSnapshotObservation),
	}
	const total = 260
	key := feedKeyFor("BTC", "1h")
	entry := &marketSnapshotKey{Key: key, IntervalMs: htfITHour}
	start := formingOpen - int64(total-1)*htfITHour
	for i := 0; i < total; i++ {
		open := start + int64(i)*htfITHour
		half := closedRange / 2
		if i == total-1 {
			half = formingRange / 2
		}
		entry.Bars = append(entry.Bars, feedBar{OpenMs: open, CloseMs: open + htfITHour - 1, HasClose: i < total-1,
			Open: price, High: price + half, Low: price - half, Close: price, Volume: 1000 + float64(i), RecvAt: sealedAt})
	}
	entry.Readiness = feedKeyReadiness{Key: key, Bars: total, Required: total, Ready: true, Status: feedStatusReady, Source: "test", LastRecvAt: sealedAt}
	snap.keys[key] = entry
	snap.mids["BTC"] = feedMid{Px: price, RecvAt: sealedAt, Source: "test"}
	return snap, formingOpen
}

func latrITStrategy(id, mode string, extra map[string]any) map[string]any {
	out := map[string]any{
		"id": id, "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []any{"breakout", "BTC", "1h", "--mode=" + mode}, "capital": 1000, "leverage": 1, "max_drawdown_pct": 90,
		"close_strategy": map[string]any{"name": "tiered_tp_pct"},
	}
	for k, v := range extra {
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}

func latrITConfigBytes(t *testing.T, dir string, strategies ...map[string]any) []byte {
	t.Helper()
	list := make([]any, 0, len(strategies))
	for _, s := range strategies {
		list = append(list, s)
	}
	blob, err := json.Marshal(map[string]any{
		"config_version": CurrentConfigVersion, "interval_seconds": 3600,
		"db_file": filepath.Join(dir, "state.db"), "log_dir": filepath.Join(dir, "logs"), "market_feed": "websocket",
		"strategies": list,
	})
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func latrITLoad(dir string, t *testing.T, strategies ...map[string]any) (*Config, error) {
	t.Helper()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, latrITConfigBytes(t, dir, strategies...), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfigReadOnly(path)
}

func latrITSetup(t *testing.T, price, closedRange, formingRange float64, strategies ...map[string]any) *latrITEnv {
	t.Helper()
	root := htfITRoot(t)
	useHLLotMetadataForTest(t, map[string]int{"BTC": 5})
	resetHTFFilterTrackersForTest(t)
	t.Setenv(hlBatchDisabledEnv, "")
	fixture := filepath.Join(t.TempDir(), "offline.json")
	if err := os.WriteFile(fixture, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	htfITUseFixture(t, root, fixture)
	dir := t.TempDir()
	cfg, err := latrITLoad(dir, t, strategies...)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	t.Chdir(root)
	snap, cut := latrITSnapshot(price, closedRange, formingRange)
	req, err := deriveFeedRequirements(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &latrITEnv{root: root, dir: dir, cfg: cfg, feed: &marketFeedContext{Enabled: true, Requirements: req, Snapshot: snap, Interval: cfg.IntervalSeconds},
		prices: map[string]float64{"BTC": price}, log: &bytes.Buffer{}, cutMs: cut}
}

func (e *latrITEnv) sc(t *testing.T, id string) StrategyConfig {
	t.Helper()
	for _, sc := range e.cfg.Strategies {
		if sc.ID == id {
			return sc
		}
	}
	t.Fatalf("no strategy %s", id)
	return StrategyConfig{}
}

func (e *latrITEnv) logger(id string) *StrategyLogger {
	return &StrategyLogger{stratID: id, writer: e.log}
}

func latrITPosition(id, side string, entryATR, trigger float64) *Position {
	return &Position{Symbol: "BTC", TradePositionID: "pos-" + id, Quantity: 1, InitialQuantity: 1, AvgCost: 100, EntryATR: entryATR,
		Side: side, Multiplier: 1, Leverage: 1, OwnerStrategyID: id, OpenedAt: time.Now().Add(-6 * time.Hour),
		StopLossTriggerPx: trigger, StopLossHighWaterPx: 100, RiskAnchorPrice: 100, ATRMethodAtOpen: ATRMethodSimple}
}

func latrITState(e *latrITEnv, sc StrategyConfig, pos *Position) (*AppState, *StrategyState) {
	state := NewAppState()
	for _, c := range e.cfg.Strategies {
		state.Strategies[c.ID] = NewStrategyState(c)
	}
	s := state.Strategies[sc.ID]
	if pos != nil {
		admitLiveATRStopAtOpen(sc, pos.ATRMethodAtOpen, pos)
		s.Positions["BTC"] = pos
	}
	return state, s
}

func latrITStep(t *testing.T, e *latrITEnv, sc StrategyConfig, state *AppState, store *StateStore, mu *sync.RWMutex, batch *hlBatchCycleResults) {
	t.Helper()
	s := state.Strategies[sc.ID]
	var stratDB *StateDB
	if store != nil {
		db, err := store.dbForStrategy(sc.ID)
		if err != nil {
			t.Fatal(err)
		}
		stratDB = db
	}
	part := partitionFor(sc)
	sr := &scopeCycleRisk{Partition: part, Config: partitionRiskConfig(e.cfg, part)}
	mu.RLock()
	pos, hasPos := readHLPerpsPosition(sc, s, "BTC", e.cfg.Regime)
	cash := s.Cash
	mu.RUnlock()
	x := &hlPerpsStep{sc: sc, mu: mu, logger: e.logger(sc.ID), stratState: s, notifier: NewMultiNotifier(), cfg: e.cfg, stratDB: stratDB, store: store, state: state,
		sr: sr, prices: e.prices, feedCtx: e.feed, hlBatchResults: batch, intervals: map[string]int{sc.ID: 3600},
		stratScope: part.Scope, hlScaleInCash: cash, cbManageOnly: true, hlLiquidationPx: map[string]float64{}, hlNetSideByCoin: map[string]string{}}
	if hasPos {
		x.hlPosCtx, x.hlPosSide, x.hlPosQty, x.hlAvgCost = pos.Ctx, pos.Ctx.Side, pos.Ctx.Quantity, pos.Ctx.AvgCost
		x.hlPosLeverage, x.hlEntryATR, x.hlPosSnapshot = pos.Leverage, pos.EntryATR, pos.Snapshot
		x.hlStopLossOID, x.hlStopLossTriggerPx, x.hlStopLossHighWaterPx = pos.StopLossOID, pos.StopLossTriggerPx, pos.StopLossHighWaterPx
	}
	runHyperliquidPerpsStep(x)
}

func latrITPos(mu *sync.RWMutex, s *StrategyState) *Position {
	mu.RLock()
	defer mu.RUnlock()
	p := s.Positions["BTC"]
	if p == nil {
		return nil
	}
	cp := *p
	if p.LiveATRStop != nil {
		st := *p.LiveATRStop
		cp.LiveATRStop = &st
	}
	return &cp
}

func latrITSaveAll(t *testing.T, store *StateStore, state *AppState) {
	t.Helper()
	for part, err := range store.SaveAll(state) {
		if err != nil {
			t.Fatalf("save %s: %v", partitionLabel(part), err)
		}
	}
}

func latrITNear(a, b float64) bool {
	return math.Abs(a-b) <= 1e-6*math.Max(1, math.Abs(b))
}

func TestLiveATRStopConfigAdmissionAndReload(t *testing.T) {
	t.Run("LoaderAdmitsEligibleOwnersAndRefusesTheRest", func(t *testing.T) {
		type tc struct {
			name    string
			extra   map[string]any
			wantErr string
			owner   string
		}
		bad := func(name, wantErr string, extra map[string]any) tc {
			return tc{name: name, extra: extra, wantErr: wantErr}
		}
		cases := []tc{
			{name: "fixed tighten", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "tighten_only"}}, owner: liveATRStopOwnerFixed},
			{name: "empty block selects tighten", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, owner: liveATRStopOwnerFixed},
			{name: "loader default owner qualifies", extra: map[string]any{"live_atr_stop": map[string]any{"policy": "tighten_only"}}, owner: liveATRStopOwnerFixed},
			{name: "trailing bounded", extra: map[string]any{"trailing_stop_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.25}}, owner: liveATRStopOwnerTrail},
			{name: "frozen is inactive", extra: map[string]any{"stop_loss_pct": 3, "live_atr_stop": map[string]any{"policy": "frozen"}}},
			bad("ratio missing", "needs max_widen_ratio", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen"}}),
			bad("ratio one", "max_widen_ratio must be a finite number greater than 1", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.0}}),
			bad("ratio above two", "max_widen_ratio must be a finite number greater than 1", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 2.5}}),
			bad("ratio with tighten", "max_widen_ratio is only valid", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "tighten_only", "max_widen_ratio": 1.5}}),
			bad("unknown policy", "policy must be", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "loose"}}),
			bad("unknown inner key", `unknown field "cap" in live_atr_stop block`, map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"cap": 1}}),
			bad("percentage trail owner", "trailing_stop_pct owns the stop", map[string]any{"trailing_stop_pct": 2, "live_atr_stop": map[string]any{}}),
			bad("percentage fixed owner", "has no effective ATR stop owner", map[string]any{"stop_loss_pct": 3, "live_atr_stop": map[string]any{}}),
			bad("bounded with risk sizing", "refused with risk_per_trade_pct", map[string]any{"stop_loss_atr_mult": 2, "risk_per_trade_pct": 1, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.5}}),
			bad("bounded with ratchet", "refused with a trailing_tp_ratchet close", map[string]any{"trailing_stop_atr_mult": 2, "close_strategy": map[string]any{"name": "trailing_tp_ratchet"}, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.5}}),
			bad("other script", "supports only the built-in Hyperliquid check", map[string]any{"stop_loss_atr_mult": 2, "script": "shared_scripts/check_strategy.py", "live_atr_stop": map[string]any{}}),
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				cfg, err := latrITLoad(t.TempDir(), t, latrITStrategy("hl-latr", "paper", c.extra))
				if c.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), c.wantErr) {
						t.Fatalf("want a load error containing %q, got %v", c.wantErr, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("load: %v", err)
				}
				sc := cfg.Strategies[0]
				owner, why := resolveLiveATRStopOwner(sc)
				if c.owner == "" {
					if liveATRStopActive(sc) {
						t.Fatalf("a frozen block must be inactive")
					}
					return
				}
				if why != "" || owner != c.owner || !liveATRStopActive(sc) {
					t.Fatalf("owner=%q why=%q active=%t, want %q", owner, why, liveATRStopActive(sc), c.owner)
				}
				if !needsTimedSignalFrame(sc) {
					t.Fatalf("an active policy must request the timed signal frame")
				}
			})
		}
	})

	t.Run("RegimeOwnersLoadAfterTheirBlocksResolve", func(t *testing.T) {
		for _, c := range []struct {
			key   string
			owner string
		}{{"stop_loss_atr_mult_regime", liveATRStopOwnerFixedReg}, {"trailing_stop_atr_mult_regime", liveATRStopOwnerTrailReg}} {
			dir := t.TempDir()
			blob, err := json.Marshal(map[string]any{"config_version": CurrentConfigVersion, "interval_seconds": 3600,
				"db_file": filepath.Join(dir, "state.db"), "log_dir": filepath.Join(dir, "logs"), "market_feed": "websocket",
				"regime":     map[string]any{"enabled": true, "timeframe": "1h", "windows": map[string]any{"short": map[string]any{"classifier": "adx", "period": 14}}},
				"strategies": []any{latrITStrategy("hl-latr", "paper", map[string]any{c.key: mrpStopBlock(), "live_atr_stop": map[string]any{}})}})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "config.json")
			if err := os.WriteFile(path, blob, 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfigReadOnly(path)
			if err != nil {
				t.Fatalf("%s: a resolved regime block must be an eligible owner, got %v", c.key, err)
			}
			if owner, why := resolveLiveATRStopOwner(cfg.Strategies[0]); owner != c.owner || why != "" {
				t.Fatalf("%s: owner=%q why=%q, want %q", c.key, owner, why, c.owner)
			}
		}
	})

	t.Run("ReloadRefusesPolicyChangesAndOwnerChangesWhileStateIsHeld", func(t *testing.T) {
		dir := t.TempDir()
		cfg, err := latrITLoad(dir, t, latrITStrategy("hl-latr", "paper", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}))
		if err != nil {
			t.Fatal(err)
		}
		next, err := latrITLoad(t.TempDir(), t, latrITStrategy("hl-latr", "paper", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.5}}))
		if err != nil {
			t.Fatal(err)
		}
		next.DBFile = cfg.DBFile
		next.LogDir = cfg.LogDir
		if err := validateHotReloadCompatible(cfg, next); err == nil || !strings.Contains(err.Error(), "live_atr_stop changed") {
			t.Fatalf("a policy change must be restart-required, got %v", err)
		}
		mult, err := latrITLoad(t.TempDir(), t, latrITStrategy("hl-latr", "paper", map[string]any{"stop_loss_atr_mult": 3, "live_atr_stop": map[string]any{}}))
		if err != nil {
			t.Fatal(err)
		}
		state := NewAppState()
		s := NewStrategyState(cfg.Strategies[0])
		state.Strategies["hl-latr"] = s
		if err := validateHotReloadStateCompatible(cfg, mult, state); err != nil {
			t.Fatalf("a flat strategy must accept a multiplier change: %v", err)
		}
		pos := latrITPosition("hl-latr", "long", 4, 92)
		admitLiveATRStopAtOpen(cfg.Strategies[0], ATRMethodSimple, pos)
		s.Positions["BTC"] = pos
		if err := validateHotReloadStateCompatible(cfg, mult, state); err == nil || !strings.Contains(err.Error(), "resolved live_atr_stop stop owner or multiplier changed") {
			t.Fatalf("a multiplier change while a position holds state must be refused, got %v", err)
		}
	})

	t.Run("BothSavePathsPersistTheRowAndStartupBindsAndChecksIt", func(t *testing.T) {
		dir := t.TempDir()
		strat := latrITStrategy("hl-latr", "paper", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}})
		cfg, err := latrITLoad(dir, t, strat)
		if err != nil {
			t.Fatal(err)
		}
		sc := cfg.Strategies[0]
		store, err := openToolStateStore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		state := NewAppState()
		s := NewStrategyState(sc)
		state.Strategies[sc.ID] = s
		if _, err := store.LoadLiveATRStops(state, cfg); err != nil {
			t.Fatal(err)
		}
		pos := latrITPosition(sc.ID, "long", 4, 92)
		admitLiveATRStopAtOpen(sc, ATRMethodSimple, pos)
		if pos.LiveATRStop == nil || pos.LiveATRStop.Owner != liveATRStopOwnerFixed || pos.LiveATRStop.BasisATR != 4 {
			t.Fatalf("admission must stamp the owner and basis, got %+v", pos.LiveATRStop)
		}
		next := *pos.LiveATRStop
		next.BasisATR = 3
		next.LastBarCloseMs = 1_700_000_000_000
		pos.LiveATRStop = &next
		s.Positions["BTC"] = pos
		if err := store.SaveStrategyBook(s); err != nil {
			t.Fatalf("single-book save: %v", err)
		}
		reload := func(c *Config) (*AppState, []string) {
			t.Helper()
			st, _, err := LoadStateWithStore(c, store)
			if err != nil {
				t.Fatal(err)
			}
			lines, err := store.LoadLiveATRStops(st, c)
			if err != nil {
				t.Fatal(err)
			}
			return st, lines
		}
		got, _ := reload(cfg)
		gp := got.Strategies[sc.ID].Positions["BTC"]
		if gp == nil || gp.LiveATRStop == nil || gp.LiveATRStop.BasisATR != 3 || gp.LiveATRStop.LastBarCloseMs != 1_700_000_000_000 || gp.LiveATRStop.Conflict != "" {
			t.Fatalf("the single-book save must persist the row, got %+v", gp)
		}
		next2 := *gp.LiveATRStop
		next2.BasisATR = 2.5
		gp.LiveATRStop = &next2
		latrITSaveAll(t, store, got)
		got2, _ := reload(cfg)
		if p := got2.Strategies[sc.ID].Positions["BTC"]; p == nil || p.LiveATRStop == nil || p.LiveATRStop.BasisATR != 2.5 {
			t.Fatalf("the full save must persist the row, got %+v", p)
		}
		db, _ := store.dbForStrategy(sc.ID)
		cur := got2.Strategies[sc.ID].Positions["BTC"]
		intent := *cur.LiveATRStop
		intent.IntentStatus = liveATRStopIntentSubmitting
		if err := db.persistLiveATRStop(got2.Strategies[sc.ID], ScopePaper, "BTC", cur, &intent, cur.LiveATRStop.Version+7); err == nil {
			t.Fatal("a stale version must be refused by the compare-and-set")
		}
		back := *cur.LiveATRStop
		back.LastBarCloseMs = 1
		back.Version = cur.LiveATRStop.Version + 1
		if err := db.persistLiveATRStop(got2.Strategies[sc.ID], ScopePaper, "BTC", cur, &back, cur.LiveATRStop.Version); err == nil || !strings.Contains(err.Error(), "backwards") {
			t.Fatalf("a processed bar must never move backwards, got %v", err)
		}
		intent.Version = cur.LiveATRStop.Version + 1
		if err := db.persistLiveATRStop(got2.Strategies[sc.ID], ScopePaper, "BTC", cur, &intent, cur.LiveATRStop.Version); err != nil {
			t.Fatalf("the intent write: %v", err)
		}
		got3, lines := reload(cfg)
		if p := got3.Strategies[sc.ID].Positions["BTC"]; p == nil || p.LiveATRStop == nil || p.LiveATRStop.IntentStatus != liveATRStopIntentSubmitting {
			t.Fatalf("the saved intent must survive a restart, got %+v", p)
		}
		if !strings.Contains(strings.Join(lines, "\n"), "is unresolved") {
			t.Fatalf("startup must report the unresolved intent, got %v", lines)
		}

		conflictCfg, err := latrITLoad(dir, t, latrITStrategy("hl-latr", "paper", map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.5}}))
		if err != nil {
			t.Fatal(err)
		}
		got4, lines := reload(conflictCfg)
		p4 := got4.Strategies[sc.ID].Positions["BTC"]
		if p4 == nil || p4.LiveATRStop == nil || !strings.Contains(p4.LiveATRStop.Conflict, "tighten_only") || liveATRStopConflictHold(got4.Strategies[sc.ID], "BTC") == "" {
			t.Fatalf("a changed policy must mark a conflict, got %+v lines=%v", p4, lines)
		}
		if liveATRStopRequestFor(conflictCfg.Strategies[0], p4) != nil {
			t.Fatal("a conflicting position must request no ATR observation")
		}
		if why := liveATRStopStoredConflict(store, conflictCfg, conflictCfg.Strategies[0]); !strings.Contains(why, "new exposure holds") {
			t.Fatalf("manual-add must hold on a stored conflict, got %q", why)
		}
		if why := liveATRStopStoredConflict(store, cfg, sc); why != "" {
			t.Fatalf("a matching configuration must not hold, got %q", why)
		}

		if _, err := db.db.Exec(`UPDATE hl_atr_stop_state SET position_id = 'old-position'`); err != nil {
			t.Fatal(err)
		}
		got5, lines := reload(cfg)
		if p := got5.Strategies[sc.ID].Positions["BTC"]; p == nil || p.LiveATRStop != nil {
			t.Fatalf("a row for another position must not attach, got %+v", p)
		}
		if !strings.Contains(strings.Join(lines, "\n"), "not attached") {
			t.Fatalf("startup must report the unbound row, got %v", lines)
		}
		delete(got5.Strategies[sc.ID].Positions, "BTC")
		latrITSaveAll(t, store, got5)
		var n int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM hl_atr_stop_state`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("a flat save must clear the rows, got n=%d err=%v", n, err)
		}
	})
}

func TestLiveATRStopObservationContract(t *testing.T) {
	env := latrITSetup(t, 100, 2, 40,
		latrITStrategy("hl-latr-a", "paper", map[string]any{"strategy_engine": "python", "stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}),
		latrITStrategy("hl-latr-b", "paper", map[string]any{"strategy_engine": "python", "stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}),
		latrITStrategy("hl-latr-off", "paper", map[string]any{"strategy_engine": "python", "stop_loss_atr_mult": 2}))
	scA := env.sc(t, "hl-latr-a")
	posA := latrITPosition(scA.ID, "long", 4, 92)
	admitLiveATRStopAtOpen(scA, ATRMethodSimple, posA)
	ctxA := positionCtxForCheck(scA, posA, env.cfg.Regime)
	if ctxA.StopATR == nil || ctxA.StopATR.Timeframe != "1h" || ctxA.StopATR.Period != 14 || ctxA.StopATR.Method != ATRMethodSimple {
		t.Fatalf("an admitted position must request the closed-bar ATR, got %+v", ctxA.StopATR)
	}
	res, _, price, ok := runHyperliquidCheck(&scA, env.prices, ctxA, env.cfg.Regime, ATRMethodSimple, NewMultiNotifier(), env.logger(scA.ID), nil, env.feed)
	if !ok || res == nil || res.StopATR == nil {
		t.Fatalf("the single check must echo stop_atr, ok=%t res=%+v\n%s", ok, res, env.log.String())
	}
	echo := res.StopATR
	if echo.Held || echo.BarCloseMs != env.cutMs || echo.IntervalMs != htfITHour || echo.BarOpenMs != env.cutMs-htfITHour || !latrITNear(echo.ATR, 2) || echo.InputSHA256 == "" {
		t.Fatalf("the echo must carry the latest closed bar and a closed-only ATR of 2 (the forming bar has range 40), got %+v", echo)
	}
	if status, why := validateStopATREcho(ctxA.StopATR, echo, price, 0); status != stopATRAccepted {
		t.Fatalf("the real echo must be accepted, got %v %s", status, why)
	}
	if status, _ := validateStopATREcho(ctxA.StopATR, echo, price, echo.BarCloseMs); status != stopATRRepeat {
		t.Fatalf("a processed bar must be a repeat, got %v", status)
	}
	mutate := func(fn func(e *StopATREcho)) *StopATREcho {
		cp := *echo
		fn(&cp)
		return &cp
	}
	for name, c := range map[string]struct {
		echo   *StopATREcho
		price  float64
		last   int64
		reason string
	}{
		"forming bar":        {mutate(func(e *StopATREcho) { e.BarCloseMs = e.CutoffMs + htfITHour; e.BarOpenMs = e.CutoffMs }), price, 0, "forming_bar"},
		"stale bar":          {mutate(func(e *StopATREcho) { e.BarCloseMs -= htfITHour; e.BarOpenMs -= htfITHour }), price, 0, "stale_bar"},
		"older than seen":    {echo, price, echo.BarCloseMs + htfITHour, "stale_bar"},
		"missing echo":       {nil, price, 0, "echo_missing"},
		"non-finite ATR":     {mutate(func(e *StopATREcho) { e.ATR = math.Inf(1) }), price, 0, "atr_invalid"},
		"zero ATR":           {mutate(func(e *StopATREcho) { e.ATR = 0 }), price, 0, "atr_invalid"},
		"ATR above half":     {mutate(func(e *StopATREcho) { e.ATR = 60 }), price, 0, "atr_out_of_range"},
		"held by the script": {mutate(func(e *StopATREcho) { e.Held = true; e.HoldReason = "closed_history_unavailable: x" }), price, 0, "observation_held"},
		"method mismatch":    {mutate(func(e *StopATREcho) { e.Method = ATRMethodWilder }), price, 0, "echo_mismatch"},
		"interval mismatch":  {mutate(func(e *StopATREcho) { e.IntervalMs = 60_000 }), price, 0, "interval_mismatch"},
		"no verified price":  {echo, 0, 0, "no_reference_price"},
	} {
		if status, why := validateStopATREcho(ctxA.StopATR, c.echo, c.price, c.last); status != stopATRHold || !strings.Contains(why, c.reason) {
			t.Fatalf("%s: want a hold containing %q, got %v %q", name, c.reason, status, why)
		}
	}

	bad := ctxA
	badReq := *ctxA.StopATR
	badReq.Method = "ewm"
	bad.StopATR = &badReq
	resBad, _, _, okBad := runHyperliquidCheck(&scA, env.prices, bad, env.cfg.Regime, ATRMethodSimple, NewMultiNotifier(), env.logger(scA.ID), nil, env.feed)
	if !okBad || resBad == nil || resBad.StopATR == nil || !resBad.StopATR.Held || !strings.Contains(resBad.StopATR.HoldReason, "request_invalid") {
		t.Fatalf("a malformed request must hold the observation and never fail the check, ok=%t res=%+v", okBad, resBad)
	}

	scOff := env.sc(t, "hl-latr-off")
	posOff := latrITPosition(scOff.ID, "long", 4, 92)
	ctxOff := positionCtxForCheck(scOff, posOff, env.cfg.Regime)
	if ctxOff.StopATR != nil {
		t.Fatalf("an absent block must send no request, got %+v", ctxOff.StopATR)
	}
	if args, err := appendStopATRArg([]string{"x"}, ctxOff); err != nil || len(args) != 1 {
		t.Fatalf("an absent block must leave the argv unchanged, got %v %v", args, err)
	}
	slotOff, err := buildHyperliquidBatchSlotWithSide(scOff, ctxOff, env.cfg.Regime, regimeSideResolution{})
	if err != nil || slotOff.StopATR != nil {
		t.Fatalf("an absent block must send no batch slot field, got %s %v", slotOff.StopATR, err)
	}
	resOff, _, _, okOff := runHyperliquidCheck(&scOff, env.prices, ctxOff, env.cfg.Regime, ATRMethodSimple, NewMultiNotifier(), env.logger(scOff.ID), nil, env.feed)
	if !okOff || resOff == nil || resOff.StopATR != nil {
		t.Fatalf("an absent block must get no stop_atr echo, got %+v", resOff)
	}

	state, _ := latrITState(env, scA, posA)
	scB := env.sc(t, "hl-latr-b")
	posB := latrITPosition(scB.ID, "long", 4, 92)
	admitLiveATRStopAtOpen(scB, ATRMethodSimple, posB)
	state.Strategies[scB.ID].Positions["BTC"] = posB
	mu := &sync.RWMutex{}
	batch := runHyperliquidBatchPrePass(env.cfg.Strategies, state, mu, env.cfg, env.prices, NewMultiNotifier(), func(format string, a ...any) { fmt.Fprintf(env.log, format+"\n", a...) }, env.feed)
	for _, id := range []string{scA.ID, scB.ID} {
		out, ok := batch.lookup(id)
		if !ok || out.Result == nil || out.Result.StopATR == nil {
			t.Fatalf("batch slot %s must echo stop_atr, got %+v\n%s", id, out, env.log.String())
		}
		b := out.Result.StopATR
		if b.BarCloseMs != echo.BarCloseMs || b.ATR != echo.ATR || b.InputSHA256 != echo.InputSHA256 || b.Held {
			t.Fatalf("batch slot %s must accept the same closed bar as the single check, got %+v want %+v", id, b, echo)
		}
	}
	reused, _, _, okReuse := runHyperliquidCheck(&scA, env.prices, positionCtxForCheck(scA, posA, env.cfg.Regime), env.cfg.Regime, ATRMethodSimple, NewMultiNotifier(), env.logger(scA.ID), batch, env.feed)
	if !okReuse || reused == nil || reused.StopATR == nil || reused.StopATR.InputSHA256 != echo.InputSHA256 {
		t.Fatalf("the step must reuse the batch slot echo, got %+v", reused)
	}
	changed := positionCtxForCheck(scA, posA, env.cfg.Regime)
	wilder := *changed.StopATR
	wilder.Method = ATRMethodWilder
	changed.StopATR = &wilder
	env.log.Reset()
	fallback, _, _, okFallback := runHyperliquidCheck(&scA, env.prices, changed, env.cfg.Regime, ATRMethodSimple, NewMultiNotifier(), env.logger(scA.ID), batch, env.feed)
	if !okFallback || fallback == nil || fallback.StopATR == nil || fallback.StopATR.Method != ATRMethodWilder || fallback.StopATR.BarCloseMs != echo.BarCloseMs {
		t.Fatalf("a changed request must fall back to the same-cycle single check with its own request, got %+v\n%s", fallback, env.log.String())
	}
	if !strings.Contains(env.log.String(), "Batched check inputs changed") {
		t.Fatalf("the fallback must be the same-cycle single check\n%s", env.log.String())
	}

	missing := &marketFeedContext{Enabled: true, Requirements: env.feed.Requirements, Snapshot: &marketSnapshot{Version: marketSnapshotVersion, SealedAt: time.Now().UTC(),
		keys: map[marketFeedKey]*marketSnapshotKey{}, mids: map[string]feedMid{"BTC": {Px: 100, RecvAt: time.Now().UTC(), Source: "test"}},
		funding: map[string]feedFunding{}, observations: map[feedObservationKey]*marketSnapshotObservation{}}, Interval: env.cfg.IntervalSeconds}
	resMiss, _, _, okMiss := runHyperliquidCheck(&scA, env.prices, ctxA, env.cfg.Regime, ATRMethodSimple, NewMultiNotifier(), env.logger(scA.ID), nil, missing)
	if !okMiss || resMiss == nil || resMiss.Degraded == "" || resMiss.StopATR != nil {
		t.Fatalf("a sealed-feed miss must degrade the check with no observation and no private fetch, got ok=%t %+v", okMiss, resMiss)
	}
}

func TestLiveATRStopPaperPerps(t *testing.T) {
	type stepCase struct {
		name        string
		extra       map[string]any
		side        string
		entryATR    float64
		trigger     float64
		closedRange float64
		preset      func(p *Position)
		wantTrigger float64
		wantBasis   float64
		wantClosed  bool
		wantNoWiden bool
	}
	cases := []stepCase{
		{name: "fixed long tightens", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, side: "long", entryATR: 4, trigger: 92, closedRange: 2, wantTrigger: 96, wantBasis: 2},
		{name: "fixed short tightens", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, side: "short", entryATR: 4, trigger: 108, closedRange: 2, wantTrigger: 104, wantBasis: 2},
		{name: "fixed long higher ATR never widens under tighten_only", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, side: "long", entryATR: 1.5, trigger: 97, closedRange: 2, wantTrigger: 97, wantBasis: 1.5},
		{name: "fixed long bounded widen respects the ATR cap", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.25}}, side: "long", entryATR: 1.5, trigger: 97, closedRange: 2, wantTrigger: 96.25, wantBasis: 1.875},
		{name: "fixed short bounded widen respects the ATR cap", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.25}}, side: "short", entryATR: 1.5, trigger: 103, closedRange: 2, wantTrigger: 103.75, wantBasis: 1.875},
		{name: "a protective move blocks widening", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.25}}, side: "long", entryATR: 1.5, trigger: 97, closedRange: 2,
			preset: func(p *Position) {
				st := *p.LiveATRStop
				st.InitialTriggerPx, st.InitialDistance, st.BookedTriggerPx = 97, 3, 97
				p.LiveATRStop = &st
				p.StopLossTriggerPx = 97.5
			}, wantTrigger: 97.5, wantBasis: 1.5, wantNoWiden: true},
		{name: "trailing long tightens", extra: map[string]any{"trailing_stop_atr_mult": 2, "live_atr_stop": map[string]any{}}, side: "long", entryATR: 4, trigger: 92, closedRange: 2, wantTrigger: 96, wantBasis: 2},
		{name: "trailing short bounded widen", extra: map[string]any{"trailing_stop_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.25}}, side: "short", entryATR: 1.5, trigger: 103, closedRange: 2, wantTrigger: 103.75, wantBasis: 1.875},
		{name: "the incumbent breach wins before an ATR change", extra: map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, side: "long", entryATR: 0.25, trigger: 99.5, closedRange: 2,
			preset: func(p *Position) {
				st := *p.LiveATRStop
				st.InitialTriggerPx, st.InitialDistance, st.BookedTriggerPx = 99.5, 0.5, 99.5
				p.LiveATRStop = &st
				p.StopLossTriggerPx = 100.5
			}, wantClosed: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := latrITSetup(t, 100, c.closedRange, 40, latrITStrategy("hl-latr", "paper", c.extra))
			sc := env.sc(t, "hl-latr")
			pos := latrITPosition(sc.ID, c.side, c.entryATR, c.trigger)
			state, s := latrITState(env, sc, pos)
			if c.preset != nil {
				c.preset(pos)
			}
			mu := &sync.RWMutex{}
			store, err := openToolStateStore(env.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			latrITStep(t, env, sc, state, store, mu, nil)
			got := latrITPos(mu, s)
			if c.wantClosed {
				if got != nil && got.Quantity > 0 {
					t.Fatalf("the breached incumbent must close the position first, got %+v\n%s", got, env.log.String())
				}
				return
			}
			if got == nil || got.LiveATRStop == nil {
				t.Fatalf("the position must stay open with state\n%s", env.log.String())
			}
			if !latrITNear(got.StopLossTriggerPx, c.wantTrigger) || !latrITNear(got.LiveATRStop.BasisATR, c.wantBasis) || got.LiveATRStop.NoWiden != c.wantNoWiden {
				t.Fatalf("trigger=%g basis=%g noWiden=%t, want %g %g %t; state=%+v\n%s", got.StopLossTriggerPx, got.LiveATRStop.BasisATR, got.LiveATRStop.NoWiden, c.wantTrigger, c.wantBasis, c.wantNoWiden, got.LiveATRStop, env.log.String())
			}
			if got.LiveATRStop.LastBarCloseMs != env.cutMs {
				t.Fatalf("the accepted bar must be consumed, got %d want %d", got.LiveATRStop.LastBarCloseMs, env.cutMs)
			}
			before := *got
			latrITStep(t, env, sc, state, store, mu, nil)
			again := latrITPos(mu, s)
			if again == nil || !latrITNear(again.StopLossTriggerPx, before.StopLossTriggerPx) || again.LiveATRStop.BasisATR != before.LiveATRStop.BasisATR {
				t.Fatalf("a repeated bar must change nothing, got %+v", again)
			}
			if c.entryATR == 4 && got.EntryATR != 4 {
				t.Fatalf("the entry ATR must stay frozen, got %g", got.EntryATR)
			}
		})
	}
}

func TestLiveATRStopPythonTwinMatchesGoDecision(t *testing.T) {
	root := htfITRoot(t)
	python := filepath.Join(root, ".venv", "bin", "python3")
	type scenario struct {
		Policy    string  `json:"policy"`
		Ratio     float64 `json:"ratio"`
		Owner     string  `json:"owner"`
		Side      string  `json:"side"`
		Anchor    float64 `json:"anchor"`
		Mark      float64 `json:"mark"`
		HighWater float64 `json:"high_water"`
		Entry     float64 `json:"entry"`
		Basis     float64 `json:"basis"`
		Closed    float64 `json:"closed"`
		Mult      float64 `json:"mult"`
		Incumbent float64 `json:"incumbent"`
		InitDist  float64 `json:"init_dist"`
		NoWiden   bool    `json:"no_widen"`
	}
	var scenarios []scenario
	for _, policy := range []struct {
		name  string
		ratio float64
	}{{liveATRStopPolicyTighten, 0}, {liveATRStopPolicyBounded, 1.25}, {liveATRStopPolicyBounded, 1.5}} {
		for _, owner := range []string{liveATRStopOwnerFixed, liveATRStopOwnerTrail} {
			for _, side := range []string{"long", "short"} {
				for _, closed := range []float64{0.5, 1.5, 2, 3, 6} {
					for _, noWiden := range []bool{false, true} {
						for _, mark := range []float64{100, 101.5, 98.2} {
							incumbent := 96.0
							if side == "short" {
								incumbent = 104.0
							}
							scenarios = append(scenarios, scenario{Policy: policy.name, Ratio: policy.ratio, Owner: owner, Side: side, Anchor: 100, Mark: mark,
								HighWater: 100.5, Entry: 2, Basis: 2, Closed: closed, Mult: 2, Incumbent: incumbent, InitDist: 4, NoWiden: noWiden})
						}
					}
				}
			}
		}
	}
	blob, err := json.Marshal(scenarios)
	if err != nil {
		t.Fatal(err)
	}
	script := `import json, sys, importlib.util
spec = importlib.util.spec_from_file_location("latr_twin", sys.argv[1])
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
out = []
for s in json.load(sys.stdin):
    def frac(basis, s=s):
        return min(s["mult"] * basis / s["anchor"], 0.5)
    d = mod.decide(policy=s["policy"], ratio=s["ratio"], owner=s["owner"], side=s["side"], anchor=s["anchor"], mark=s["mark"],
                   high_water=s["high_water"], entry_atr=s["entry"], basis_atr=s["basis"], closed_atr=s["closed"],
                   fraction_at=frac, incumbent=s["incumbent"], initial_distance=s["init_dist"], no_widen=s["no_widen"])
    out.append({"action": d["action"], "basis": d.get("basis", 0.0), "trigger": d.get("trigger", 0.0), "reason": d.get("reason", "")})
print(json.dumps(out))
`
	scriptPath := filepath.Join(t.TempDir(), "twin.py")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, scriptPath, filepath.Join(root, "backtest", "live_atr_stop.py"))
	cmd.Stdin = bytes.NewReader(blob)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("twin: %v\n%s", err, stderr.String())
	}
	var py []struct {
		Action  string  `json:"action"`
		Basis   float64 `json:"basis"`
		Trigger float64 `json:"trigger"`
		Reason  string  `json:"reason"`
	}
	if err := json.Unmarshal(out, &py); err != nil {
		t.Fatal(err)
	}
	if len(py) != len(scenarios) {
		t.Fatalf("twin returned %d decisions for %d scenarios", len(py), len(scenarios))
	}
	actions := map[string]int{}
	for i, s := range scenarios {
		sc := StrategyConfig{Platform: "hyperliquid", Type: "perps"}
		mult := s.Mult
		if liveATRStopOwnerTrailing(s.Owner) {
			sc.TrailingStopATRMult = &mult
		}
		pos := &Position{AvgCost: s.Anchor, RiskAnchorPrice: s.Anchor, Side: s.Side}
		g := decideLiveATRStop(liveATRStopInput{Policy: s.Policy, Ratio: s.Ratio, Owner: s.Owner, Side: s.Side, Anchor: s.Anchor, Mark: s.Mark,
			HighWater: s.HighWater, EntryATR: s.Entry, BasisATR: s.Basis, ClosedATR: s.Closed, FixedMult: s.Mult,
			TrailPctAt: func(b float64) float64 { return effectiveTrailingStopPctBasis(sc, pos, b) }, IncumbentTrigger: s.Incumbent,
			InitialDistance: s.InitDist, NoWiden: s.NoWiden})
		p := py[i]
		actions[g.Action]++
		if g.Action != p.Action || g.Reason != p.Reason || (g.Action == liveATRStopActionTighten || g.Action == liveATRStopActionWiden) && (!latrITNear(g.BasisATR, p.Basis) || !latrITNear(g.TriggerPx, p.Trigger)) {
			t.Fatalf("scenario %d %+v: Go %+v, Python %+v", i, s, g, p)
		}
	}
	for _, want := range []string{liveATRStopActionNone, liveATRStopActionTighten, liveATRStopActionWiden} {
		if actions[want] == 0 {
			t.Fatalf("the scenarios must cover action %s, got %v", want, actions)
		}
	}
}

const latrFakeVenueSite = `import atexit, importlib.abc, importlib.machinery, json, math, os, runpy, sys
_offline = os.environ.get("LATR_OFFLINE_SITE", "")
if _offline:
    runpy.run_path(_offline)
_state_path = os.environ["LATR_FAKE_STATE"]
_state = None


def _load():
    global _state
    if _state is None:
        with open(_state_path) as fh:
            _state = json.load(fh)
        action = next((a for a in sys.argv[1:] if a in ("--sync-protection", "--update-stop-loss", "--list-open-order-oids")), "")
        _state.setdefault("calls", []).append(action or "other")
        if action and _state.get("crash_on") == action:
            with open(_state_path, "w") as fh:
                json.dump(_state, fh)
            sys.stderr.write("simulated crash before any venue call\n")
            os._exit(3)
        atexit.register(_save)
    return _state


def _save():
    with open(_state_path, "w") as fh:
        json.dump(_state, fh)


def _listed(symbol=None):
    state = _load()
    if state.get("unreadable"):
        raise RuntimeError("open orders unreadable at the fake venue")
    return [o for o in state.setdefault("orders", []) if symbol is None or o["coin"] == symbol]


def _resting(oid):
    return {"status": "ok", "response": {"type": "order", "data": {"statuses": [{"resting": {"oid": oid}}]}}}


class FakeHyperliquidExchangeAdapter:
    def __init__(self, *a, **k):
        _load()

    def open_order_oids(self, symbol):
        return {int(o["oid"]) for o in _listed(symbol)}

    def frontend_open_orders(self, symbol=None):
        return [dict(o) for o in _listed(symbol)]

    def lot_size_decimals(self, coin):
        return 5

    def round_perps_trigger_px(self, symbol, px):
        return float(f"{float(px):.5g}")

    def perps_trigger_px_tick(self, symbol, px):
        return 10 ** (math.floor(math.log10(float(px))) - 4)

    def floor_size(self, symbol, sz):
        return float(sz)

    def lookup_fill_fee_by_oid(self, oid, since_ms):
        return None

    def place_stop_loss(self, symbol, size, trigger_px, is_buy, *a, **k):
        state = _load()
        state["next_oid"] = state.get("next_oid", 600) + 1
        oid = state["next_oid"]
        state.setdefault("orders", []).append({"oid": oid, "coin": symbol, "side": "B" if is_buy else "A", "sz": str(size),
                                               "reduceOnly": True, "isTrigger": True, "orderType": "Stop Market", "triggerPx": str(trigger_px)})
        state.setdefault("placed", []).append({"oid": oid, "trigger": trigger_px, "size": size})
        return _resting(oid)

    def _cancel(self, symbol, oid):
        state = _load()
        if state.get("cancel_reject"):
            return {"status": "ok", "response": {"type": "cancel", "data": {"statuses": [{"error": "cancel rejected by the fake venue"}]}}}
        state["orders"] = [o for o in state.get("orders", []) if int(o["oid"]) != int(oid)]
        state.setdefault("cancelled", []).append(int(oid))
        return {"status": "ok", "response": {"type": "cancel", "data": {"statuses": ["success"]}}}

    def cancel_order_by_oid(self, symbol, oid):
        return self._cancel(symbol, oid)

    def cancel_trigger_order(self, symbol, oid, *a, **k):
        return self._cancel(symbol, oid)

    def modify_stop_loss(self, symbol, oid, size, trigger_px, is_buy, *a, **k):
        state = _load()
        for o in state.get("orders", []):
            if int(o["oid"]) == int(oid):
                o["triggerPx"] = str(trigger_px)
                o["sz"] = str(size)
        state.setdefault("modified", []).append({"oid": int(oid), "trigger": trigger_px})
        return _resting(int(oid))


class _FakeAdapterFinder(importlib.abc.MetaPathFinder):
    def find_spec(self, name, path, target=None):
        if name != "platforms.hyperliquid.adapter":
            return None
        spec = importlib.machinery.PathFinder.find_spec(name, path)
        if spec is None or spec.loader is None:
            return None
        original = spec.loader.exec_module

        def exec_module(module):
            original(module)
            module.HyperliquidExchangeAdapter = FakeHyperliquidExchangeAdapter

        spec.loader.exec_module = exec_module
        return spec


sys.meta_path.insert(0, _FakeAdapterFinder())
`

type latrVenue struct {
	t     *testing.T
	state string
}

type latrVenueState struct {
	Orders    []map[string]any `json:"orders"`
	Placed    []map[string]any `json:"placed"`
	Cancelled []int64          `json:"cancelled"`
	Modified  []map[string]any `json:"modified"`
	Calls     []string         `json:"calls"`
}

func newLatrVenue(t *testing.T, root string, orders []map[string]any) *latrVenue {
	t.Helper()
	dir := t.TempDir()
	v := &latrVenue{t: t, state: filepath.Join(dir, "venue.json")}
	if err := os.WriteFile(filepath.Join(dir, "sitecustomize.py"), []byte(latrFakeVenueSite), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LATR_OFFLINE_SITE", filepath.Join(root, "shared_scripts", "testdata", "htf_offline", "sitecustomize.py"))
	t.Setenv("LATR_FAKE_STATE", v.state)
	t.Setenv("PYTHONPATH", dir)
	v.write(map[string]any{"orders": orders})
	return v
}

func (v *latrVenue) write(state map[string]any) {
	v.t.Helper()
	b, err := json.Marshal(state)
	if err != nil {
		v.t.Fatal(err)
	}
	if err := os.WriteFile(v.state, b, 0o600); err != nil {
		v.t.Fatal(err)
	}
}

func (v *latrVenue) raw() map[string]any {
	v.t.Helper()
	b, err := os.ReadFile(v.state)
	if err != nil {
		v.t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		v.t.Fatal(err)
	}
	return out
}

func (v *latrVenue) set(key string, value any) {
	v.t.Helper()
	s := v.raw()
	if value == nil {
		delete(s, key)
	} else {
		s[key] = value
	}
	v.write(s)
}

func (v *latrVenue) read() latrVenueState {
	v.t.Helper()
	b, err := os.ReadFile(v.state)
	if err != nil {
		v.t.Fatal(err)
	}
	var out latrVenueState
	if err := json.Unmarshal(b, &out); err != nil {
		v.t.Fatal(err)
	}
	return out
}

func latrStopOrder(oid int64, side string, size, trigger float64) map[string]any {
	closeSide := "A"
	if side == "short" {
		closeSide = "B"
	}
	return map[string]any{"oid": oid, "coin": "BTC", "side": closeSide, "sz": fmt.Sprint(size), "reduceOnly": true, "isTrigger": true,
		"orderType": "Stop Market", "triggerPx": fmt.Sprint(trigger)}
}

func latrITLiveStep(t *testing.T, e *latrITEnv, sc StrategyConfig, state *AppState, store *StateStore, mu *sync.RWMutex, liqPx float64, fetched bool) {
	t.Helper()
	s := state.Strategies[sc.ID]
	db, err := store.dbForStrategy(sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	part := partitionFor(sc)
	sr := &scopeCycleRisk{Partition: part, Config: partitionRiskConfig(e.cfg, part)}
	mu.RLock()
	pos, hasPos := readHLPerpsPosition(sc, s, "BTC", e.cfg.Regime)
	cash := s.Cash
	mu.RUnlock()
	liq := map[string]float64{}
	net := map[string]string{}
	if hasPos && liqPx > 0 {
		liq["BTC"] = liqPx
		net["BTC"] = pos.Ctx.Side
	}
	x := &hlPerpsStep{sc: sc, mu: mu, logger: e.logger(sc.ID), stratState: s, notifier: NewMultiNotifier(), cfg: e.cfg, stratDB: db, store: store, state: state,
		sr: sr, prices: e.prices, feedCtx: e.feed, intervals: map[string]int{sc.ID: 3600}, stratScope: part.Scope, hlScaleInCash: cash,
		cbManageOnly: true, hlLiquidationPx: liq, hlNetSideByCoin: net, hlStateFetched: fetched}
	if hasPos {
		x.hlPosCtx, x.hlPosSide, x.hlPosQty, x.hlAvgCost = pos.Ctx, pos.Ctx.Side, pos.Ctx.Quantity, pos.Ctx.AvgCost
		x.hlPosLeverage, x.hlEntryATR, x.hlPosSnapshot = pos.Leverage, pos.EntryATR, pos.Snapshot
		x.hlStopLossOID, x.hlStopLossTriggerPx, x.hlStopLossHighWaterPx = pos.StopLossOID, pos.StopLossTriggerPx, pos.StopLossHighWaterPx
	}
	runHyperliquidPerpsStep(x)
}

func latrITLiveSetup(t *testing.T, extra map[string]any, side string, entryATR, trigger float64) (*latrITEnv, StrategyConfig, *latrVenue, *StateStore, *AppState, *sync.RWMutex) {
	t.Helper()
	setNoEdgeLiveCredentials(t)
	env := latrITSetup(t, 100, 2, 40, latrITStrategy("hl-latr-live", "live", extra))
	venue := newLatrVenue(t, env.root, []map[string]any{latrStopOrder(501, side, 1, trigger)})
	sc := env.sc(t, "hl-latr-live")
	store, err := openToolStateStore(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	pos := latrITPosition(sc.ID, side, entryATR, trigger)
	pos.StopLossOID = 501
	state, _ := latrITState(env, sc, pos)
	if _, err := store.LoadLiveATRStops(state, env.cfg); err != nil {
		t.Fatal(err)
	}
	mu := &sync.RWMutex{}
	latrITSaveAll(t, store, state)
	return env, sc, venue, store, state, mu
}

func latrITReload(t *testing.T, env *latrITEnv, store *StateStore) (*AppState, []string) {
	t.Helper()
	st, _, err := LoadStateWithStore(env.cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := store.LoadLiveATRStops(st, env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	return st, lines
}

func TestLiveATRStopLivePerpsAndRecovery(t *testing.T) {
	t.Run("FixedTightenSurvivesARestartAfterSubmission", func(t *testing.T) {
		env, sc, venue, store, state, mu := latrITLiveSetup(t, map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, "long", 4, 92)
		latrITLiveStep(t, env, sc, state, store, mu, 0, false)
		got := latrITPos(mu, state.Strategies[sc.ID])
		v := venue.read()
		if got == nil || got.LiveATRStop == nil || got.StopLossOID <= 0 || got.StopLossOID == 501 || !latrITNear(got.StopLossTriggerPx, 96) || got.LiveATRStop.BasisATR != 2 || got.LiveATRStop.IntentStatus != "" {
			t.Fatalf("the fixed stop must be replaced at the tighter trigger through the protection sync, got %+v venue=%+v\n%s", got, v, env.log.String())
		}
		if len(v.Orders) != 1 || len(v.Placed) != 1 || len(v.Cancelled) != 1 || v.Cancelled[0] != 501 {
			t.Fatalf("the venue must hold exactly the replacement, got %+v", v)
		}
		db, _ := store.dbForStrategy(sc.ID)
		var intentStatus string
		var requested float64
		if err := db.db.QueryRow(`SELECT intent_status, intent_requested_trigger_px FROM hl_atr_stop_state`).Scan(&intentStatus, &requested); err != nil || intentStatus != liveATRStopIntentSubmitting || !latrITNear(requested, 96) {
			t.Fatalf("the intent must be durable before the venue write, got %q %g %v", intentStatus, requested, err)
		}

		venue.set("unreadable", true)
		restarted, lines := latrITReload(t, env, store)
		if p := restarted.Strategies[sc.ID].Positions["BTC"]; p == nil || p.StopLossOID != 501 || p.LiveATRStop == nil || p.LiveATRStop.IntentStatus != liveATRStopIntentSubmitting {
			t.Fatalf("a restart before the outcome save must load the old stop and the open intent, got %+v", p)
		}
		if !strings.Contains(strings.Join(lines, "\n"), "is unresolved") {
			t.Fatalf("startup must report the open intent, got %v", lines)
		}
		mu2 := &sync.RWMutex{}
		latrITLiveStep(t, env, sc, restarted, store, mu2, 0, false)
		held := latrITPos(mu2, restarted.Strategies[sc.ID])
		if held == nil || held.LiveATRStop.IntentStatus == "" || !strings.HasPrefix(held.LiveATRStop.HoldReason, "intent_reconcile_unreadable") {
			t.Fatalf("an unreadable book must hold the intent, got %+v", held.LiveATRStop)
		}
		if n := len(venue.read().Placed); n != 1 {
			t.Fatalf("an unreadable reconcile must write nothing, placed=%d", n)
		}
		venue.set("unreadable", nil)
		latrITLiveStep(t, env, sc, restarted, store, mu2, 0, false)
		adopted := latrITPos(mu2, restarted.Strategies[sc.ID])
		if adopted == nil || adopted.StopLossOID != got.StopLossOID || !latrITNear(adopted.StopLossTriggerPx, 96) || adopted.LiveATRStop.IntentStatus != "" || adopted.LiveATRStop.BasisATR != 2 || adopted.LiveATRStop.LastBarCloseMs != env.cutMs {
			t.Fatalf("reconcile must adopt the one matching stop and consume the bar, got %+v %+v\n%s", adopted, adopted.LiveATRStop, env.log.String())
		}
		if v := venue.read(); len(v.Placed) != 1 || len(v.Orders) != 1 {
			t.Fatalf("one accounted outcome per bar: no second replacement, got %+v", v)
		}
		latrITSaveAll(t, store, restarted)
		after, lines := latrITReload(t, env, store)
		if p := after.Strategies[sc.ID].Positions["BTC"]; p == nil || p.LiveATRStop == nil || p.LiveATRStop.IntentStatus != "" || strings.Contains(strings.Join(lines, "\n"), "is unresolved") {
			t.Fatalf("after the commit a restart must find no intent, got %+v lines=%v", p, lines)
		}
		mu3 := &sync.RWMutex{}
		latrITLiveStep(t, env, sc, after, store, mu3, 0, false)
		if v := venue.read(); len(v.Placed) != 1 {
			t.Fatalf("a repeated bar after the commit must not write again, got %+v", v)
		}
	})

	t.Run("ACrashBeforeSubmissionRetriesTheBar", func(t *testing.T) {
		env, sc, venue, store, state, mu := latrITLiveSetup(t, map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, "long", 4, 92)
		venue.set("crash_on", "--sync-protection")
		latrITLiveStep(t, env, sc, state, store, mu, 0, false)
		first := latrITPos(mu, state.Strategies[sc.ID])
		if first == nil || first.StopLossOID != 501 || first.LiveATRStop.IntentStatus != liveATRStopIntentUnknown || first.LiveATRStop.LastBarCloseMs != 0 {
			t.Fatalf("a failed write with no reply must keep an unknown intent and not consume the bar, got %+v %+v", first, first.LiveATRStop)
		}
		if v := venue.read(); len(v.Placed) != 0 || len(v.Cancelled) != 0 {
			t.Fatalf("the crash happened before any venue call, got %+v", v)
		}
		venue.set("crash_on", nil)
		latrITLiveStep(t, env, sc, state, store, mu, 0, false)
		second := latrITPos(mu, state.Strategies[sc.ID])
		if second == nil || second.StopLossOID == 501 || !latrITNear(second.StopLossTriggerPx, 96) || second.LiveATRStop.IntentStatus != "" || second.LiveATRStop.LastBarCloseMs != env.cutMs {
			t.Fatalf("reconcile must see the old stop resting, clear the intent and retry the bar, got %+v %+v\n%s", second, second.LiveATRStop, env.log.String())
		}
		if v := venue.read(); len(v.Placed) != 1 || len(v.Orders) != 1 {
			t.Fatalf("the retry must place exactly one replacement, got %+v", v)
		}
	})

	t.Run("ARejectedCancelKeepsTheIncumbentAndTheBar", func(t *testing.T) {
		env, sc, venue, store, state, mu := latrITLiveSetup(t, map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, "long", 4, 92)
		venue.set("cancel_reject", true)
		latrITLiveStep(t, env, sc, state, store, mu, 0, false)
		got := latrITPos(mu, state.Strategies[sc.ID])
		if got == nil || got.StopLossOID != 501 || !latrITNear(got.StopLossTriggerPx, 92) || got.LiveATRStop.IntentStatus != "" || got.LiveATRStop.LastBarCloseMs != 0 || got.LiveATRStop.BasisATR != 4 {
			t.Fatalf("a confirmed failure before submission must clear the intent and keep the bar, got %+v %+v\n%s", got, got.LiveATRStop, env.log.String())
		}
		if v := venue.read(); len(v.Placed) != 0 || len(v.Orders) != 1 {
			t.Fatalf("a refused cancel must leave the incumbent alone, got %+v", v)
		}
	})

	t.Run("BoundedWidenNeedsLiquidationDataAndTheBuffer", func(t *testing.T) {
		env, sc, venue, store, state, mu := latrITLiveSetup(t, map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.25}}, "long", 1.5, 97)
		latrITLiveStep(t, env, sc, state, store, mu, 0, false)
		noLiq := latrITPos(mu, state.Strategies[sc.ID])
		if noLiq.LiveATRStop.LastBarCloseMs != 0 || noLiq.LiveATRStop.HoldReason != "liquidation_data_missing" || !latrITNear(noLiq.StopLossTriggerPx, 97) {
			t.Fatalf("missing liquidation data must hold the widen without consuming the bar, got %+v", noLiq.LiveATRStop)
		}
		latrITLiveStep(t, env, sc, state, store, mu, 96.5, true)
		breach := latrITPos(mu, state.Strategies[sc.ID])
		if breach.LiveATRStop.LastBarCloseMs != env.cutMs || breach.LiveATRStop.LastDecision != "none:liquidation_buffer" || !latrITNear(breach.StopLossTriggerPx, 97) {
			t.Fatalf("a candidate inside the liquidation buffer must be a definitive no-change, got %+v", breach.LiveATRStop)
		}
		if v := venue.read(); len(v.Placed) != 0 {
			t.Fatalf("no widen may reach the venue, got %+v", v)
		}
	})

	t.Run("BoundedWidenWithSafeLiquidationRespectsTheCap", func(t *testing.T) {
		env, sc, venue, store, state, mu := latrITLiveSetup(t, map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{"policy": "bounded_widen", "max_widen_ratio": 1.25}}, "long", 1.5, 97)
		latrITLiveStep(t, env, sc, state, store, mu, 50, true)
		got := latrITPos(mu, state.Strategies[sc.ID])
		if got == nil || !latrITNear(got.StopLossTriggerPx, 96.25) || got.LiveATRStop.BasisATR != 1.875 || got.LiveATRStop.LastBarCloseMs != env.cutMs {
			t.Fatalf("the widen must stop at ratio x initial distance, got %+v %+v\n%s", got, got.LiveATRStop, env.log.String())
		}
		if v := venue.read(); len(v.Placed) != 1 || !latrITNear(v.Placed[0]["trigger"].(float64), 96.25) {
			t.Fatalf("one replacement at the capped trigger, got %+v", v)
		}
	})

	t.Run("AMissingFixedStopIsArmedWhileTheProtectionSyncHolds", func(t *testing.T) {
		unprotected := func(t *testing.T) (*latrITEnv, StrategyConfig, *latrVenue, *StateStore, *AppState, *sync.RWMutex) {
			env, sc, venue, store, state, mu := latrITLiveSetup(t, map[string]any{"stop_loss_atr_mult": 2, "live_atr_stop": map[string]any{}}, "long", 4, 92)
			p := state.Strategies[sc.ID].Positions["BTC"]
			p.StopLossOID, p.StopLossTriggerPx = 0, 0
			venue.set("orders", []any{})
			latrITSaveAll(t, store, state)
			return env, sc, venue, store, state, mu
		}
		armed := func(t *testing.T, env *latrITEnv, sc StrategyConfig, venue *latrVenue, state *AppState, mu *sync.RWMutex, hold string) {
			t.Helper()
			got := latrITPos(mu, state.Strategies[sc.ID])
			v := venue.read()
			if len(v.Placed) != 1 || !latrITNear(v.Placed[0]["trigger"].(float64), 92) || len(v.Orders) != 1 {
				t.Fatalf("%s: the main-loop arm must place one stop at the basis geometry, got %+v\n%s", hold, v, env.log.String())
			}
			if got == nil || got.StopLossOID <= 0 || !latrITNear(got.StopLossTriggerPx, 92) || got.LiveATRStop == nil || got.LiveATRStop.FrozenReason != "" {
				t.Fatalf("%s: the armed stop must be booked on an engaged position, got %+v", hold, got)
			}
			if !strings.Contains(env.log.String(), hold) {
				t.Fatalf("the protection sync must hold with %q in this cycle:\n%s", hold, env.log.String())
			}
		}

		t.Run("QueuedManualAction", func(t *testing.T) {
			env, sc, venue, store, state, mu := unprotected(t)
			if err := store.InsertPendingManualAction(PendingManualAction{StrategyID: sc.ID, Action: "update-sl", Symbol: "BTC", Side: "long", StopLossTriggerPx: 90, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			latrITLiveStep(t, env, sc, state, store, mu, 0, false)
			armed(t, env, sc, venue, state, mu, "a position-changing manual action is queued")
		})

		t.Run("UnreadableManualQueue", func(t *testing.T) {
			env, sc, venue, store, state, mu := unprotected(t)
			db, err := store.dbForStrategy(sc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.db.Exec(`ALTER TABLE pending_manual_actions RENAME TO pending_manual_actions_hidden`); err != nil {
				t.Fatal(err)
			}
			latrITLiveStep(t, env, sc, state, store, mu, 0, false)
			armed(t, env, sc, venue, state, mu, "the queued manual actions could not be read")
		})

		t.Run("UnresolvedIntentPlacesNoSecondStop", func(t *testing.T) {
			env, sc, venue, store, state, mu := unprotected(t)
			p := state.Strategies[sc.ID].Positions["BTC"]
			st := *p.LiveATRStop
			st.IntentStatus, st.IntentKind, st.IntentOldOID, st.IntentOldTriggerPx, st.IntentRequestedTriggerPx, st.IntentQty = liveATRStopIntentUnknown, liveATRStopActionTighten, 501, 92, 96, 1
			p.LiveATRStop = &st
			venue.set("unreadable", true)
			latrITLiveStep(t, env, sc, state, store, mu, 0, false)
			got := latrITPos(mu, state.Strategies[sc.ID])
			if v := venue.read(); len(v.Placed) != 0 {
				t.Fatalf("an unresolved replacement intent must block a second stop, got %+v\n%s", v, env.log.String())
			}
			if got == nil || got.LiveATRStop.IntentStatus != liveATRStopIntentUnknown || !strings.HasPrefix(got.LiveATRStop.HoldReason, "intent_reconcile_unreadable") {
				t.Fatalf("the intent must stay open until the reconcile reads the book, got %+v", got.LiveATRStop)
			}
			venue.set("unreadable", nil)
			latrITLiveStep(t, env, sc, state, store, mu, 0, false)
			resolved := latrITPos(mu, state.Strategies[sc.ID])
			if v := venue.read(); len(v.Placed) != 1 || len(v.Orders) != 1 {
				t.Fatalf("once the reconcile resolves the intent exactly one stop may rest, got %+v\n%s", v, env.log.String())
			}
			if resolved == nil || resolved.StopLossOID <= 0 || resolved.LiveATRStop.IntentStatus != "" || !resolved.LiveATRStop.NoWiden {
				t.Fatalf("the resolved intent must latch no-widen and book the re-placed stop, got %+v %+v", resolved, resolved.LiveATRStop)
			}
		})
	})

	t.Run("TrailingTightenModifiesTheStopInPlace", func(t *testing.T) {
		env, sc, venue, store, state, mu := latrITLiveSetup(t, map[string]any{"trailing_stop_atr_mult": 2, "live_atr_stop": map[string]any{}}, "short", 4, 108)
		latrITLiveStep(t, env, sc, state, store, mu, 0, false)
		got := latrITPos(mu, state.Strategies[sc.ID])
		v := venue.read()
		if got == nil || got.StopLossOID != 501 || !latrITNear(got.StopLossTriggerPx, 104) || got.LiveATRStop.BasisATR != 2 || got.LiveATRStop.IntentStatus != "" {
			t.Fatalf("the trailing stop must move to the tighter ATR trail, got %+v %+v venue=%+v\n%s", got, got.LiveATRStop, v, env.log.String())
		}
		if len(v.Modified) != 1 || len(v.Placed) != 0 {
			t.Fatalf("the trailing owner must modify the resting stop once, got %+v", v)
		}
		if got.EntryATR != 4 {
			t.Fatalf("entry ATR must stay frozen, got %g", got.EntryATR)
		}
	})
}

type latrManualRow struct {
	Initial float64
	Frozen  string
	Booked  float64
	OID     int64
}

func latrManualStateRow(t *testing.T, cfgPath, strategyID string) (latrManualRow, bool) {
	t.Helper()
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openToolStateStoreReadOnly(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db, err := store.dbForStrategy(strategyID)
	if err != nil {
		t.Fatal(err)
	}
	var row latrManualRow
	err = db.db.QueryRow(`SELECT initial_trigger_px, frozen_reason, booked_trigger_px, booked_oid FROM hl_atr_stop_state WHERE strategy_id = ?`, strategyID).Scan(&row.Initial, &row.Frozen, &row.Booked, &row.OID)
	if err != nil {
		return row, false
	}
	return row, true
}

func TestLiveATRStopLiveManualThroughTheScheduler(t *testing.T) {
	e := newMRPEnv(t, 120)
	venue := newLatrVenue(t, e.root, []map[string]any{})
	pyPath := "PYTHONPATH=" + filepath.Dir(venue.state)
	port := htfITFreePort(t)
	manual := func(id string) map[string]any {
		s := mrpManualStrategy(id, "short")
		s["close_strategy"] = map[string]any{"name": "trailing_tp_ratchet_regime"}
		s["trailing_stop_atr_mult_regime"] = mrpStopBlock()
		s["live_atr_stop"] = map[string]any{}
		return s
	}
	cfgPath := e.writeConfig("config.json", func(doc map[string]any) {
		doc["status_port"] = port
		fixed := mrpManualStrategy("latr-fixed", "short")
		fixed["close_strategy"] = map[string]any{"name": "tiered_tp_pct"}
		fixed["stop_loss_atr_mult"] = 2
		fixed["live_atr_stop"] = map[string]any{}
		doc["strategies"] = []any{manual("latr-at-fill"), manual("latr-below-mark"), manual("latr-operator"), fixed}
	})
	daemon := e.startDaemon(cfgPath, 0, pyPath)
	daemon.waitCycles(1)
	if time.Now().Second() > 35 {
		daemon.waitCycles(mrpCycles(daemon.output()) + 1)
	}
	e.settledGeneration(daemon, port, "latr-operator")
	route := mrpURL(port)
	fills := map[string]float64{}
	for _, c := range []struct {
		id    string
		delta float64
	}{{"latr-at-fill", 0}, {"latr-below-mark", 0.2}, {"latr-operator", 0}, {"latr-fixed", 0.4}} {
		fill := math.Round((mrpMark()-c.delta)*10000) / 10000
		fills[c.id] = fill
		before := len(venue.read().Placed)
		r := e.command(cfgPath, []string{pyPath, route, manualRegimeTestFillPxEnv + "=" + strconv.FormatFloat(fill, 'f', 4, 64)}, "manual-open", c.id, "--size", "0.01", "--atr", "0.5")
		if r.code != 0 || strings.Contains(r.stderr, "fallback") {
			t.Fatalf("manual-open %s must resolve the regime trail through the scheduler route:\n%s\n%s", c.id, r, mrpTimeline(daemon.output()))
		}
		v := venue.read()
		if len(v.Placed) != before+1 || !latrITNear(v.Placed[before]["trigger"].(float64), fill-1) {
			t.Fatalf("manual-open %s must place the opening trail stop at fill - 2 x ATR, fill %.4f venue %+v\n%s", c.id, fill, v, r)
		}
	}
	daemon.stop()

	moved := math.Round((fills["latr-operator"]-3)*100) / 100
	{
		cfg, err := LoadConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openToolStateStore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		db, err := store.dbForStrategy("latr-operator")
		if err != nil {
			t.Fatal(err)
		}
		var oid int64
		if err := db.db.QueryRow(`SELECT stop_loss_oid FROM pending_manual_actions WHERE strategy_id = ? AND action = 'open'`, "latr-operator").Scan(&oid); err != nil || oid <= 0 {
			t.Fatalf("queued open for latr-operator: oid=%d err=%v", oid, err)
		}
		if _, err := db.db.Exec(`UPDATE pending_manual_actions SET stop_loss_trigger_px = ? WHERE strategy_id = ? AND action = 'open'`, moved, "latr-operator"); err != nil {
			t.Fatal(err)
		}
		store.Close()
		raw := venue.raw()
		orders, _ := raw["orders"].([]any)
		for _, o := range orders {
			if m, ok := o.(map[string]any); ok && int64(m["oid"].(float64)) == oid {
				m["triggerPx"] = fmt.Sprint(moved)
			}
		}
		venue.write(raw)
	}

	cmd := exec.Command(e.bin, "--config", cfgPath, "--once")
	cmd.Dir = e.root
	cmd.Env = e.env(pyPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("scheduler --once: %v\n%s", err, out)
	}
	for _, id := range []string{"latr-at-fill", "latr-below-mark", "latr-fixed"} {
		row, ok := latrManualStateRow(t, cfgPath, id)
		if !ok || row.Frozen != "" || !latrITNear(row.Initial, fills[id]-1) {
			t.Fatalf("%s: the system-placed opening stop must be admitted on the first cycle (fill %.4f), got %+v present=%t\n%s", id, fills[id], row, ok, out)
		}
	}
	if row, ok := latrManualStateRow(t, cfgPath, "latr-operator"); !ok || row.Frozen != liveATRStopFrozenUnexplained || row.Initial != 0 {
		t.Fatalf("an operator stop off the trail geometry must stay frozen, got %+v present=%t\n%s", row, ok, out)
	}

	admitted, _ := latrManualStateRow(t, cfgPath, "latr-fixed")
	requested := math.Round((fills["latr-fixed"]-0.37)*100) / 100
	{
		cfg, err := LoadConfig(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		store, err := openToolStateStore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		db, err := store.dbForStrategy("latr-fixed")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.Exec(`UPDATE hl_atr_stop_state SET intent_status = 'unknown', intent_kind = 'tighten', intent_old_oid = ?, intent_old_trigger_px = ?, intent_requested_trigger_px = ?, intent_qty = 0.01 WHERE strategy_id = ?`, admitted.OID, admitted.Booked, requested, "latr-fixed"); err != nil {
			t.Fatal(err)
		}
		store.Close()
		raw := venue.raw()
		orders, _ := raw["orders"].([]any)
		kept := []any{}
		for _, o := range orders {
			if m, ok := o.(map[string]any); ok && int64(m["oid"].(float64)) == admitted.OID {
				continue
			}
			kept = append(kept, o)
		}
		if len(kept) != len(orders)-1 {
			t.Fatalf("the admitted stop OID %d must rest before it is removed, got %+v", admitted.OID, orders)
		}
		raw["orders"] = kept
		venue.write(raw)
	}
	placedBefore := len(venue.read().Placed)
	cmd = exec.Command(e.bin, "--config", cfgPath, "--once")
	cmd.Dir = e.root
	cmd.Env = e.env(pyPath)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("scheduler --once with an open intent: %v\n%s", err, out)
	}
	log := string(out)
	if !strings.Contains(log, "the stop leg for BTC holds while a live_atr_stop replacement outcome is unknown") || !strings.Contains(log, "widening is latched off and the existing missing-order recovery re-places the stop") {
		t.Fatalf("the first manual sync must hold the stop leg and the reconcile must resolve the lost replacement:\n%s", log)
	}
	v := venue.read()
	if len(v.Placed) != placedBefore+1 || !latrITNear(v.Placed[placedBefore]["trigger"].(float64), admitted.Booked) {
		t.Fatalf("the lost stop must be re-placed once in the same cycle at the booked trigger %.4f, got %+v\n%s", admitted.Booked, v.Placed, log)
	}
	if want := fmt.Sprintf("sl_oid=%d", int64(v.Placed[placedBefore]["oid"].(float64))); !strings.Contains(log, want) {
		t.Fatalf("the re-placed stop must be booked on the position (%s):\n%s", want, log)
	}
}
