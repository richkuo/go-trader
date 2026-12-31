package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
)

const binanceUSReadCompareUsage = "Usage: go-trader binanceus-read-compare [--config <path>] [--symbols <A/USDT,B/USD>] | [--config <path>] --checks [--catalog] [--capture <file> | --replay <file>]"

type binanceUSCompareRead struct {
	name    string
	prices  map[string]float64
	reasons map[string]string
	err     error
}

func (r binanceUSCompareRead) text(sym string) string {
	if px, ok := r.prices[sym]; ok {
		return strconv.FormatFloat(px, 'g', -1, 64)
	}
	if reason := r.reasons[sym]; reason != "" {
		return "missing (" + reason + ")"
	}
	return "missing"
}

func binanceUSComparePython(symbols []string) binanceUSCompareRead {
	prices, stderr, err := fetchPricesPython(symbols)
	r := binanceUSCompareRead{name: binanceUSReadsPython, prices: prices, reasons: map[string]string{}, err: err}
	for _, line := range strings.Split(stderr, "\n") {
		for _, sym := range symbols {
			if reason, ok := strings.CutPrefix(line, "Failed to fetch "+sym+": "); ok {
				r.reasons[sym] = fmt.Sprintf("%.200s", processEgress.redact(strings.TrimSpace(reason)))
			}
		}
	}
	return r
}

func binanceUSCompareGo(symbols []string) binanceUSCompareRead {
	prices, missing, err := binanceUSVenue.fetchPrices(shutdownReadOnlyCtx, symbols, venueRequestTrading)
	r := binanceUSCompareRead{name: binanceUSReadsGo, prices: prices, reasons: map[string]string{}, err: err}
	for sym, reason := range missing {
		r.reasons[sym] = reason.Error()
	}
	return r
}

func runBinanceUSReadCompare(args []string) int {
	fs := flag.NewFlagSet("binanceus-read-compare", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	symbolList := fs.String("symbols", "", "Comma-separated symbols; the default is each symbol that the config prices on Binance US")
	checks := fs.Bool("checks", false, "Compare the Go checks, marks, settlements and regime bundles of each Binance US spot and IBKR options strategy with Python on the same replies")
	capture := fs.String("capture", "", "With --checks, write the venue replies and the clock to this file")
	replay := fs.String("replay", "", "With --checks, compare on a file from --capture and send no venue request")
	catalog := fs.Bool("catalog", false, "With --checks, also compare each spot strategy of the catalog on each configured symbol and timeframe")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || !*checks && (*catalog || *capture != "" || *replay != "") || *checks && *symbolList != "" || *capture != "" && *replay != "" {
		fmt.Fprintln(os.Stderr, binanceUSReadCompareUsage)
		return 2
	}
	cfg, err := LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		return 1
	}
	applyProcessVenueWritePolicy(cfg)
	if *checks {
		return compareBinanceUSChecks(os.Stdout, cfg, spotCompareOptions{catalog: *catalog, capture: *capture, replay: *replay})
	}
	symbols := splitHLCompareList(*symbolList)
	if len(symbols) == 0 {
		symbols = configuredPriceSymbols(cfg.Strategies, laneBinanceUS)
	}
	slices.Sort(symbols)
	symbols = slices.Compact(symbols)
	if len(symbols) == 0 {
		fmt.Fprintln(os.Stderr, "error: the config has no spot symbol to compare; name symbols with --symbols")
		return 2
	}
	return compareBinanceUSReads(os.Stdout, symbols)
}

func compareBinanceUSReads(w io.Writer, symbols []string) int {
	reads := [3]binanceUSCompareRead{binanceUSComparePython(symbols), binanceUSCompareGo(symbols), binanceUSComparePython(symbols)}
	failed := len(reads[0].prices)+len(reads[1].prices)+len(reads[2].prices) == 0
	for i, r := range reads {
		if r.err != nil {
			failed = true
			fmt.Fprintf(w, "the %s read %d failed: %s\n", r.name, i+1, processEgress.redact(r.err.Error()))
		}
	}
	counts := map[string]int{}
	for _, sym := range symbols {
		same := func(a, b binanceUSCompareRead) bool {
			x, xok := a.prices[sym]
			y, yok := b.prices[sym]
			return xok == yok && x == y
		}
		priced := func(r binanceUSCompareRead) bool {
			_, ok := r.prices[sym]
			return ok
		}
		verdict := "DIFFERENT"
		switch {
		case failed || !slices.ContainsFunc(reads[:], priced):
			verdict = "FAILED"
		case priced(reads[1]) && (same(reads[0], reads[1]) || same(reads[2], reads[1])):
			verdict = "EQUAL"
		case !same(reads[0], reads[2]):
			verdict = "UNSTABLE"
		}
		counts[verdict]++
		fmt.Fprintf(w, "%-9s %s python=%s go=%s python=%s\n", verdict, sym, reads[0].text(sym), reads[1].text(sym), reads[2].text(sym))
	}
	budget := binanceUSVenue.budget.view()
	fmt.Fprintf(w, "weight_limit=%d limit_source=%s used_weight=%d\n", budget.Limit, budget.LimitSource, budget.Used)
	fmt.Fprintf(w, "equal=%d different=%d unstable=%d failed=%d\n", counts["EQUAL"], counts["DIFFERENT"], counts["UNSTABLE"], counts["FAILED"])
	if counts["EQUAL"] != len(symbols) {
		return 1
	}
	return 0
}
