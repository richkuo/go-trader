package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"trading-scheduler/strategyengine"
)

type hlQuoteRead func(op hlReadOp, nowMs int64, out *quoteScriptOutput) error

func (v *quoteLiveVenue) goRead(ctx context.Context, label string, read hlQuoteRead) (quoteScriptOutput, bool, error) {
	sel, use := selectHLRead(v.script, true)
	if !use {
		return quoteScriptOutput{}, false, nil
	}
	nowMs := hlReadNow().UnixMilli()
	out := quoteScriptOutput{CheckedAt: nowMs}
	op, cancel, err := beginHLReadOp(ctx, sel, string(feedRestHLQuoteRead), true, quoteVenueScriptTimeout)
	defer cancel()
	if err == nil {
		out.Account = op.Key
		if op.Key != v.account {
			err = fmt.Errorf("the configured account is %q, not %q", op.Key, v.account)
		} else {
			err = read(op, nowMs, &out)
		}
	}
	if err != nil {
		return quoteScriptOutput{}, true, fmt.Errorf("quote %s failed: %w", label, err)
	}
	return out, true, nil
}

func quoteReadStatus(coin, cloid string) hlQuoteRead {
	return func(op hlReadOp, _ int64, out *quoteScriptOutput) error {
		reply, err := op.orderStatus(cloid)
		if err != nil {
			return err
		}
		if reply.Known && reply.Coin != coin {
			return fmt.Errorf("orderStatus names coin %q, not the requested %q", reply.Coin, coin)
		}
		outcome := hlQuoteOutcome(reply, hlReadNow().UnixMilli())
		out.Outcome = &outcome
		return nil
	}
}

func hlQuoteOutcome(reply hlOrderReply, nowMs int64) quoteOrderOutcome {
	if !reply.Known {
		return quoteOrderOutcome{Status: quoteOutcomeAbsent, VenueTimeMs: nowMs, Detail: "the venue does not know this client id"}
	}
	unknown := func(why string) quoteOrderOutcome {
		return quoteOrderOutcome{Status: quoteOutcomeUnknown, VenueTimeMs: nowMs, Detail: why}
	}
	orig, err := hlExactNumber(reply.Order["origSz"], "origSz")
	if err != nil {
		return unknown(err.Error())
	}
	remaining, err := hlExactNumber(reply.Order["sz"], "sz")
	if err != nil {
		return unknown(err.Error())
	}
	if orig.Sign() <= 0 || remaining.Sign() < 0 || remaining.Cmp(orig) > 0 || (reply.Status == "filled" && remaining.Sign() != 0) {
		return unknown(fmt.Sprintf("the order sizes contradict the state %s: original %s, remaining %s", reply.Status, quoteDecimalText(orig), quoteDecimalText(remaining)))
	}
	executed := new(big.Rat).Sub(orig, remaining)
	accepted := hlPositiveMs(reply.Order["timestamp"])
	out := quoteOrderOutcome{VenueOrderID: fmt.Sprintf("%d", reply.OID), VenueTimeMs: nowMs, FilledQty: quoteDecimalText(executed)}
	if at := hlPositiveMs(reply.Wrapper["statusTimestamp"]); at > 0 {
		out.VenueTimeMs = at
	} else if accepted > 0 {
		out.VenueTimeMs = accepted
	}
	switch state := hlVenueOrderState(reply.Status); state {
	case "live":
		out.Status, out.AcceptedAtMs = quoteOutcomeResting, accepted
	case "triggered":
		out.Status, out.AcceptedAtMs = quoteOutcomeTriggered, accepted
	case "filled":
		out.Status = quoteOutcomeFilled
	case "cancelled":
		out.Status, out.Detail = quoteOutcomeCancelled, reply.Status
	case "rejected":
		out.Status, out.Detail = quoteOutcomeRejected, reply.Status
	default:
		out.Status, out.Detail = quoteOutcomeUnknown, fmt.Sprintf("unfamiliar order state '%s'", reply.Status)
	}
	return out
}

func quoteReadFills(coin string, sinceMs, untilMs int64) hlQuoteRead {
	return func(op hlReadOp, _ int64, out *quoteScriptOutput) error {
		recovery, err := op.quoteFills(coin, sinceMs, untilMs)
		if err != nil {
			return err
		}
		out.Recovery = &recovery
		out.CheckedAt = hlReadNow().UnixMilli()
		return nil
	}
}

