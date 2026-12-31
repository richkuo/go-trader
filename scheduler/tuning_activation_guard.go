package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

const (
	tuningVenueReadTimeout   = 10 * time.Second
	tuningOpenOrdersMaxBytes = 4 << 20
)

type tuningVenueFlatEvidence struct {
	Account   string
	Coin      string
	Orders    []string
	Positions []HLPosition
	ReadAt    time.Time
}

type tuningVenueFlatReader func(ctx context.Context, account, coin string) (tuningVenueFlatEvidence, error)

type tuningExposureRows struct {
	Positions     int
	OptionLegs    int
	OpenIntents   int
	OKXProtection int
}

func (r tuningExposureRows) describe() []string {
	var out []string
	if r.Positions > 0 {
		out = append(out, fmt.Sprintf("%d position row(s)", r.Positions))
	}
	if r.OptionLegs > 0 {
		out = append(out, fmt.Sprintf("%d option-leg row(s)", r.OptionLegs))
	}
	if r.OpenIntents > 0 {
		out = append(out, fmt.Sprintf("%d unresolved entry intent(s)", r.OpenIntents))
	}
	if r.OKXProtection > 0 {
		out = append(out, fmt.Sprintf("%d unresolved OKX protection record(s)", r.OKXProtection))
	}
	return out
}

func (sdb *StateDB) tuningActivationExposureRows(procID string) (tuningExposureRows, error) {
	var out tuningExposureRows
	if sdb == nil || sdb.db == nil {
		return out, fmt.Errorf("state file unavailable")
	}
	sid, err := sdb.toStorageID(procID)
	if err != nil {
		return out, err
	}
	tx, err := sdb.db.Begin()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	count := func(table, where string, dst *int) error {
		var name string
		if err := tx.QueryRow("SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&name); err != nil {
			if strings.Contains(err.Error(), "no rows") {
				return nil
			}
			return err
		}
		return tx.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE strategy_id = ?"+where, sid).Scan(dst)
	}
	if err := count("positions", "", &out.Positions); err != nil {
		return out, fmt.Errorf("count position rows: %w", err)
	}
	if err := count("option_positions", "", &out.OptionLegs); err != nil {
		return out, fmt.Errorf("count option-leg rows: %w", err)
	}
	if err := count("entry_order_intents", " AND status IN ('reserved','submitting','settling')", &out.OpenIntents); err != nil {
		return out, fmt.Errorf("count entry intents: %w", err)
	}
	var sends int
	if err := count("hl_send_intents", " AND status IN "+hlUnresolvedIntentSQL, &sends); err != nil {
		return out, fmt.Errorf("count Hyperliquid send intents: %w", err)
	}
	out.OpenIntents += sends
	if err := count("okx_protection", " AND status IN "+okxProtectionUnresolvedSQL, &out.OKXProtection); err != nil {
		return out, fmt.Errorf("count OKX protection: %w", err)
	}
	return out, nil
}

type tuningGuardEvidence struct {
	ConfigDigest string
	Storage      tuningActivationStorage
	Book         string
	Rows         tuningExposureRows
	Queued       []string
	Venue        *tuningVenueFlatEvidence
	Live         bool
}

func tuningNotPaused(format string, args ...any) *tuningApplyRefusal {
	return refuseTyped(tuningReasonNotPaused, format, args...)
}

func tuningNotFlat(format string, args ...any) *tuningApplyRefusal {
	return refuseTyped(tuningReasonNotFlat, format, args...)
}

func rawReplaySharing(item map[string]json.RawMessage) string {
	raw, ok := item["replay_sharing"]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "unreadable"
	}
	return strings.TrimSpace(s)
}

