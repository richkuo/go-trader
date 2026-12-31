package main

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

const hlRecoveryMaxOIDLookups = 40

type hlFillScan struct {
	Fills     []hlFill
	Window    []hlFill
	Later     []hlFill
	Complete  bool
	Reason    string
	FromMs    int64
	ThroughMs int64
	Pages     int
	Conflicts []string
}

func (op hlReadOp) scanFills(sinceMs, untilMs int64) (hlFillScan, error) {
	const maxPages = hlFillsRecentLimit/hlFillsMinPage + 1
	scan := hlFillScan{FromMs: sinceMs}
	seen := map[string]string{}
	start := sinceMs
	for {
		if scan.Pages >= maxPages {
			scan.Reason = fmt.Sprintf("the fill history needs more than %d pages", maxPages)
			return scan, nil
		}
		requestedAt := hlReadNow().UnixMilli()
		page, err := op.userFills(start, nil)
		if err != nil {
			return scan, err
		}
		scan.Pages++
		added, untimed := 0, false
		for _, f := range page {
			if !f.Timed {
				if untilMs > 0 {
					scan.Reason = "a fill page carries a fill with no time, so the attempt window cannot be bounded"
					return scan, nil
				}
				untimed = true
			}
			key := f.key()
			if body, known := seen[key]; known {
				if body != f.Body {
					scan.Conflicts = append(scan.Conflicts, key)
				}
				continue
			}
			seen[key] = f.Body
			scan.Fills = append(scan.Fills, f)
			added++
		}
		full := len(page) >= hlFillsMinPage
		switch {
		case len(scan.Fills) >= hlFillsRecentLimit:
			scan.Reason = fmt.Sprintf("%d fills since the attempt window reach the %d fills the venue retains", len(scan.Fills), hlFillsRecentLimit)
			return scan, nil
		case added == 0 && full:
			scan.Reason = "a full fill page did not advance in time"
			return scan, nil
		case !full:
			scan.Complete, scan.ThroughMs = true, requestedAt
			if untilMs <= 0 {
				scan.Window = scan.Fills
				return scan, nil
			}
			scan.ThroughMs = min(untilMs, requestedAt)
			for _, f := range scan.Fills {
				if f.TimeMs <= untilMs {
					scan.Window = append(scan.Window, f)
				} else {
					scan.Later = append(scan.Later, f)
				}
			}
			return scan, nil
		case untimed:
			scan.Reason = "a full fill page carries a fill with no time, so the next page cannot be read"
			return scan, nil
		case !hlFillsOrdered(page):
			scan.Reason = "a full fill page is not in time order, so the next page cannot be read"
			return scan, nil
		case page[len(page)-1].TimeMs <= start:
			scan.Reason = "a full fill page did not advance in time"
			return scan, nil
		}
		start = page[len(page)-1].TimeMs
	}
}

func (op hlReadOp) attributeFills(fills []hlFill) (labels []string, reason string) {
	byOID := map[int64]string{}
	for _, f := range fills {
		if f.Cloid != "" {
			labels = append(labels, f.Cloid)
			continue
		}
		cloid, known := byOID[f.OID]
		if !known {
			if len(byOID) >= hlRecoveryMaxOIDLookups {
				return labels, fmt.Sprintf("more than %d fill orders need a client id lookup", hlRecoveryMaxOIDLookups)
			}
			reply, err := op.orderStatus(f.OID)
			if err != nil {
				return labels, fmt.Sprintf("order %d lookup failed: %v", f.OID, err)
			}
			if !reply.Known {
				return labels, fmt.Sprintf("order %d of a fill in the window is no longer retained, so its client id is unknown", f.OID)
			}
			if reply.Coin != f.Coin {
				return labels, fmt.Sprintf("order %d lookup failed: it names coin %q, not the %q of its fill", f.OID, reply.Coin, f.Coin)
			}
			cloid = reply.Cloid
			byOID[f.OID] = cloid
		}
		labels = append(labels, cloid)
	}
	return labels, ""
}

type hlRecoveryScan struct {
	op         hlReadOp
	symbol     string
	scan       hlFillScan
	attributed bool
	labels     []string
	reason     string
}

func (r *hlRecoveryScan) attribution() ([]string, string, bool) {
	if !r.scan.Complete {
		return nil, "", false
	}
	if !r.attributed {
		r.labels, r.reason = r.op.attributeFills(r.scan.Window)
		r.attributed = true
	}
	return r.labels, r.reason, r.reason == ""
}

