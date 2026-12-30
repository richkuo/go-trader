package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const hlReadCompareUsage = "Usage: go-trader hl-read-compare --symbol <coin> --since-ms <unix ms> [--config <path>] [--oids <id,id>] [--cloids <0x..,0x..>] [--timeframe 1h]"

type hlCompareRead struct {
	name  string
	skip  map[string]bool
	moves map[string]bool
	near  bool
	run   func() (any, error)
}

func hlCompareReads(coin string, sinceMs, untilMs, closedMs int64, oids []int64, cloids []string, timeframe string) []hlCompareRead {
	venue := newQuoteLiveVenue(hyperliquidEntryAccountKey(), "")
	since := time.UnixMilli(sinceMs)
	reads := []hlCompareRead{
		{name: "open_orders " + coin, run: func() (any, error) {
			orders, readErr, err := RunHyperliquidListOpenOrderOIDs(hyperliquidCheckScript, coin)
			if err == nil && readErr != "" {
				err = errors.New(readErr)
			}
			return orders, err
		}},
		{name: "open_orders all", run: func() (any, error) {
			all, err := RunHyperliquidListAllOpenOrders(hyperliquidCheckScript)
			if err == nil && all.ReadErr != "" {
				err = errors.New(all.ReadErr)
			}
			return map[string]any{"orders": all.Orders, "decimals": all.Decimals}, err
		}},
		{name: "fill_history", run: func() (any, error) {
			res, err := runFetchHLUserFills(since)
			if err == nil && res.Error != "" {
				err = errors.New(res.Error)
			}
			if err != nil {
				return nil, err
			}
			return map[string]any{"by_oid": res.ByOID, "fill_count": res.FillCount, "page_count": res.PageCount}, nil
		}},
		{name: "quote_fills " + coin, skip: map[string]bool{"account": true}, run: func() (any, error) {
			return venue.RecoverFills(shutdownReadOnlyCtx, coin, sinceMs, untilMs)
		}},
		{name: "quote_position " + coin, skip: map[string]bool{"account": true, "read_at_ms": true}, moves: map[string]bool{".free_margin": true, ".liquidation_px": true}, run: func() (any, error) {
			return venue.Position(shutdownReadOnlyCtx, coin)
		}},
		{name: "candle_range " + coin, run: func() (any, error) {
			candles, source, err := FetchUICandles(UICandleRequest{From: since, To: time.UnixMilli(closedMs), Strategy: StrategyConfig{ID: "hl-read-compare",
				Platform: "hyperliquid", Type: "perps", Args: []string{"hl-read-compare", coin, timeframe, "--mode=paper"}}})
			return map[string]any{"candles": candles, "source": source}, err
		}},
	}
	for _, method := range []string{"simple", "wilder"} {
		reads = append(reads, hlCompareRead{name: "atr " + method + " " + coin, near: true, moves: map[string]bool{".atr": true}, run: func() (any, error) {
			res, _, err := RunHyperliquidFetchATR(hyperliquidCheckScript, coin, timeframe, 14, method)
			if err == nil && res.Error != "" {
				err = errors.New(res.Error)
			}
			return res, err
		}})
	}
	if len(oids) > 0 {
		reads = append(reads, hlCompareRead{name: "limit_status " + coin, skip: map[string]bool{"timestamp": true}, run: func() (any, error) {
			res, _, err := RunHyperliquidLimitStatus(hyperliquidCheckScript, coin, oids, sinceMs)
			if err == nil && res.Error != "" {
				err = errors.New(res.Error)
			}
			return res, err
		}})
	}
	for _, cloid := range cloids {
		reads = append(reads, hlCompareRead{name: "entry_recovery " + cloid, skip: map[string]bool{"account": true, "checked_at_ms": true, "timestamp": true}, run: func() (any, error) {
			res, _, err := RunHyperliquidRecoverEntry(hyperliquidCheckScript, coin, cloid, "", sinceMs, untilMs)
			return res, err
		}}, hlCompareRead{name: "quote_status " + cloid, run: func() (any, error) {
			out, err := venue.Status(shutdownReadOnlyCtx, quoteOrderRequest{Coin: coin, ClientOrderID: cloid}, "")
			if err == nil && out.Status == quoteOutcomeUnknown {
				err = errors.New(out.Detail)
			}
			if out.Status == quoteOutcomeAbsent {
				out.VenueTimeMs = 0
			}
			return out, err
		}})
	}
	return reads
}

func hlCompareFlatten(v any, skip map[string]bool) (map[string]string, error) {
	blob, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(blob))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return nil, err
	}
	out := map[string]string{}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				if !skip[k] {
					walk(path+"."+k, child)
				}
			}
		case []any:
			out[path+".length"] = strconv.Itoa(len(x))
			for i, child := range x {
				walk(fmt.Sprintf("%s[%d]", path, i), child)
			}
		case nil:
		default:
			out[path] = fmt.Sprint(x)
		}
	}
	walk("", tree)
	return out, nil
}

const hlCompareFloatTolerance = 1e-12

