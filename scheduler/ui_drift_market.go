package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type driftPlanFileRef struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type driftPlanFrozenMatch struct {
	Name          string                      `json:"name"`
	ManifestPath  string                      `json:"manifest_path"`
	ManifestDir   string                      `json:"manifest_dir"`
	Provenance    map[string]any              `json:"provenance"`
	Symbol        string                      `json:"symbol"`
	HalfSpreadBps float64                     `json:"half_spread_bps"`
	Costs         map[string]any              `json:"costs"`
	Files         map[string]driftPlanFileRef `json:"files"`
}

type driftPlanMarketRequest struct {
	Coin           string `json:"coin"`
	Interval       string `json:"interval"`
	WarmupBars     int    `json:"warmup_bars"`
	CandleStartMs  int64  `json:"candle_start_ms"`
	CandleEndMs    int64  `json:"candle_end_ms"`
	FundingStartMs int64  `json:"funding_start_ms"`
	FundingEndMs   int64  `json:"funding_end_ms"`
}

type driftCachedSeries struct {
	Source         string
	Provenance     map[string]any
	Symbol         string
	HalfSpreadBps  float64
	Costs          map[string]any
	CandleStartMs  int64
	CandleEndMs    int64
	FundingStartMs int64
	FundingEndMs   int64
	MetaBytes      []byte
	MetaSHA256     string
	CandlesBytes   []byte
	CandlesSHA256  string
	FundingBytes   []byte
	FundingSHA256  string
	MetaName       string
	CandlesName    string
	FundingName    string
}

type driftRunMarketCache struct {
	entries map[string]*driftCachedSeries
}

func newDriftRunMarketCache() *driftRunMarketCache {
	return &driftRunMarketCache{entries: make(map[string]*driftCachedSeries)}
}

func (c *driftRunMarketCache) lookup(coin, interval string, req driftPlanMarketRequest) *driftCachedSeries {
	if c == nil {
		return nil
	}
	entry := c.entries[coin+"|"+interval]
	if entry == nil {
		return nil
	}
	if entry.CandleStartMs <= req.CandleStartMs && entry.CandleEndMs >= req.CandleEndMs &&
		entry.FundingStartMs <= req.FundingStartMs && entry.FundingEndMs >= req.FundingEndMs {
		return entry
	}
	return nil
}

func (c *driftRunMarketCache) put(coin, interval string, entry *driftCachedSeries) {
	if c == nil || entry == nil {
		return
	}
	c.entries[coin+"|"+interval] = entry
}

type driftAcquisitionDoc struct {
	Source        string                      `json:"source"`
	Provenance    map[string]any              `json:"provenance"`
	Symbol        string                      `json:"symbol"`
	HalfSpreadBps float64                     `json:"half_spread_bps"`
	Costs         map[string]any              `json:"costs"`
	Requests      int                         `json:"requests"`
	Weight        int                         `json:"weight"`
	Files         map[string]driftPlanFileRef `json:"files"`
}

