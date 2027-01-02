package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const tradeTotalSeedStart = 1700000000

func seedTradeTotalRows(t *testing.T, db *StateDB, storageID string, trades, funding int) {
	t.Helper()
	for _, kind := range []struct {
		tradeType string
		n         int
	}{{"perps", trades}, {TradeTypeFunding, funding}} {
		if kind.n == 0 {
			continue
		}
		if _, err := db.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
			INSERT INTO trades (strategy_id, timestamp, symbol, side, quantity, price, value, trade_type, details)
			SELECT ?, strftime('%Y-%m-%dT%H:%M:%SZ', ? + i * 60, 'unixepoch'), 'ETH', 'buy', 1, 2000, 2000, ?, '' FROM n`,
			kind.n, storageID, tradeTotalSeedStart, kind.tradeType); err != nil {
			t.Fatalf("seed %d %s rows for %s: %v", kind.n, kind.tradeType, storageID, err)
		}
	}
}

func tradeTotalRowCount(t *testing.T, db *StateDB, storageID string) int {
	t.Helper()
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM trades WHERE strategy_id = ? AND trade_type <> 'funding'`, storageID).Scan(&n); err != nil {
		t.Fatalf("count rows of %s: %v", storageID, err)
	}
	return n
}

func tradeTotalStrategy(id, storageID, source, mode string) StrategyConfig {
	return StrategyConfig{ID: id, StorageStrategyID: storageID, PaperSource: source, Type: "perps", Platform: "hyperliquid", Symbol: "ETH",
		Args: []string{"sma", "ETH", "1h", "--mode=" + mode}, Capital: 1000, MaxDrawdownPct: 50}
}

func tradeTotalSourcesConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	return &Config{
		DBFile:      filepath.Join(dir, "live.db"),
		PaperDBFile: filepath.Join(dir, "paper.db"),
		PaperSources: []PaperSourceConfig{
			{ID: "alpha", DBFile: filepath.Join(dir, "alpha.db")},
			{ID: "beta", DBFile: filepath.Join(dir, "beta.db")},
		},
		Strategies: []StrategyConfig{
			tradeTotalStrategy("hl-live", "", "", "live"),
			tradeTotalStrategy("hl-paper", "", "", "paper"),
			tradeTotalStrategy("hl-alpha", "hl", "alpha", "paper"),
			tradeTotalStrategy("hl-beta", "hl", "beta", "paper"),
		},
	}
}

func startTradeTotalBooks(cfg *Config, store *StateStore) (*AppState, map[string]bool, error) {
	state, _, err := LoadStateWithStore(cfg, store)
	if err != nil {
		return nil, nil, err
	}
	loaded := map[string]bool{}
	for id := range state.Strategies {
		loaded[id] = true
	}
	totals, err := loadNewBookTradeTotals(cfg, state, store)
	if err != nil {
		return nil, loaded, err
	}
	for _, sc := range cfg.Strategies {
		if state.Strategies[sc.ID] != nil {
			continue
		}
		s, err := newStrategyBook(sc, totals)
		if err != nil {
			return nil, loaded, err
		}
		state.Strategies[sc.ID] = s
	}
	return state, loaded, nil
}

func mustStartTradeTotalBooks(t *testing.T, cfg *Config, store *StateStore) (*AppState, map[string]bool) {
	t.Helper()
	state, loaded, err := startTradeTotalBooks(cfg, store)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return state, loaded
}

func tradeTotalsInMemory(state *AppState) map[string]int {
	out := map[string]int{}
	for id, s := range state.Strategies {
		out[id] = s.TradeTotal()
	}
	return out
}

func readTradeTotalJSON(t *testing.T, handle http.HandlerFunc, path string, out any) {
	t.Helper()
	w := httptest.NewRecorder()
	handle(w, httptest.NewRequest("GET", path, nil))
	if w.Code != http.StatusOK {
		t.Errorf("GET %s = %d: %s", path, w.Code, w.Body.String())
		return
	}
	if err := json.NewDecoder(w.Body).Decode(out); err != nil {
		t.Errorf("GET %s: %v", path, err)
	}
}

