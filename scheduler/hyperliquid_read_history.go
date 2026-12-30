package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const hlHistoryMaxPages = 200

func goHyperliquidUserFills(sel hlReadSelection, since time.Time, timeout time.Duration, reason feedRestReason) (*HLUserFillsResult, error) {
	op, cancel, err := beginHLReadOp(context.Background(), sel, string(reason), true, timeout)
	defer cancel()
	refused := &HLUserFillsResult{ByOID: map[string]HLFillSummary{}, AccountAddress: op.Account}
	if err != nil {
		refused.Error = err.Error()
		return refused, nil
	}
	res, err := op.accountHistory(since.UnixMilli())
	if err == nil {
		return res, nil
	}
	var late *hlReadTimeoutError
	if errors.As(err, &late) {
		return nil, err
	}
	refused.Error = err.Error()
	return refused, nil
}

type hlHistoryOrder struct {
	HLFillSummary
	pxSum float64
}

func (op hlReadOp) accountHistory(sinceMs int64) (*HLUserFillsResult, error) {
	if sinceMs <= 0 {
		return nil, errors.New("the fill history start must be after the Unix epoch")
	}
	endMs := hlReadNow().UnixMilli()
	res := &HLUserFillsResult{ByOID: map[string]HLFillSummary{}, AccountAddress: op.Account}
	orders := map[int64]*hlHistoryOrder{}
	seen := map[string]string{}
	cursor := sinceMs
	for cursor <= endMs {
		if res.PageCount >= hlHistoryMaxPages {
			return nil, fmt.Errorf("the fill history needs more than %d pages", hlHistoryMaxPages)
		}
		page, err := op.userFills(cursor, &endMs)
		if err != nil {
			return nil, fmt.Errorf("user_fills_by_time failed at page %d: %w", res.PageCount+1, err)
		}
		res.PageCount++
		if len(page) == 0 {
			break
		}
		next, added := cursor, 0
		for _, f := range page {
			if !f.Timed || f.TimeMs < cursor || f.TimeMs > endMs {
				return nil, fmt.Errorf("page %d carries a fill with a time outside its window: %s", res.PageCount, hlReplyText(f.Raw))
			}
			key := fmt.Sprintf("%d|%d|%s", f.TimeMs, f.OID, f.key())
			if body, known := seen[key]; known {
				if body != f.Body {
					return nil, fmt.Errorf("page %d returned a fill of order %d twice with different values", res.PageCount, f.OID)
				}
				continue
			}
			seen[key] = f.Body
			if err := addHLHistoryFill(orders, f); err != nil {
				return nil, fmt.Errorf("page %d: %w", res.PageCount, err)
			}
			res.FillCount++
			added++
			next = max(next, f.TimeMs)
		}
		full := len(page) >= hlFillsMinPage
		switch {
		case res.FillCount >= hlFillsRecentLimit:
			return nil, fmt.Errorf("%d fills reach the %d fills the venue retains, so older fills can be lost", res.FillCount, hlFillsRecentLimit)
		case full && !hlFillsOrdered(page):
			return nil, fmt.Errorf("page %d is full and is not in time order, so the next page cannot be read", res.PageCount)
		case full && next == cursor:
			return nil, fmt.Errorf("page %d is full and did not advance in time, so fills can be lost", res.PageCount)
		}
		if added == 0 {
			break
		}
		if next > cursor {
			cursor = next
		} else {
			cursor = next + 1
		}
	}
	for oid, o := range orders {
		if o.Qty > 0 {
			o.Px = o.pxSum / o.Qty
		}
		res.ByOID[strconv.FormatInt(oid, 10)] = o.HLFillSummary
	}
	return res, nil
}

func addHLHistoryFill(orders map[int64]*hlHistoryOrder, f hlFill) error {
	size, px, fee, err := hlFillFloats(f)
	if err != nil {
		return err
	}
	pnl, err := hlFloatNumber(f.Raw["closedPnl"], "fill closed PnL")
	if err != nil {
		return err
	}
	if f.OID <= 0 {
		return nil
	}
	coin := strings.ToUpper(strings.TrimSpace(f.Coin))
	o := orders[f.OID]
	switch {
	case o == nil:
		o = &hlHistoryOrder{HLFillSummary: HLFillSummary{Coin: coin, FirstTimeMS: f.TimeMs, LastTimeMS: f.TimeMs}}
		orders[f.OID] = o
	case o.Coin == "":
		o.Coin = coin
	case o.Coin != coin:
		o.Coin = ""
	}
	o.Fee += fee
	o.ClosedPnLGross += pnl
	o.Count++
	o.FirstTimeMS, o.LastTimeMS = min(o.FirstTimeMS, f.TimeMs), max(o.LastTimeMS, f.TimeMs)
	o.Qty += size
	o.pxSum += float64(size * px)
	return nil
}