func (r *hlRecoveryScan) evidence(cloid string) (*entryRecoveryOrder, error) {
	reply, err := r.op.orderStatus(cloid)
	if err != nil {
		return nil, err
	}
	want := strings.ToLower(cloid)
	out := &entryRecoveryOrder{}
	var mine []hlFill
	attributed, reason := true, ""
	contradiction := ""
	if reply.Known {
		if err := r.fillOrder(out, reply); err != nil {
			return nil, err
		}
		for _, f := range r.scan.Fills {
			if f.OID == reply.OID {
				mine = append(mine, f)
			}
			if f.Cloid != "" && (f.OID == reply.OID) != (f.Cloid == want) {
				contradiction = fmt.Sprintf("a fill of order %d carries client order id %s, which contradicts order %d of client order id %s", f.OID, f.Cloid, reply.OID, want)
			}
		}
	} else {
		var labels []string
		labels, reason, attributed = r.attribution()
		window := r.scan.Window
		if !r.scan.Complete {
			window = r.scan.Fills
		}
		for i, f := range window {
			if (i < len(labels) && labels[i] == want) || (i >= len(labels) && f.Cloid == want) {
				mine = append(mine, f)
			}
		}
		for _, f := range r.scan.Later {
			if f.Cloid == want {
				mine = append(mine, f)
			}
		}
	}
	for _, f := range mine {
		if f.Coin != r.symbol {
			return nil, fmt.Errorf("a fill of order %d names coin %q, not %q", f.OID, f.Coin, r.symbol)
		}
		size, px, fee, err := hlFillFloats(f)
		if err != nil {
			return nil, err
		}
		out.FillQty += size
		out.FillNotional += float64(size * px)
		out.FillFee += fee
		out.FillCount++
	}
	if out.FillQty > 0 {
		out.FillAvgPx = out.FillNotional / out.FillQty
	}
	out.FillsComplete = out.Found && math.Abs(out.FillQty-out.ExecutedSz) <= math.Max(1e-9, math.Abs(out.ExecutedSz)*1e-6)
	cov := &entryFillCoverage{Complete: r.scan.Complete && attributed, FromMs: r.scan.FromMs, Pages: r.scan.Pages, Rows: len(r.scan.Fills),
		MatchedCount: out.FillCount, MatchedQty: out.FillQty, Source: "userFillsByTime"}
	if len(r.scan.Conflicts) > 0 {
		contradiction = fmt.Sprintf("the fill history returned %d conflicting duplicate fill row(s)", len(r.scan.Conflicts))
	}
	if contradiction != "" {
		cov.Complete, cov.QueryError, cov.Reason = false, contradiction, contradiction
		out.FillsComplete = false
	}
	switch {
	case cov.Complete:
		cov.ThroughMs = r.scan.ThroughMs
	case cov.Reason != "":
	case r.scan.Reason != "":
		cov.Reason = r.scan.Reason
	case reason != "":
		cov.Reason = reason
	default:
		cov.Reason = "the fill history is incomplete"
	}
	out.Coverage = cov
	return out, nil
}

func (r *hlRecoveryScan) fillOrder(out *entryRecoveryOrder, reply hlOrderReply) error {
	if reply.Coin != r.symbol {
		return fmt.Errorf("orderStatus names coin %q, not the requested %q", reply.Coin, r.symbol)
	}
	orig, err := hlFloatNumber(reply.Order["origSz"], "origSz")
	if err != nil {
		return err
	}
	remaining, err := hlFloatNumber(reply.Order["sz"], "sz")
	if err != nil {
		return err
	}
	if orig <= 0 || remaining < 0 || remaining > orig || (reply.Status == "filled" && remaining != 0) {
		return fmt.Errorf("orderStatus reports %s with an original size of %v and a remaining size of %v, which cannot both be true", reply.Status, orig, remaining)
	}
	if raw := reply.Order["triggerPx"]; raw != nil && raw != "" {
		if out.TriggerPx, err = hlFloatNumber(raw, "triggerPx"); err != nil {
			return err
		}
	}
	switch reply.Order["side"] {
	case "B":
		out.Side = "buy"
	case "A":
		out.Side = "sell"
	}
	out.Found, out.Status, out.OrderID = true, reply.Status, strconv.FormatInt(reply.OID, 10)
	out.OrigSz, out.RemainingSz, out.ExecutedSz = orig, remaining, orig-remaining
	if reply.Status == "filled" {
		out.ExecutedSz = orig
	}
	out.Terminal = !slices.Contains([]string{"open", "triggered"}, reply.Status)
	return nil
}

func goHyperliquidRecoverEntry(sel hlReadSelection, symbol, cloid, stopCloid string, sinceMs, untilMs int64) (*entryRecoveryResult, string, error) {
	res := &entryRecoveryResult{Platform: "hyperliquid", CheckedAtMs: hlReadNow().UnixMilli()}
	fail := func(err error) (*entryRecoveryResult, string, error) {
		res.Order, res.Stop = nil, nil
		res.Error = fmt.Sprintf("entry recovery query failed: %v", err)
		return res, "", errors.New("recovery query error: " + res.Error)
	}
	op, cancel, err := beginHLReadOp(shutdownReadOnlyCtx, sel, string(feedRestHLEntryRecovery), true, entryRecoveryQueryTimeout)
	defer cancel()
	if err != nil {
		return fail(err)
	}
	res.Account = op.Key
	r := &hlRecoveryScan{op: op, symbol: symbol}
	if r.scan, err = op.scanFills(sinceMs, untilMs); err != nil {
		return fail(err)
	}
	if res.Order, err = r.evidence(cloid); err != nil {
		return fail(err)
	}
	if stopCloid != "" {
		if res.Stop, err = r.evidence(stopCloid); err != nil {
			return fail(err)
		}
	}
	res.CheckedAtMs = hlReadNow().UnixMilli()
	return res, "", nil
}