func tuningRosterAndDiskPaused(running []StrategyConfig, served []StrategyConfig, diskRoot map[string]json.RawMessage, sid string) (StrategyConfig, *tuningApplyRefusal) {
	var found []StrategyConfig
	for _, sc := range running {
		if sc.ID == sid {
			found = append(found, sc)
		}
	}
	if len(found) != 1 {
		return StrategyConfig{}, tuningNotPaused("strategy %q is not a unique member of the running roster (%d matches); restart so the daemon loads it, then retry", sid, len(found))
	}
	sc := found[0]
	if !sc.Paused {
		return sc, tuningNotPaused("strategy %q is not paused in the running daemon; pause it, wait for the reload, then apply", sid)
	}
	servedPaused := false
	for _, s := range served {
		if s.ID == sid {
			servedPaused = s.Paused
		}
	}
	if !servedPaused {
		return sc, tuningNotPaused("strategy %q is not paused in the dashboard roster", sid)
	}
	list, err := configStrategies(diskRoot)
	if err != nil {
		return sc, refuseTyped(tuningReasonConflict, "%v", err)
	}
	idx, err := strategyItemIndex(list, sid)
	if err != nil {
		return sc, tuningNotPaused("strategy %q is not a unique member of the config on disk: %v", sid, err)
	}
	var item map[string]json.RawMessage
	if err := json.Unmarshal(list[idx], &item); err != nil {
		return sc, refuseTyped(tuningReasonConflict, "parse strategy %s: %v", sid, err)
	}
	var paused bool
	if raw, ok := item["paused"]; !ok || json.Unmarshal(raw, &paused) != nil || !paused {
		return sc, tuningNotPaused("strategy %q is not paused in the config on disk", sid)
	}
	if replaySharingSourceEnabled(sc) || replayMirrorSourceID(sc) != "" {
		return sc, tuningNotFlat("strategy %q takes part in replay sharing in the running config; pause does not hold replayed opens", sid)
	}
	if mode := rawReplaySharing(item); mode != "" && mode != ReplaySharingNone {
		return sc, tuningNotFlat("strategy %q sets replay_sharing %q in the config on disk", sid, mode)
	}
	for _, peer := range running {
		if peer.ID != sid && replayMirrorSourceID(peer) == sid {
			return sc, tuningNotFlat("strategy %q is the replay source of %s", sid, peer.ID)
		}
	}
	return sc, nil
}

func tuningBookExposure(state *AppState, sid string) []string {
	if state == nil {
		return []string{"no in-memory book"}
	}
	s := state.Strategies[sid]
	if s == nil {
		return nil
	}
	var out []string
	var syms []string
	for k, pos := range s.Positions {
		if pos != nil {
			syms = append(syms, k)
		}
	}
	for k, leg := range s.OptionPositions {
		if leg != nil {
			syms = append(syms, "option:"+k)
		}
	}
	sort.Strings(syms)
	if len(syms) > 0 {
		out = append(out, "book rows "+strings.Join(syms, ","))
	}
	if in := s.EntryGuard.unresolvedIntent(); in != nil {
		out = append(out, "unresolved entry intent "+in.IntentID)
	}
	if s.OKXProtection.unresolved() {
		out = append(out, "unresolved OKX protection "+s.OKXProtection.AlgoClientID)
	}
	if s.RobinhoodOrders != nil && len(s.RobinhoodOrders.Attempts) > 0 {
		out = append(out, "unresolved Robinhood order attempt")
	}
	return out
}