func assertTradeTotalViews(t *testing.T, cfg *Config, ss *StatusServer, want map[string]int) {
	t.Helper()
	var status struct {
		Strategies map[string]struct {
			TradeCount int `json:"trade_count"`
		} `json:"strategies"`
	}
	readTradeTotalJSON(t, ss.handleStatus, "/status", &status)
	got := map[string]int{}
	for id, s := range status.Strategies {
		got[id] = s.TradeCount
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("/status trade_count = %v, want %v", got, want)
	}

	perPartition := func(query string, want map[string]int) {
		var overview []UIStrategyOverview
		var wrapped map[string]json.RawMessage
		readTradeTotalJSON(t, ss.handleAPIStrategiesOverview, "/api/strategies/overview"+query, &wrapped)
		if err := json.Unmarshal(wrapped["strategies"], &overview); err != nil {
			t.Errorf("overview%s: %v in %v", query, err, wrapped)
		}
		got := map[string]int{}
		for _, row := range overview {
			got[row.ID] = row.TradeCount
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("overview%s trade_count = %v, want %v", query, got, want)
		}
		var board struct {
			Entries []LeaderboardEntry `json:"entries"`
		}
		readTradeTotalJSON(t, ss.handleAPILeaderboard, "/api/leaderboard"+query, &board)
		got = map[string]int{}
		for _, e := range board.Entries {
			got[e.ID] = e.Trades
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("leaderboard%s trades = %v, want %v", query, got, want)
		}
	}
	perPartition("", want)
	for _, part := range activePartitions(cfg.Strategies) {
		owned := map[string]int{}
		for _, sc := range strategiesInPartition(cfg.Strategies, part) {
			owned[sc.ID] = want[sc.ID]
		}
		perPartition("?partition="+part.String(), owned)
	}

	sum := 0
	for id, n := range want {
		sum += n
		var detail UIStrategyStatus
		readTradeTotalJSON(t, func(w http.ResponseWriter, r *http.Request) { ss.handleAPIStrategyStatus(w, r, id) }, "/api/strategies/"+id+"/status", &detail)
		if detail.TradeCount != n {
			t.Errorf("detail %s trade_count = %d, want %d", id, detail.TradeCount, n)
		}
	}
	discord := (&DiscordNotifier{ss: ss, cfg: cfg}).buildDiscordStatus()
	if !strings.Contains(discord, fmt.Sprintf("| trades=%d |", sum)) {
		t.Errorf("discord status must show the roster sum %d: %s", sum, discord)
	}
}