func hlCompareNear(a, b string) bool {
	x, xerr := strconv.ParseFloat(a, 64)
	y, yerr := strconv.ParseFloat(b, 64)
	return xerr == nil && yerr == nil && math.Abs(x-y) <= hlCompareFloatTolerance*math.Max(math.Abs(x), math.Abs(y))
}

func hlCompareDiff(a, b map[string]string, near bool) []string {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	var out []string
	for _, k := range sortedStringKeys(keys) {
		av, aok := a[k]
		bv, bok := b[k]
		if aok != bok || (av != bv && !(near && hlCompareNear(av, bv))) {
			out = append(out, fmt.Sprintf("%s python=%q go=%q", k, av, bv))
		}
	}
	return out
}

func hlCompareIn(mode string, r hlCompareRead) (map[string]string, error) {
	hlReadSelectionState.Store(&hlReadSelection{Mode: mode, Generation: currentHLReadSelection().Generation + 1})
	v, err := r.run()
	if err != nil {
		return nil, err
	}
	return hlCompareFlatten(v, r.skip)
}

func runHLReadCompare(args []string) int {
	fs := flag.NewFlagSet("hl-read-compare", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	symbol := fs.String("symbol", "", "Hyperliquid coin to compare")
	sinceMs := fs.Int64("since-ms", 0, "Start of the compared fills and candles, in Unix milliseconds")
	oidList := fs.String("oids", "", "Comma-separated limit order ids of the coin")
	cloidList := fs.String("cloids", "", "Comma-separated client order ids of the coin")
	timeframe := fs.String("timeframe", "1h", "Candle interval")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	var oids []int64
	for _, text := range splitHLCompareList(*oidList) {
		oid, ok := hlExactInt(text)
		if !ok || oid <= 0 {
			fmt.Fprintf(os.Stderr, "error: --oids has %q, which is not a positive order id\n", text)
			return 2
		}
		oids = append(oids, oid)
	}
	cloids := splitHLCompareList(*cloidList)
	for _, cloid := range cloids {
		if !hlCloidPattern.MatchString(cloid) {
			fmt.Fprintf(os.Stderr, "error: --cloids has %q, which is not a 16-byte hex value\n", cloid)
			return 2
		}
	}
	intervalMs, ok := hlCandleIntervalMs(*timeframe)
	if !ok {
		fmt.Fprintf(os.Stderr, "error: --timeframe %q is not a Hyperliquid candle interval\n", *timeframe)
		return 2
	}
	if *symbol == "" || *sinceMs <= 0 || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, hlReadCompareUsage)
		return 2
	}
	cfg, err := LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		return 1
	}
	applyProcessVenueWritePolicy(cfg)
	startHLReadsForCommand(cfg)
	account := hyperliquidAccountAddress()
	if !hlStrictAccountPattern.MatchString(account) {
		fmt.Fprintln(os.Stderr, "error: HYPERLIQUID_ACCOUNT_ADDRESS is not a 0x-prefixed 40-hex-digit address, so account reads cannot be compared")
		return 1
	}
	if err := os.Setenv("GO_TRADER_HL_OHLCV_CACHE", "0"); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	now := time.Now().UnixMilli()
	return compareHLReads(os.Stdout, regexp.MustCompile("(?i)"+account), hlCompareReads(*symbol, *sinceMs, now, now/intervalMs*intervalMs-intervalMs, oids, cloids, *timeframe))
}

func splitHLCompareList(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' })
}

func compareHLReads(w io.Writer, account *regexp.Regexp, reads []hlCompareRead) int {
	var equal, different, unstable, failed int
	print := func(format string, a ...any) {
		fmt.Fprintln(w, account.ReplaceAllString(fmt.Sprintf(format, a...), "<account>"))
	}
	for _, r := range reads {
		var got [3]map[string]string
		var problem string
		for i, mode := range []string{hlReadsPython, hlReadsGo, hlReadsPython} {
			var err error
			if got[i], err = hlCompareIn(mode, r); err != nil {
				problem = fmt.Sprintf("the %s read %d failed: %v", mode, i+1, err)
				break
			}
		}
		if problem != "" {
			failed++
			print("FAILED    %s: %s", r.name, problem)
			continue
		}
		moved := ""
		for field := range r.moves {
			if got[0][field] != got[2][field] {
				moved += " " + field
				for _, fields := range got {
					delete(fields, field)
				}
			}
		}
		if moved != "" {
			moved = "; the market moved" + moved
		}
		first, last := hlCompareDiff(got[0], got[1], r.near), hlCompareDiff(got[2], got[1], r.near)
		switch {
		case len(first) == 0 || len(last) == 0:
			equal++
			print("EQUAL     %s: %d fields%s", r.name, len(got[1]), moved)
		case len(hlCompareDiff(got[0], got[2], r.near)) > 0:
			unstable++
			print("UNSTABLE  %s: the two python reads differ, so run the comparison again", r.name)
		default:
			different++
			print("DIFFERENT %s: %d fields", r.name, len(first))
			for _, line := range first[:min(len(first), 20)] {
				print("  %s", line)
			}
		}
	}
	print("equal=%d different=%d unstable=%d failed=%d", equal, different, unstable, failed)
	if different+unstable+failed > 0 {
		return 1
	}
	return 0
}