func stageDriftMarket(
	ctx context.Context,
	root *os.Root,
	stratRelDir string,
	req driftPlanMarketRequest,
	frozenMatch *driftPlanFrozenMatch,
	frozenStatus string,
	frozenDetail string,
	marketSource string,
	budget *driftVenueBudget,
	cache *driftRunMarketCache,
	now time.Time,
) error {
	useFrozen := false
	switch marketSource {
	case "frozen":
		if frozenMatch == nil {
			code := frozenStatus
			if code == "" {
				code = "frozen_inputs_unavailable"
			}
			return &driftVenueError{Code: code, Detail: frozenDetail}
		}
		useFrozen = true
	case "auto", "":
		if frozenMatch != nil {
			useFrozen = true
		}
	case "venue":
		useFrozen = false
	default:
		return &driftVenueError{Code: "market_source_invalid", Detail: fmt.Sprintf("unknown market_source %q", marketSource)}
	}

	if useFrozen {
		return stageFrozenMarketFiles(root, stratRelDir, frozenMatch)
	}

	// Reuse staged series from an earlier strategy in this same run when covering.
	if cached := cache.lookup(req.Coin, req.Interval, req); cached != nil {
		return writeStagedSeries(root, stratRelDir, cached, 0, 0)
	}

	if budget == nil {
		return &driftVenueError{
			Code:   "no_enforced_weight_policy",
			Detail: "no enforced venue weight policy is available; configure backtest_drift.frozen_inputs_dir with a covering frozen manifest",
		}
	}

	acquired, err := budget.acquireMarket(ctx, driftVenueAcquireRequest{
		Coin:           req.Coin,
		Interval:       req.Interval,
		CandleStartMs:  req.CandleStartMs,
		CandleEndMs:    req.CandleEndMs,
		FundingStartMs: req.FundingStartMs,
		FundingEndMs:   req.FundingEndMs,
	})
	if err != nil {
		return err
	}

	candlesBytes, err := encodeCandlesCSVGz(acquired.Candles)
	if err != nil {
		return fmt.Errorf("encode staged candles: %w", err)
	}
	fundingBytes, err := encodeFundingCSVGz(acquired.Funding)
	if err != nil {
		return fmt.Errorf("encode staged funding: %w", err)
	}
	metaSum := sha256.Sum256(acquired.MetaJSON)
	candlesSum := sha256.Sum256(candlesBytes)
	fundingSum := sha256.Sum256(fundingBytes)

	costsMap := map[string]any{
		"taker_fee_pct":             map[string]any{"value": acquired.Costs.TakerFeePct.Value, "source": acquired.Costs.TakerFeePct.Source},
		"maker_fee_pct":             map[string]any{"value": acquired.Costs.MakerFeePct.Value, "source": acquired.Costs.MakerFeePct.Source},
		"slippage_pct":              map[string]any{"value": acquired.Costs.SlippagePct.Value, "source": acquired.Costs.SlippagePct.Source},
		"min_order_notional_usd":    map[string]any{"value": acquired.Costs.MinOrderNotionalUSD.Value, "source": acquired.Costs.MinOrderNotionalUSD.Source},
		"min_order_notional_margin": map[string]any{"value": acquired.Costs.MinOrderNotionalMargin.Value, "source": acquired.Costs.MinOrderNotionalMargin.Source},
		"half_spread_bps":           map[string]any{"value": acquired.Costs.HalfSpreadBps.Value, "source": acquired.Costs.HalfSpreadBps.Source},
	}

	series := &driftCachedSeries{
		Source: "venue",
		Provenance: map[string]any{
			"source":         "hyperliquid_venue_budgeted",
			"acquired_at":    now.UTC().Format(time.RFC3339),
			"requests":       acquired.Requests,
			"weight":         acquired.Weight,
			"candle_start":   time.UnixMilli(req.CandleStartMs).UTC().Format(time.RFC3339),
			"candle_end":     time.UnixMilli(req.CandleEndMs).UTC().Format(time.RFC3339),
			"funding_start":  time.UnixMilli(req.FundingStartMs).UTC().Format(time.RFC3339),
			"funding_end":    time.UnixMilli(req.FundingEndMs).UTC().Format(time.RFC3339),
		},
		Symbol:         req.Coin + "/USDC:USDC",
		HalfSpreadBps:  acquired.Costs.HalfSpreadBps.Value,
		Costs:          costsMap,
		CandleStartMs:  req.CandleStartMs,
		CandleEndMs:    req.CandleEndMs,
		FundingStartMs: req.FundingStartMs,
		FundingEndMs:   req.FundingEndMs,
		MetaBytes:      acquired.MetaJSON,
		MetaSHA256:     hex.EncodeToString(metaSum[:]),
		CandlesBytes:   candlesBytes,
		CandlesSHA256:  hex.EncodeToString(candlesSum[:]),
		FundingBytes:   fundingBytes,
		FundingSHA256:  hex.EncodeToString(fundingSum[:]),
		MetaName:       "venue_meta.json",
		CandlesName:    fmt.Sprintf("%s_%s_candles.csv.gz", req.Coin, req.Interval),
		FundingName:    fmt.Sprintf("%s_funding.csv.gz", req.Coin),
	}
	if err := writeStagedSeries(root, stratRelDir, series, acquired.Requests, acquired.Weight); err != nil {
		return err
	}
	cache.put(req.Coin, req.Interval, series)
	return nil
}