func testTradeTotals(t *testing.T) {
	perps := func(i int) Trade {
		return Trade{Symbol: "ETH", Side: "buy", Quantity: 1, Price: 2000, TradeType: "perps", Timestamp: time.Unix(tradeTotalSeedStart+1_000_000+int64(i), 0).UTC()}
	}
	setRecorder := func(t *testing.T, fn func(string, Trade) error) {
		prev := tradeRecorder
		tradeRecorder = fn
		t.Cleanup(func() { tradeRecorder = prev })
	}

	t.Run("ViewsMatchTheStoredRowsAcrossLayoutsAndRestart", func(t *testing.T) {
		single := &Config{DBFile: filepath.Join(t.TempDir(), "state.db"), Strategies: []StrategyConfig{
			tradeTotalStrategy("hl-live", "", "", "live"), tradeTotalStrategy("hl-paper", "", "", "paper"),
		}}
		for _, tc := range []struct {
			name string
			cfg  *Config
			want map[string]int
		}{
			{"OneFile", single, map[string]int{"hl-live": 1005, "hl-paper": 1106}},
			{"SplitFilesAndSources", tradeTotalSourcesConfig(t), map[string]int{"hl-live": 1005, "hl-paper": 1106, "hl-alpha": 1207, "hl-beta": 1308}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := openSplitStore(t, tc.cfg)
				if err := SaveStateWithStore(sourceTestState(tc.cfg), store); err != nil {
					t.Fatal(err)
				}
				count := func(store *StateStore, id string) int {
					db, err := store.dbForStrategy(id)
					if err != nil {
						t.Fatal(err)
					}
					sid, err := db.toStorageID(id)
					if err != nil {
						t.Fatal(err)
					}
					return tradeTotalRowCount(t, db, sid)
				}
				for id, n := range tc.want {
					db, err := store.dbForStrategy(id)
					if err != nil {
						t.Fatal(err)
					}
					sid, err := db.toStorageID(id)
					if err != nil {
						t.Fatal(err)
					}
					seedTradeTotalRows(t, db, sid, n, 1100)
				}
				for _, role := range store.order {
					seedTradeTotalRows(t, store.file(role), "retired-book", 40, 0)
				}
				state, loaded := mustStartTradeTotalBooks(t, tc.cfg, store)
				if len(loaded) != len(tc.want) {
					t.Fatalf("loaded books = %v, want all of %v", loaded, tc.want)
				}
				if rows := len(state.Strategies["hl-live"].TradeHistory); rows != 2*maxTradeHistory {
					t.Fatalf("the history windows must stay bounded, got %d rows", rows)
				}
				var mu sync.RWMutex
				assertTradeTotalViews(t, tc.cfg, NewStatusServer(state, &mu, "", tc.cfg.Strategies, store), tc.want)

				setRecorder(t, store.InsertTrade)
				want := map[string]int{}
				for id, n := range tc.want {
					RecordTrade(state.Strategies[id], perps(1))
					RecordTrade(state.Strategies[id], Trade{Symbol: "ETH", Side: "funding", TradeType: TradeTypeFunding, RealizedPnL: -1, PnLGross: true, Timestamp: perps(2).Timestamp})
					want[id] = n + 1
					if got := count(store, id); got != want[id] {
						t.Fatalf("%s holds %d rows, want %d", id, got, want[id])
					}
				}
				assertTradeTotalViews(t, tc.cfg, NewStatusServer(state, &mu, "", tc.cfg.Strategies, store), want)
				if err := SaveStateWithStore(state, store); err != nil {
					t.Fatal(err)
				}
				store.Close()

				again := openSplitStore(t, tc.cfg)
				restarted, _ := mustStartTradeTotalBooks(t, tc.cfg, again)
				for id := range want {
					if got := count(again, id); got != want[id] {
						t.Fatalf("%s holds %d rows after the restart, want %d", id, got, want[id])
					}
				}
				assertTradeTotalViews(t, tc.cfg, NewStatusServer(restarted, &mu, "", tc.cfg.Strategies, again), want)
			})
		}
	})

	t.Run("FailedInsertAndFailedFileSaveKeepPendingRowsOnce", func(t *testing.T) {
		cfg := splitTestConfig(t)
		store := openSplitStore(t, cfg)
		if err := SaveStateWithStore(splitTestState(t), store); err != nil {
			t.Fatal(err)
		}
		seedTradeTotalRows(t, store.file(storageRolePrimary), "hl-live", 1200, 0)
		seedTradeTotalRows(t, store.file(storageRolePaper), "hl-paper", 1300, 0)
		state, _ := mustStartTradeTotalBooks(t, cfg, store)
		fail := true
		setRecorder(t, func(id string, tr Trade) error {
			if fail {
				return errors.New("injected insert failure")
			}
			return store.InsertTrade(id, tr)
		})
		RecordTrade(state.Strategies["hl-live"], perps(1))
		RecordTrade(state.Strategies["hl-paper"], perps(1))
		fail = false
		RecordTrade(state.Strategies["hl-live"], perps(2))
		state.Strategies["hl-paper"].deferTradePersist = true
		RecordTrade(state.Strategies["hl-paper"], perps(2))
		state.Strategies["hl-paper"].deferTradePersist = false

		pending := map[string]int{"hl-live": 1202, "hl-paper": 1302}
		committed := func(want map[string]int) {
			t.Helper()
			ro, err := OpenStateStoreReadOnly(store.layout, store.ident)
			if err != nil {
				t.Fatal(err)
			}
			defer ro.Close()
			report, _ := mustStartTradeTotalBooks(t, cfg, ro)
			if got := tradeTotalsInMemory(report); !reflect.DeepEqual(got, want) {
				t.Fatalf("a separate read-only process must see committed rows only: %v, want %v", got, want)
			}
		}
		var mu sync.RWMutex
		ss := NewStatusServer(state, &mu, "", cfg.Strategies, store)
		assertTradeTotalViews(t, cfg, ss, pending)
		committed(map[string]int{"hl-live": 1201, "hl-paper": 1300})

		prevHook := storeCommitHook
		t.Cleanup(func() { storeCommitHook = prevHook })
		storeCommitHook = func(role storageRole) error {
			if role == storageRolePaper {
				return errors.New("injected paper commit failure")
			}
			return nil
		}
		outcomes := store.SaveAll(state)
		storeCommitHook = prevHook
		if outcomes[livePartition] != nil || outcomes[defaultPaperPartition] == nil {
			t.Fatalf("save outcomes = %v, want only the paper file to fail", outcomes)
		}
		assertTradeTotalViews(t, cfg, ss, pending)
		committed(map[string]int{"hl-live": 1202, "hl-paper": 1300})

		if err := SaveStateWithStore(state, store); err != nil {
			t.Fatalf("retry: %v", err)
		}
		assertTradeTotalViews(t, cfg, ss, pending)
		committed(pending)
		reloaded, _ := mustStartTradeTotalBooks(t, cfg, store)
		if got := tradeTotalsInMemory(reloaded); !reflect.DeepEqual(got, pending) {
			t.Fatalf("after the retry and a reload = %v, want %v", got, pending)
		}
	})

	t.Run("NewBookLoadsItsStoredTradesAndStaysNew", func(t *testing.T) {
		cfg := tradeTotalSourcesConfig(t)
		store := openSplitStore(t, cfg)
		seedTradeTotalRows(t, store.file(store.ident.procToStore["hl-alpha"].Role), "hl", 1100, 3)
		seedTradeTotalRows(t, store.file(store.ident.procToStore["hl-beta"].Role), "hl", 0, 7)
		state, loaded := mustStartTradeTotalBooks(t, cfg, store)
		if len(loaded) != 0 {
			t.Fatalf("stored trades alone must not mark a book as loaded: %v", loaded)
		}
		want := map[string]int{"hl-live": 0, "hl-paper": 0, "hl-alpha": 1100, "hl-beta": 0}
		if got := tradeTotalsInMemory(state); !reflect.DeepEqual(got, want) {
			t.Fatalf("new book totals = %v, want %v", got, want)
		}
		if _, err := store.NonFundingTradeTotals([]string{"hl-live", "hl-stranger"}); err == nil || !strings.Contains(err.Error(), "hl-stranger") {
			t.Fatalf("missing ownership must fail and name the strategy, got %v", err)
		}
	})

	t.Run("UnreadableTotalFailsAndNamesTheFile", func(t *testing.T) {
		cfg := splitTestConfig(t)
		store := openSplitStore(t, cfg)
		state := splitTestState(t)
		delete(state.Strategies, "hl-live")
		if err := SaveStateWithStore(state, store); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			role storageRole
			path string
		}{{storageRolePrimary, cfg.DBFile}, {storageRolePaper, cfg.PaperDBFile}} {
			db := store.file(tc.role)
			if _, err := db.db.Exec(`ALTER TABLE trades RENAME COLUMN trade_type TO trade_type_moved`); err != nil {
				t.Fatal(err)
			}
			if _, _, err := startTradeTotalBooks(cfg, store); err == nil || !strings.Contains(err.Error(), filepath.Base(tc.path)) {
				t.Fatalf("an unreadable total in the %s file must fail the start and name the file, got %v", tc.role, err)
			}
			if _, err := db.db.Exec(`ALTER TABLE trades RENAME COLUMN trade_type_moved TO trade_type`); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := startTradeTotalBooks(cfg, store); err != nil {
			t.Fatalf("the start must recover with the files: %v", err)
		}
	})

	t.Run("CorrectionAndConfigReloadKeepTheTotal", func(t *testing.T) {
		cfg := splitTestConfig(t)
		store := openSplitStore(t, cfg)
		state := splitTestState(t)
		at := time.Unix(tradeTotalSeedStart, 0).UTC()
		s := state.Strategies["hl-live"]
		RecordTrade(s, Trade{Symbol: "ETH", Side: "sell", Quantity: 2, Price: 2800, Value: 5600, TradeType: "perps", PositionID: "pos-1", IsClose: true,
			RealizedPnL: -400, PnLGross: true, FeeSource: FeeSourceReconcileAdjustment, Timestamp: at})
		s.ClosedPositions = []ClosedPosition{{StrategyID: s.ID, Symbol: "ETH", Quantity: 2, AvgCost: 3000, Side: "long", Multiplier: 1, ClosedAt: at, ClosePrice: 2800, RealizedPnL: -400, CloseReason: "circuit_breaker"}}
		if err := SaveStateWithStore(state, store); err != nil {
			t.Fatal(err)
		}
		if err := store.ReconcileModelOnlyClose(modelOnlyCloseCorrection{StrategyID: s.ID, Timestamp: at, Symbol: "ETH", PositionID: "pos-1", ClosedAt: at,
			CloseReason: "circuit_breaker", FilledQty: 2, RowPrice: 2900, VwapPx: 2900, Value: 5800, CumGross: -200, CumFee: 3, Complete: true, OID: "900", Details: "reconciled"}); err != nil {
			t.Fatalf("correction: %v", err)
		}
		if got := s.TradeTotal(); got != 1 || tradeTotalRowCount(t, store.primary(), s.ID) != 1 {
			t.Fatalf("a correction changed the total to %d", got)
		}
		next := *cfg
		next.IntervalSeconds = cfg.IntervalSeconds + 60
		next.Strategies = append([]StrategyConfig(nil), cfg.Strategies...)
		if _, err := applyHotReloadConfig(cfg, &next, state, nil, nil); err != nil {
			t.Fatalf("reload: %v", err)
		}
		if cfg.IntervalSeconds != next.IntervalSeconds {
			t.Fatal("the reload was not applied")
		}
		reloaded, _ := mustStartTradeTotalBooks(t, cfg, store)
		want := map[string]int{"hl-live": 1, "hl-paper": 0}
		if got := tradeTotalsInMemory(state); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(tradeTotalsInMemory(reloaded), want) {
			t.Fatalf("totals after the reload = %v and %v, want %v", got, tradeTotalsInMemory(reloaded), want)
		}
	})

	t.Run("ConcurrentStatusReadsSeePublishedTotals", func(t *testing.T) {
		cfg := splitTestConfig(t)
		store := openSplitStore(t, cfg)
		state := splitTestState(t)
		setRecorder(t, store.InsertTrade)
		var mu sync.RWMutex
		ss := NewStatusServer(state, &mu, "", cfg.Strategies, store)
		const pairs = 60
		done := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				last := 0
				for {
					select {
					case <-done:
						return
					default:
					}
					var status struct {
						Strategies map[string]struct {
							TradeCount int `json:"trade_count"`
						} `json:"strategies"`
					}
					readTradeTotalJSON(t, ss.handleStatus, "/status", &status)
					n := status.Strategies["hl-live"].TradeCount
					if n%2 != 0 || n < last || n > 2*pairs || n != status.Strategies["hl-paper"].TradeCount {
						t.Errorf("a reader saw %+v after %d; each published book holds equal, even totals", status.Strategies, last)
						return
					}
					last = n
				}
			}()
		}
		for i := 0; i < pairs; i++ {
			mu.Lock()
			for _, id := range []string{"hl-live", "hl-paper"} {
				RecordTrade(state.Strategies[id], perps(2*i))
				RecordTrade(state.Strategies[id], perps(2*i+1))
			}
			if i%10 == 0 {
				if err := SaveStateWithStore(state, store); err != nil {
					t.Errorf("save: %v", err)
				}
			}
			mu.Unlock()
		}
		close(done)
		wg.Wait()
		assertTradeTotalViews(t, cfg, ss, map[string]int{"hl-live": 2 * pairs, "hl-paper": 2 * pairs})
	})
}

