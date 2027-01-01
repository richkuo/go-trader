package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	hlAccountReadTimeout  = 10 * time.Second
	hlFillEvidenceTimeout = 20 * time.Second

	hlAccountEventRowBound = 2000
	hlAccountEventPage     = 500

	hlTestnetLedgerPrefix = "testnet:"
	hlTestnetLedgerSuffix = "@testnet"
)

type hlAccountState struct {
	Target    hlPositionTarget
	Balance   float64
	Positions []HLPosition
	ReadAt    time.Time
}

func beginHLAccountOp(parent context.Context, account string, reason feedRestReason, timeout time.Duration) (hlReadOp, context.CancelFunc, error) {
	op, cancel, err := beginHLReadOp(parent, currentHLReadSelection(), string(reason), true, timeout)
	if err != nil {
		return op, cancel, err
	}
	if !strings.EqualFold(strings.TrimSpace(account), op.Account) {
		cancel()
		return op, func() {}, errors.New("the requested Hyperliquid account is not the configured HYPERLIQUID_ACCOUNT_ADDRESS; the read is not sent")
	}
	return op, cancel, nil
}

func (op hlReadOp) target() hlPositionTarget {
	return hlPositionTarget{Account: op.Account, Endpoint: op.Endpoint}
}

func readHyperliquidAccountState(account string, reason feedRestReason) (hlAccountState, error) {
	op, cancel, err := beginHLAccountOp(shutdownSideEffectCtx, account, reason, hlAccountReadTimeout)
	defer cancel()
	if err != nil {
		return hlAccountState{}, err
	}
	out := hlAccountState{Target: op.target()}
	err = op.postRaw("clearinghouseState", map[string]any{"user": op.Account}, 0, func(data []byte) (int, error) {
		var derr error
		out.Balance, out.Positions, derr = parseHyperliquidAccountState(data)
		return 0, derr
	})
	if err != nil {
		return hlAccountState{}, err
	}
	out.ReadAt = time.Now().UTC()
	return out, nil
}

func fetchHyperliquidState(account string, reason feedRestReason) (float64, []HLPosition, error) {
	state, err := readHyperliquidAccountState(account, reason)
	return state.Balance, state.Positions, err
}

func fetchHyperliquidBalance(account string, reason feedRestReason) (float64, error) {
	op, cancel, err := beginHLAccountOp(shutdownSideEffectCtx, account, reason, hlAccountReadTimeout)
	defer cancel()
	if err != nil {
		return 0, err
	}
	balance := 0.0
	err = op.postRaw("clearinghouseState", map[string]any{"user": op.Account}, 0, func(data []byte) (int, error) {
		var derr error
		balance, derr = parseHyperliquidAccountValue(data)
		return 0, derr
	})
	if err != nil {
		return 0, err
	}
	return balance, nil
}