func stageFrozenMarketFiles(root *os.Root, stratRelDir string, fm *driftPlanFrozenMatch) error {
	if fm == nil || fm.ManifestDir == "" {
		return &driftVenueError{Code: "frozen_inputs_unavailable", Detail: "missing frozen manifest directory"}
	}
	srcRoot, err := os.OpenRoot(fm.ManifestDir)
	if err != nil {
		return &driftVenueError{Code: "frozen_inputs_unavailable", Detail: fmt.Sprintf("open frozen manifest dir: %v", err)}
	}
	defer srcRoot.Close()

	stagedDir := filepath.Join(stratRelDir, "market", "staged")
	if err := root.MkdirAll(stagedDir, 0o700); err != nil {
		return err
	}

	filesOut := make(map[string]driftPlanFileRef, 3)
	for _, key := range []string{"meta", "candles", "funding"} {
		ref, ok := fm.Files[key]
		if !ok || ref.Path == "" || ref.SHA256 == "" {
			return &driftVenueError{Code: "market_input_integrity", Detail: fmt.Sprintf("frozen manifest missing %s file reference", key)}
		}
		data, err := srcRoot.ReadFile(ref.Path)
		if err != nil {
			return &driftVenueError{Code: "market_input_integrity", Detail: fmt.Sprintf("read frozen %s: %v", key, err)}
		}
		sum := sha256.Sum256(data)
		actual := hex.EncodeToString(sum[:])
		if actual != ref.SHA256 {
			return &driftVenueError{Code: "market_input_integrity", Detail: fmt.Sprintf("frozen %s sha256 mismatch", key)}
		}
		base := filepath.Base(ref.Path)
		if err := writeDriftBytesAtomic(root, filepath.Join(stagedDir, base), data); err != nil {
			return err
		}
		filesOut[key] = driftPlanFileRef{Path: base, SHA256: actual}
	}

	acq := driftAcquisitionDoc{
		Source:        "frozen",
		Provenance:    fm.Provenance,
		Symbol:        fm.Symbol,
		HalfSpreadBps: fm.HalfSpreadBps,
		Costs:         fm.Costs,
		Requests:      0,
		Weight:        0,
		Files:         filesOut,
	}
	data, err := json.MarshalIndent(acq, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeDriftBytesAtomic(root, filepath.Join(stratRelDir, "market", "acquisition.json"), data)
}

func writeStagedSeries(root *os.Root, stratRelDir string, s *driftCachedSeries, requests, weight int) error {
	stagedDir := filepath.Join(stratRelDir, "market", "staged")
	if err := root.MkdirAll(stagedDir, 0o700); err != nil {
		return err
	}
	if err := writeDriftBytesAtomic(root, filepath.Join(stagedDir, s.MetaName), s.MetaBytes); err != nil {
		return err
	}
	if err := writeDriftBytesAtomic(root, filepath.Join(stagedDir, s.CandlesName), s.CandlesBytes); err != nil {
		return err
	}
	if err := writeDriftBytesAtomic(root, filepath.Join(stagedDir, s.FundingName), s.FundingBytes); err != nil {
		return err
	}
	acq := driftAcquisitionDoc{
		Source:        s.Source,
		Provenance:    s.Provenance,
		Symbol:        s.Symbol,
		HalfSpreadBps: s.HalfSpreadBps,
		Costs:         s.Costs,
		Requests:      requests,
		Weight:        weight,
		Files: map[string]driftPlanFileRef{
			"meta":    {Path: s.MetaName, SHA256: s.MetaSHA256},
			"candles": {Path: s.CandlesName, SHA256: s.CandlesSHA256},
			"funding": {Path: s.FundingName, SHA256: s.FundingSHA256},
		},
	}
	data, err := json.MarshalIndent(acq, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeDriftBytesAtomic(root, filepath.Join(stratRelDir, "market", "acquisition.json"), data)
}

func encodeCandlesCSVGz(candles []hlCandleRaw) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Unix(0, 0).UTC()
	w := csv.NewWriter(gz)
	if err := w.Write([]string{"timestamp", "open", "high", "low", "close", "volume"}); err != nil {
		_ = gz.Close()
		return nil, err
	}
	for _, c := range candles {
		row := []string{
			strconv.FormatInt(c.OpenMs, 10),
			strconv.FormatFloat(c.Open, 'g', -1, 64),
			strconv.FormatFloat(c.High, 'g', -1, 64),
			strconv.FormatFloat(c.Low, 'g', -1, 64),
			strconv.FormatFloat(c.Close, 'g', -1, 64),
			strconv.FormatFloat(c.Volume, 'g', -1, 64),
		}
		if err := w.Write(row); err != nil {
			_ = gz.Close()
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = gz.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeFundingCSVGz(recs []feedFundingRecord) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Unix(0, 0).UTC()
	w := csv.NewWriter(gz)
	if err := w.Write([]string{"timestamp", "rate"}); err != nil {
		_ = gz.Close()
		return nil, err
	}
	for _, r := range recs {
		row := []string{
			strconv.FormatInt(r.TimeMs, 10),
			strconv.FormatFloat(r.Rate, 'g', -1, 64),
		}
		if err := w.Write(row); err != nil {
			_ = gz.Close()
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = gz.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func isDriftVenueError(err error) (*driftVenueError, bool) {
	var ve *driftVenueError
	if errors.As(err, &ve) {
		return ve, true
	}
	return nil, false
}