func testQuoteTradeTotal(t *testing.T) {
	stored := func(e *quoteTestEnv) int {
		return e.count(`SELECT COUNT(*) FROM trades WHERE strategy_id = ? AND trade_type <> 'funding'`, quoteTestOwner)
	}
	start := func(t *testing.T) *quoteTestEnv {
		e := newQuoteTestEnv(t, quoteTestOptions{})
		e.mustRun(1, 100, e.pair("99", "101", "0.2"), quoteExitRequest{})
		e.venue.fill(t, e.sides(1)[quoteRoleBid].ClientOrderID, "0.1", "99", "0.01", e.deadlineMs(1)+1000)
		return e
	}
	deadline := func(e *quoteTestEnv, hook func()) error {
		d := e.deadlineMs(2)
		e.clock.Set(time.UnixMilli(d))
		_, err := RunDeadline(context.Background(), e.adm, quoteDeadlineRequest{DeadlineMs: d, Marks: e.marks(d, 100), Verdict: e.verdict(d),
			Decide: func(quoteDecisionInput) (quoteDecision, error) {
				hook()
				return quoteDecision{Desired: e.pair("99", "101", "0.2"), Progress: &quoteTestProgress{env: e}}, nil
			}})
		return err
	}
	check := func(t *testing.T, e *quoteTestEnv, when string, want int) {
		t.Helper()
		if got := e.owner().TradeTotal(); got != want || stored(e) != want {
			t.Fatalf("%s: total = %d with %d stored rows, want %d", when, got, stored(e), want)
		}
	}

	t.Run("a failed commit reloads the durable total and the repeat publishes one trade", func(t *testing.T) {
		e := start(t)
		err := deadline(e, func() { quoteFailCommitsAfter(t, 0) })
		quoteClearCommitHook(t)
		if !isQuoteReloadError(err) {
			t.Fatalf("want a reload error, got %v", err)
		}
		check(t, e, "after the failed commit", 0)
		e.mustRun(2, 100, e.pair("99", "101", "0.2"), quoteExitRequest{})
		check(t, e, "after the repeat", 1)
		e.reopen()
		check(t, e, "after a restart", 1)
	})
	t.Run("a stage over a changed total is refused and reloads from the rows", func(t *testing.T) {
		e := start(t)
		rows := 0
		err := deadline(e, func() {
			e.adm.mu.Lock()
			defer e.adm.mu.Unlock()
			s := e.adm.state.Strategies[quoteTestOwner]
			rows = len(s.TradeHistory)
			RecordTrade(s, Trade{Symbol: "BTC", Side: "buy", Quantity: 1, Price: 99, TradeType: "perps", Timestamp: e.clock.Now()})
			s.TradeHistory = s.TradeHistory[:rows]
		})
		if !isQuoteReloadError(err) || !errors.Is(err, errQuoteRevisionStale) {
			t.Fatalf("want a stale refusal, got %v", err)
		}
		check(t, e, "after the refusal", 0)
	})
	t.Run("a failed reload keeps the old book and total", func(t *testing.T) {
		e := start(t)
		e.mustRun(2, 100, e.pair("99", "101", "0.2"), quoteExitRequest{})
		check(t, e, "after one settlement", 1)
		before := e.owner()
		if _, err := e.db().db.Exec(`ALTER TABLE trades RENAME COLUMN trade_type TO trade_type_moved`); err != nil {
			t.Fatal(err)
		}
		cash, positions := before.Cash, len(before.Positions)
		if err := e.adm.reloadOwner(); err == nil || !strings.Contains(err.Error(), filepath.Base(e.cfg.DBFile)) {
			t.Fatalf("the reload must fail and name the file, got %v", err)
		}
		if s := e.owner(); s != before || s.TradeTotal() != 1 || s.Cash != cash || len(s.Positions) != positions {
			t.Fatalf("a failed reload must keep the old book: total %d cash %g", s.TradeTotal(), s.Cash)
		}
		if _, err := e.db().db.Exec(`ALTER TABLE trades RENAME COLUMN trade_type_moved TO trade_type`); err != nil {
			t.Fatal(err)
		}
		check(t, e, "after the file recovers", 1)
	})
	t.Run("a new quote book loads its stored trades before it is published", func(t *testing.T) {
		e := newQuoteTestEnv(t, quoteTestOptions{})
		seedTradeTotalRows(t, e.db(), quoteTestOwner, 1100, 5)
		e.adm.mu.Lock()
		delete(e.adm.state.Strategies, quoteTestOwner)
		e.adm.mu.Unlock()
		if _, err := e.db().db.Exec(`ALTER TABLE trades RENAME COLUMN trade_type TO trade_type_moved`); err != nil {
			t.Fatal(err)
		}
		if err := e.adm.attachRuntime(); err == nil {
			t.Fatal("an unreadable total must refuse the new quote book")
		}
		if s := e.owner(); s != nil {
			t.Fatalf("a refused quote book was published: %+v", s)
		}
		if _, err := e.db().db.Exec(`ALTER TABLE trades RENAME COLUMN trade_type_moved TO trade_type`); err != nil {
			t.Fatal(err)
		}
		if err := e.adm.attachRuntime(); err != nil {
			t.Fatal(err)
		}
		check(t, e, "after the attach", 1100)
	})
}