func tuningQueuedRows(store *StateStore, sid string) ([]string, error) {
	var out []string
	actions, err := store.LoadPendingManualActions()
	if err != nil {
		return nil, fmt.Errorf("read queued manual actions: %w", err)
	}
	for _, a := range actions {
		if a.StrategyID == sid {
			out = append(out, fmt.Sprintf("manual %s %s", a.Action, a.Symbol))
		}
	}
	if store.hasLiveScope() {
		orders, err := store.LoadPendingLimitOrders()
		if err != nil {
			return nil, fmt.Errorf("read resting limit orders: %w", err)
		}
		for _, o := range orders {
			if o.StrategyID == sid || o.storedOwner == sid {
				out = append(out, fmt.Sprintf("resting limit %s %s", o.Side, o.Symbol))
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func tuningHLCoin(sc StrategyConfig) string {
	return hlCoinKey(extractAsset(sc))
}

func tuningLiveFlatProof(ctx context.Context, reader tuningVenueFlatReader, sc StrategyConfig, now time.Time) (*tuningVenueFlatEvidence, *tuningApplyRefusal) {
	if sc.Platform != "hyperliquid" || sc.Type != "perps" {
		return nil, tuningNotFlat("live strategy %q is %s/%s; no account-bound flat proof exists for it here", sc.ID, sc.Platform, sc.Type)
	}
	if reader == nil {
		return nil, tuningNotFlat("no venue reader is wired, so live strategy %q cannot be proved flat", sc.ID)
	}
	account := strings.TrimSpace(os.Getenv("HYPERLIQUID_ACCOUNT_ADDRESS"))
	if !hlStrictAccountPattern.MatchString(account) {
		return nil, tuningNotFlat("HYPERLIQUID_ACCOUNT_ADDRESS is not a usable account, so live strategy %q cannot be proved flat", sc.ID)
	}
	coin := tuningHLCoin(sc)
	if coin == "" {
		return nil, tuningNotFlat("strategy %q has no resolvable Hyperliquid coin", sc.ID)
	}
	rctx, cancel := context.WithTimeout(ctx, tuningVenueReadTimeout)
	defer cancel()
	ev, err := reader(rctx, account, coin)
	if err != nil {
		return nil, tuningNotFlat("flat evidence for %s on %s is unreadable: %v", sc.ID, coin, err)
	}
	if !strings.EqualFold(ev.Account, account) || hlCoinKey(ev.Coin) != coin {
		return nil, tuningNotFlat("the venue read answered for %s/%s, not %s/%s", ev.Account, ev.Coin, account, coin)
	}
	if ev.ReadAt.IsZero() || now.Sub(ev.ReadAt) > 2*tuningVenueReadTimeout || ev.ReadAt.After(now.Add(time.Minute)) {
		return nil, tuningNotFlat("the venue flat evidence for %s is stale", sc.ID)
	}
	if len(ev.Orders) > 0 {
		return nil, tuningNotFlat("the account has open order(s) on %s (%s); they may be this strategy's or a peer's protection", coin, strings.Join(ev.Orders, ","))
	}
	for _, p := range ev.Positions {
		if hlCoinKey(p.Coin) == coin && p.Size != 0 {
			return nil, tuningNotFlat("the account holds a %g %s position; it cannot be attributed safely", p.Size, coin)
		}
	}
	return &ev, nil
}

func readHyperliquidFlatEvidence(ledgerCtx context.Context) tuningVenueFlatReader {
	return func(ctx context.Context, account, coin string) (tuningVenueFlatEvidence, error) {
		ctx = tuningActivationReadLedgerContext(withFeedLedger(ctx, feedLedgerFrom(ledgerCtx)))
		orders, err := readHyperliquidOpenOrdersStrict(ctx, account, coin)
		if err != nil {
			return tuningVenueFlatEvidence{}, fmt.Errorf("open orders: %w", err)
		}
		snap, err := readHyperliquidPositionsStrictFor(ctx, hlPositionTarget{Account: account, Endpoint: hlMainnetURL}, feedRestTuningFlat)
		if err != nil {
			return tuningVenueFlatEvidence{}, fmt.Errorf("positions: %w", err)
		}
		return tuningVenueFlatEvidence{Account: account, Coin: coin, Orders: orders, Positions: snap.Positions, ReadAt: time.Now().UTC()}, nil
	}
}

func tuningActivationReadLedgerContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if feedLedgerFrom(ctx) != nil {
		return ctx
	}
	posWeight, _ := hlInfoWeight("clearinghouseState", 0)
	ordWeight, _ := hlInfoWeight("frontendOpenOrders", 0)
	perMin := 30
	local := newFeedRequestLedger(&feedBudgetConfig{PerMinute: perMin, Startup: 1,
		WeightPerMinute: feedIntPtr(perMin * (posWeight + ordWeight)), WeightStartup: feedIntPtr(0), WeightReserve: feedIntPtr(0)}, true, nil)
	local.closeOnSuccess = true
	local.coverage = feedSharedCoverageKillSwitchLocal
	return withFeedLedger(ctx, local)
}

func readHyperliquidOpenOrdersStrict(ctx context.Context, account, coin string) ([]string, error) {
	if !hlStrictAccountPattern.MatchString(account) {
		return nil, fmt.Errorf("account %q is not a 0x-prefixed 40-hex-digit address", account)
	}
	if feedLedgerFrom(ctx) == nil {
		return nil, fmt.Errorf("no request ledger meters this order read; it is not sent")
	}
	body, err := json.Marshal(map[string]string{"type": "frontendOpenOrders", "user": account})
	if err != nil {
		return nil, err
	}
	reason := string(feedRestTuningFlat)
	ctx = withFeedInput(withFeedReason(ctx, reason), reason)
	var out []string
	err = hlInfoPost(ctx, hlInfoCall{
		BaseURL: hlMainnetURL, Type: "frontendOpenOrders", Body: body,
		Timeout: tuningVenueReadTimeout, MaxBytes: tuningOpenOrdersMaxBytes,
		Decode: func(data []byte) (int, error) {
			rows, derr := parseHyperliquidOpenOrdersStrict(data, coin)
			out = rows
			return 0, derr
		},
	})
	return out, err
}

func parseHyperliquidOpenOrdersStrict(data []byte, coin string) ([]string, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("frontendOpenOrders response is not a list: %w", err)
	}
	var out []string
	for i, r := range rows {
		var row struct {
			Coin *string `json:"coin"`
			Oid  *int64  `json:"oid"`
		}
		if err := json.Unmarshal(r, &row); err != nil || row.Coin == nil || row.Oid == nil {
			return nil, fmt.Errorf("frontendOpenOrders row %d is malformed", i)
		}
		if hlCoinKey(*row.Coin) == coin {
			out = append(out, fmt.Sprintf("%d", *row.Oid))
		}
	}
	sort.Strings(out)
	return out, nil
}