func (op hlReadOp) quoteFills(coin string, sinceMs, untilMs int64) (quoteFillRecovery, error) {
	const maxPages = hlFillsRecentLimit/hlFillsMinPage + 1
	out := quoteFillRecovery{Fills: []quoteRawFill{}, Coverage: quoteFillCoverage{FromMs: sinceMs}}
	cov := &out.Coverage
	seen := map[string]string{}
	var kept []hlFill
	start := sinceMs
	for !cov.Complete && cov.Reason == "" {
		if cov.Pages >= maxPages {
			cov.Reason = fmt.Sprintf("the fill history needs more than %d pages", maxPages)
			break
		}
		requestedAt := hlReadNow().UnixMilli()
		page, err := op.userFills(start, nil)
		if err != nil {
			return quoteFillRecovery{}, err
		}
		cov.Pages++
		added := 0
		for _, f := range page {
			if !f.Timed || f.TID == "" {
				cov.Reason = "a fill page carries a fill with no time, trade id or order id"
				break
			}
			key := strings.Join([]string{f.Coin, fmt.Sprint(f.OID), fmt.Sprint(f.TimeMs), f.TID}, "|")
			if body, known := seen[key]; known {
				if body != f.Body {
					out.Conflicts = append(out.Conflicts, fmt.Sprintf("fill %s was returned twice with different bodies", key))
				}
				continue
			}
			seen[key] = f.Body
			kept = append(kept, f)
			added++
		}
		full := len(page) >= hlFillsMinPage
		switch {
		case cov.Reason != "":
		case len(kept) >= hlFillsRecentLimit:
			cov.Reason = fmt.Sprintf("%d fills reach the %d fills the venue retains", len(kept), hlFillsRecentLimit)
		case added == 0 && full:
			cov.Reason = "a full fill page did not advance in time"
		case !full:
			cov.Complete, cov.ThroughMs = true, requestedAt
			if untilMs > 0 {
				cov.ThroughMs = min(untilMs, requestedAt)
			}
		case !hlFillsOrdered(page):
			cov.Reason = "a full fill page is not in time order"
		case page[len(page)-1].TimeMs <= start:
			cov.Reason = "a full fill page did not advance in time"
		default:
			start = page[len(page)-1].TimeMs
		}
	}
	for _, f := range kept {
		if f.Coin != coin || (untilMs > 0 && f.TimeMs > untilMs) {
			continue
		}
		if _, _, _, err := hlFillAmounts(f); err != nil {
			return quoteFillRecovery{}, err
		}
		out.Fills = append(out.Fills, hlQuoteFill(f, op.Key))
	}
	return out, nil
}

func hlQuoteFill(f hlFill, account string) quoteRawFill {
	text := func(key string) string {
		if f.Raw[key] == nil {
			return ""
		}
		return hlPythonStr(f.Raw[key])
	}
	side := text("side")
	switch side {
	case "B":
		side = "buy"
	case "A":
		side = "sell"
	}
	asset := text("feeToken")
	if asset == "" {
		asset = "USDC"
	}
	return quoteRawFill{Account: account, Coin: f.Coin, Side: side, Px: text("px"), Size: text("sz"), Fee: text("fee"), FeeAsset: asset,
		StartPosition: text("startPosition"), TimeMs: f.TimeMs, TradeID: f.TID, OrderID: fmt.Sprintf("%d", f.OID), ClientOrderID: f.Cloid,
		Raw: string(strategyengine.PythonJSON(f.Raw))}
}

func quoteReadPosition(coin string) hlQuoteRead {
	return func(op hlReadOp, nowMs int64, out *quoteScriptOutput) error {
		pos := quotePositionRead{Account: op.Key, Coin: coin, Size: "0", ReadAtMs: nowMs}
		err := op.post("clearinghouseState", map[string]any{"user": op.Account, "dex": ""}, 0, func(reply any) (int, error) {
			state, _ := reply.(map[string]any)
			rows, ok := state["assetPositions"].([]any)
			if !ok {
				return 0, errors.New("clearinghouseState returned no position list")
			}
			found := false
			for _, v := range rows {
				row, _ := v.(map[string]any)
				p, _ := row["position"].(map[string]any)
				name, _ := p["coin"].(string)
				if name == "" {
					return 0, fmt.Errorf("clearinghouseState returned a position with no coin: %s", hlReplyText(v))
				}
				if name != coin {
					continue
				}
				if found {
					return 0, fmt.Errorf("clearinghouseState returned more than one position for %s", coin)
				}
				found = true
				if _, err := hlExactNumber(p["szi"], "position size"); err != nil {
					return 0, err
				}
				pos.Size = hlPythonStr(p["szi"])
				if raw := p["liquidationPx"]; raw != nil && raw != "" {
					px, err := hlFloatNumber(raw, "liquidation price")
					if err != nil || px < 0 {
						return 0, fmt.Errorf("position for %s carries liquidation price %s", coin, hlReplyText(raw))
					}
					pos.LiquidationPx = px
				}
			}
			if raw := state["withdrawable"]; raw != nil && raw != "" {
				if _, err := hlExactNumber(raw, "withdrawable margin"); err != nil {
					return 0, err
				}
				pos.FreeMargin = hlPythonStr(raw)
			}
			return 0, nil
		})
		if err != nil {
			return err
		}
		out.Position = &pos
		return nil
	}
}