func testLimitFillTradeTotal(t *testing.T) {
	h := newLimitProofHarness(t, 1.0)
	withStubbedHLLiveExposure(t, HLPosition{Coin: "ETH", Size: 0.4})
	h.reply(provenLimitStatus(9001, "ETH", "live", 1.0, 0.4, 2000, 0.2))
	check := func(when string, want int) {
		t.Helper()
		if got, rows := h.state.Strategies[h.sc.ID].TradeTotal(), tradeTotalRowCount(t, h.db, h.sc.ID); got != want || rows != want {
			t.Fatalf("%s: total = %d with %d stored rows, want %d", when, got, rows, want)
		}
	}
	prev := storeCommitHook
	t.Cleanup(func() { storeCommitHook = prev })
	failed := 0
	storeCommitHook = func(storageRole) error { failed++; return errors.New("injected fill commit failure") }
	h.run()
	storeCommitHook = prev
	if failed == 0 {
		t.Fatal("the fill commit was not reached")
	}
	check("after a failed fill commit", 0)
	h.run()
	check("after the committed fill", 1)
	h.restart()
	check("after a restart", 1)
}

func testRobinhoodReleaseTradeTotal(t *testing.T) {
	f := newRHBindFixture(t, rhBindLive("rh-live", "BTC", "rh-live-store"))
	f.seed(func(state *AppState, _ *StateStore) {
		rhBindOpenBook(state.Strategies["rh-live"], "BTC", "pid-live", "", "BTC")
	})
	store := f.open()
	defer store.Close()
	state, _, err := LoadStateWithStore(f.cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.RWMutex
	d := robinhoodAccountResolveDeps{store: store, state: state, mu: &mu,
		lookup:  func(string) (StrategyConfig, bool) { return f.cfg.Strategies[0], true },
		cfgs:    func() []StrategyConfig { return f.cfg.Strategies },
		fetcher: func() (RobinhoodHoldings, error) { return RobinhoodHoldings{AccountID: rhBindVenue}, nil },
		mark:    func(string) (float64, error) { return 50, nil },
	}
	release := func() string {
		res, prompt := prepareRobinhoodAccountResolution(d, "rh-live", robinhoodAccountActionRelease)
		if res == nil {
			t.Fatalf("prepare refused: %q", prompt)
		}
		return applyRobinhoodAccountResolution(d, "owner-1", *res, time.Now())
	}
	check := func(when string, want int) {
		t.Helper()
		if got, rows := state.Strategies["rh-live"].TradeTotal(), tradeTotalRowCount(t, store.primary(), "rh-live-store"); got != want || rows != want {
			t.Fatalf("%s: total = %d with %d stored rows, want %d", when, got, rows, want)
		}
	}
	check("at the start", 1)
	prev := storeCommitHook
	t.Cleanup(func() { storeCommitHook = prev })
	storeCommitHook = func(storageRole) error { return errors.New("injected release commit failure") }
	msg := release()
	storeCommitHook = prev
	if !strings.Contains(msg, "saving the release failed") {
		t.Fatalf("release = %q, want the save failure", msg)
	}
	check("after a failed release", 1)
	if msg := release(); !strings.HasPrefix(msg, "Released") {
		t.Fatalf("release = %q", msg)
	}
	check("after the release", 2)
}