func parseHyperliquidAccountValue(data []byte) (float64, error) {
	var reply struct {
		MarginSummary *struct {
			AccountValue json.RawMessage `json:"accountValue"`
		} `json:"marginSummary"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return 0, fmt.Errorf("clearinghouseState response is not valid: %w", err)
	}
	if reply.MarginSummary == nil {
		return 0, errors.New("clearinghouseState response has no marginSummary")
	}
	value, err := hlParseNumeric(reply.MarginSummary.AccountValue)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("clearinghouseState accountValue %s is not a finite number", hlClip(string(reply.MarginSummary.AccountValue)))
	}
	return value, nil
}

func parseHyperliquidAccountState(data []byte) (float64, []HLPosition, error) {
	balance, err := parseHyperliquidAccountValue(data)
	if err != nil {
		return 0, nil, err
	}
	rows, err := parseHyperliquidPositionsStrict(data)
	if err != nil {
		return 0, nil, err
	}
	var positions []HLPosition
	for _, pos := range rows {
		if pos.Size == 0 {
			continue
		}
		if pos.EntryPrice == 0 {
			fmt.Printf("[WARN] hl-sync: %s has no usable entryPx in the account state\n", pos.Coin)
		}
		if pos.Leverage <= 0 {
			pos.Leverage = 1
		}
		positions = append(positions, pos)
	}
	return balance, positions, nil
}

func hlClip(text string) string {
	if len(text) > 200 {
		return strings.ToValidUTF8(text[:200], "") + "..."
	}
	return text
}

func (f hlFill) record() (hlFillRecord, error) {
	out := hlFillRecord{Coin: f.Coin, OID: json.Number(strconv.FormatInt(f.OID, 10)), Time: f.TimeMs, Tid: json.Number(f.TID)}
	if !f.Timed || f.TimeMs <= 0 {
		return out, fmt.Errorf("a fill of order %d carries no exact time", f.OID)
	}
	for name, dst := range map[string]*string{"sz": &out.Sz, "px": &out.Px, "fee": &out.Fee, "closedPnl": &out.ClosedPnl} {
		if _, err := hlExactNumber(f.Raw[name], "fill "+name); err != nil {
			return out, err
		}
		*dst, _ = hlNumberText(f.Raw[name])
	}
	out.StartPosition, _ = hlNumberText(f.Raw["startPosition"])
	out.Side, _ = f.Raw["side"].(string)
	out.Dir, _ = f.Raw["dir"].(string)
	out.Hash, _ = f.Raw["hash"].(string)
	return out, nil
}

func hlFillRecords(fills []hlFill) ([]hlFillRecord, error) {
	out := make([]hlFillRecord, 0, len(fills))
	for _, f := range fills {
		rec, err := f.record()
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func defaultFetchHyperliquidUserFillsByTime(account string, startTimeMs int64) ([]hlFillRecord, error) {
	op, cancel, err := beginHLAccountOp(shutdownReadOnlyCtx, account, feedRestHLAccountJournal, hlAccountReadTimeout)
	defer cancel()
	if err != nil {
		return nil, err
	}
	fills, err := op.userFills(startTimeMs, nil)
	if err != nil {
		return nil, err
	}
	return hlFillRecords(fills)
}

func fetchHLLedgerEndpoint(infoType, account string, startTimeMs int64) ([]hlLedgerEvent, error) {
	op, cancel, err := beginHLAccountOp(shutdownReadOnlyCtx, account, feedRestHLAccountJournal, hlAccountReadTimeout)
	defer cancel()
	if err != nil {
		return nil, err
	}
	var events []hlLedgerEvent
	err = op.postRaw(infoType, map[string]any{"user": op.Account, "startTime": startTimeMs}, hlAccountEventRowBound, func(data []byte) (int, error) {
		var derr error
		events, derr = parseHLLedgerEvents(infoType, data)
		return len(events), derr
	})
	var wide *hlInfoRowBoundError
	if errors.As(err, &wide) {
		fmt.Printf("[WARN] hl-journal: %v; the rows are complete, so they are used\n", wide)
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return events, nil
}

func parseHLLedgerEvents(infoType string, data []byte) ([]hlLedgerEvent, error) {
	var events []hlLedgerEvent
	if err := json.Unmarshal(data, &events); err != nil {
		return nil, fmt.Errorf("%s response is not a valid event list: %w", infoType, err)
	}
	if events == nil {
		return nil, fmt.Errorf("%s response has no event list", infoType)
	}
	for i := range events {
		ev := &events[i]
		if ev.Time <= 0 {
			return nil, fmt.Errorf("%s row %d has no usable time", infoType, i)
		}
		d := &ev.Delta
		if d.Type == "" && infoType == "userFunding" {
			d.Type = "funding"
		}
		if d.Type == "" {
			return nil, fmt.Errorf("%s row %d has no event type", infoType, i)
		}
		if infoType == "userFunding" && strings.TrimSpace(d.Coin) == "" {
			return nil, fmt.Errorf("%s row %d has no coin", infoType, i)
		}
		required := hlLedgerAmountField(infoType, *d)
		for name, field := range map[string]*string{"usdc": &d.USDC, "fee": &d.Fee, "amount": &d.Amount, "netWithdrawnUsd": &d.NetWithdrawnUSD} {
			*field = strings.TrimSpace(*field)
			if *field == "" && name != required {
				continue
			}
			if _, err := parseQuoteDecimal(*field); err != nil {
				return nil, fmt.Errorf("%s row %d (%s) has no usable %s amount", infoType, i, hlClip(d.Type), name)
			}
		}
	}
	return events, nil
}

func hlLedgerAmountField(infoType string, d hlLedgerEventDelta) string {
	if infoType == "userFunding" {
		return "usdc"
	}
	switch d.Type {
	case "deposit", "withdraw", "accountClassTransfer", "internalTransfer", "subAccountTransfer", "vaultDeposit", "vaultCreate", "vaultDistribution":
		return "usdc"
	case "vaultWithdraw":
		return "netWithdrawnUsd"
	case "send", "rewardsClaim":
		return "amount"
	}
	return ""
}

func hlCompleteLedgerRows(events []hlLedgerEvent) (rows []hlLedgerEvent, oneStamp bool) {
	if len(events) < hlAccountEventPage {
		return events, false
	}
	first, last := events[0].Time, events[0].Time
	for _, ev := range events {
		first, last = min(first, ev.Time), max(last, ev.Time)
	}
	if first == last {
		return events, true
	}
	rows = make([]hlLedgerEvent, 0, len(events))
	for _, ev := range events {
		if ev.Time < last {
			rows = append(rows, ev)
		}
	}
	return rows, false
}

func hlLedgerKey(key SharedWalletKey) SharedWalletKey {
	if key.Platform == "hyperliquid" && hlInfoEndpoint() == hlTestnetURL && !strings.HasPrefix(key.Account, hlTestnetLedgerPrefix) {
		key.Account = hlTestnetLedgerPrefix + key.Account
	}
	return key
}

func (key SharedWalletKey) venueAccount() string {
	if key.Platform != "hyperliquid" {
		return key.Account
	}
	return strings.TrimPrefix(key.Account, hlTestnetLedgerPrefix)
}

func (key SharedWalletKey) ledgerID(id string) string {
	if key.Platform == "hyperliquid" && strings.HasPrefix(key.Account, hlTestnetLedgerPrefix) {
		return id + hlTestnetLedgerSuffix
	}
	return id
}

func (key SharedWalletKey) venueID(id string) string {
	if key.ledgerID("") == "" {
		return id
	}
	return strings.TrimSuffix(id, hlTestnetLedgerSuffix)
}
