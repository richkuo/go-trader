package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"sync"
	"time"
)

const (
	diMomentumReachSchema             = "go-trader.di-momentum-reach"
	diMomentumReachArtifactVersion    = 1
	diMomentumReachMeasurementVersion = "di_momentum_reach.v1"
	diMomentumReachMaxBytes           = 4 << 20
	diMomentumReachMaxCells           = 512
	diMomentumReachMaxEntries         = 2048
	diMomentumReachLoadTimeout        = 5 * time.Second

	diMomentumReachAbsent  = "absent"
	diMomentumReachPending = "pending"
	diMomentumReachLoaded  = "loaded"
	diMomentumReachFailed  = "failed"

	diMomentumReachProvenanceVenue   = "venue"
	diMomentumReachProvenanceFixture = "fixture"
)

var diMomentumReachPinnedRules = map[string]string{
	"opening_gap_rule": "open_decides",
	"same_bar_rule":    "both_orders_else_ambiguous",
	"continuity_rule":  "fixed_interval_contiguous",
	"gap_rule":         "incomplete",
	"censoring_rule":   "incomplete_at_data_end",
	"percentile_rule":  "nearest_rank",
	"random_rule":      "sha256_rank_same_stratum_excluding_signals",
	"signal_rule":      "classified_after_other_contiguous_eligible_bar",
	"half_rule":        "anchor_half_forward_unbounded",
}

var diMomentumReachRates = [3][2]int64{{1, 2}, {1, 4}, {1, 10}}

type diMomentumReachSignalKey struct {
	CalcVersion  string  `json:"calc_version"`
	ClosureRule  string  `json:"closure_rule"`
	Period       int     `json:"period"`
	ADXThreshold float64 `json:"adx_threshold"`
	ATRPeriod    int     `json:"atr_period"`
	ATRMethod    string  `json:"atr_method"`
	Rows         int     `json:"rows"`
}

type diMomentumReachCellKey struct {
	Venue             string                   `json:"venue"`
	Network           string                   `json:"network"`
	InstrumentClass   string                   `json:"instrument_class"`
	Symbol            string                   `json:"symbol"`
	Timeframe         string                   `json:"timeframe"`
	Direction         string                   `json:"direction"`
	Signal            diMomentumReachSignalKey `json:"signal"`
	MeasurementSHA256 string                   `json:"measurement_sha256"`
}

type diMomentumReachEntry struct {
	D float64 `json:"d"`
	N int64   `json:"n"`
}

type diMomentumReachCounts struct {
	Selected    int64 `json:"selected"`
	Determinate int64 `json:"determinate"`
	Ambiguous   int64 `json:"ambiguous"`
	Incomplete  int64 `json:"incomplete"`
}

type diMomentumReachCell struct {
	Key    diMomentumReachCellKey `json:"key"`
	Sample struct {
		StartMs int64 `json:"start_ms"`
		SplitMs int64 `json:"split_ms"`
		EndMs   int64 `json:"end_ms"`
	} `json:"sample"`
	Counts struct {
		Full       diMomentumReachCounts `json:"full"`
		FirstHalf  diMomentumReachCounts `json:"first_half"`
		SecondHalf diMomentumReachCounts `json:"second_half"`
	} `json:"counts"`
	SupportedMaxATR float64                `json:"supported_max_atr"`
	Table           []diMomentumReachEntry `json:"table"`
}

type diMomentumReachMeasurement struct {
	Version          string     `json:"version"`
	BarrierATR       float64    `json:"barrier_atr"`
	PullbackATR      float64    `json:"pullback_atr"`
	HorizonBars      int        `json:"horizon_bars"`
	StratumMs        int64      `json:"stratum_ms"`
	MatchesPerSignal int        `json:"matches_per_signal"`
	Seed             string     `json:"seed"`
	MinDeterminate   int64      `json:"min_determinate"`
	MinCoveragePct   int64      `json:"min_coverage_pct"`
	RequireEachHalf  bool       `json:"require_each_half"`
	SupportedMaxATR  float64    `json:"supported_max_atr"`
	MaxTableEntries  int        `json:"max_table_entries"`
	ReachRates       [][2]int64 `json:"reach_rates"`
	OpeningGapRule   string     `json:"opening_gap_rule"`
	SameBarRule      string     `json:"same_bar_rule"`
	ContinuityRule   string     `json:"continuity_rule"`
	GapRule          string     `json:"gap_rule"`
	CensoringRule    string     `json:"censoring_rule"`
	PercentileRule   string     `json:"percentile_rule"`
	RandomRule       string     `json:"random_rule"`
	SignalRule       string     `json:"signal_rule"`
	HalfRule         string     `json:"half_rule"`
}

func (m diMomentumReachMeasurement) rules() map[string]string {
	return map[string]string{
		"opening_gap_rule": m.OpeningGapRule, "same_bar_rule": m.SameBarRule, "continuity_rule": m.ContinuityRule,
		"gap_rule": m.GapRule, "censoring_rule": m.CensoringRule, "percentile_rule": m.PercentileRule,
		"random_rule": m.RandomRule, "signal_rule": m.SignalRule, "half_rule": m.HalfRule,
	}
}

type diMomentumReachProvenance struct {
	Kind                 string `json:"kind"`
	Label                string `json:"label"`
	InputsManifestSHA256 string `json:"inputs_manifest_sha256"`
	ProtocolSHA256       string `json:"protocol_sha256"`
	Datasets             []struct {
		Key             string `json:"key"`
		Venue           string `json:"venue"`
		Network         string `json:"network"`
		InstrumentClass string `json:"instrument_class"`
		Symbol          string `json:"symbol"`
		Timeframe       string `json:"timeframe"`
		SHA256          string `json:"sha256"`
		Rows            int64  `json:"rows"`
		FirstOpenMs     int64  `json:"first_open_ms"`
		LastOpenMs      int64  `json:"last_open_ms"`
	} `json:"datasets"`
	SourceFiles []struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	} `json:"source_files"`
}

type diMomentumReachBody struct {
	PublishedAtMs     int64                     `json:"published_at_ms"`
	ExpiresAtMs       int64                     `json:"expires_at_ms"`
	Provenance        diMomentumReachProvenance `json:"provenance"`
	Measurement       json.RawMessage           `json:"measurement"`
	MeasurementSHA256 string                    `json:"measurement_sha256"`
	Cells             []diMomentumReachCell     `json:"cells"`
}

type diMomentumReachTable struct {
	SHA256            string
	PublishedAtMs     int64
	ExpiresAtMs       int64
	MeasurementSHA256 string
	ProvenanceKind    string
	HorizonBars       int
	PullbackATR       float64
	cells             map[diMomentumReachCellKey]*diMomentumReachCell
}

func (t *diMomentumReachTable) fresh(nowMs int64) bool {
	return t != nil && t.PublishedAtMs <= nowMs && nowMs < t.ExpiresAtMs
}

func (t *diMomentumReachTable) lookup(key diMomentumReachCellKey) (*diMomentumReachCell, bool) {
	if t == nil {
		return nil, false
	}
	c, ok := t.cells[key]
	return c, ok
}

func diMomentumSHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func diMomentumStrictDecode(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data after the JSON value")
	}
	return nil
}

func diMomentumFinitePositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

func diMomentumHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func parseDIMomentumReachArtifact(raw []byte, allowFixture bool) (*diMomentumReachTable, error) {
	if len(raw) > diMomentumReachMaxBytes {
		return nil, fmt.Errorf("oversized: the file is above %d bytes", diMomentumReachMaxBytes)
	}
	var top struct {
		Schema        string          `json:"schema"`
		Version       int             `json:"version"`
		ContentSHA256 string          `json:"content_sha256"`
		Body          json.RawMessage `json:"body"`
	}
	if err := diMomentumStrictDecode(raw, &top); err != nil {
		return nil, fmt.Errorf("malformed: %v", err)
	}
	if top.Schema != diMomentumReachSchema || top.Version != diMomentumReachArtifactVersion {
		return nil, fmt.Errorf("unsupported version: schema %q version %d", top.Schema, top.Version)
	}
	if !diMomentumHex64(top.ContentSHA256) || diMomentumSHA256Hex(top.Body) != top.ContentSHA256 {
		return nil, errors.New("content identity mismatch: content_sha256 does not match the body bytes")
	}
	var body diMomentumReachBody
	if err := diMomentumStrictDecode(top.Body, &body); err != nil {
		return nil, fmt.Errorf("malformed body: %v", err)
	}
	if body.PublishedAtMs <= 0 || body.ExpiresAtMs <= body.PublishedAtMs {
		return nil, fmt.Errorf("invalid dates: published_at_ms %d, expires_at_ms %d", body.PublishedAtMs, body.ExpiresAtMs)
	}
	switch body.Provenance.Kind {
	case diMomentumReachProvenanceVenue:
	case diMomentumReachProvenanceFixture:
		if !allowFixture {
			return nil, errors.New("provenance kind \"fixture\" is test evidence and never displays")
		}
	default:
		return nil, fmt.Errorf("provenance kind %q is not venue evidence", body.Provenance.Kind)
	}
	if !diMomentumHex64(body.MeasurementSHA256) || diMomentumSHA256Hex(body.Measurement) != body.MeasurementSHA256 {
		return nil, errors.New("measurement identity mismatch: measurement_sha256 does not match the measurement bytes")
	}
	var m diMomentumReachMeasurement
	if err := diMomentumStrictDecode(body.Measurement, &m); err != nil {
		return nil, fmt.Errorf("malformed measurement: %v", err)
	}
	if m.Version != diMomentumReachMeasurementVersion {
		return nil, fmt.Errorf("unsupported measurement version %q", m.Version)
	}
	names := make([]string, 0, len(diMomentumReachPinnedRules))
	for name := range diMomentumReachPinnedRules {
		names = append(names, name)
	}
	sort.Strings(names)
	got := m.rules()
	for _, name := range names {
		if got[name] != diMomentumReachPinnedRules[name] {
			return nil, fmt.Errorf("unsupported measurement %s %q", name, got[name])
		}
	}
	if len(m.ReachRates) != len(diMomentumReachRates) {
		return nil, errors.New("unsupported reach_rates")
	}
	for i, r := range m.ReachRates {
		if r != diMomentumReachRates[i] {
			return nil, errors.New("unsupported reach_rates")
		}
	}
	if !diMomentumFinitePositive(m.SupportedMaxATR) || !diMomentumFinitePositive(m.BarrierATR) || !diMomentumFinitePositive(m.PullbackATR) ||
		m.HorizonBars <= 0 || m.MaxTableEntries <= 0 || m.MaxTableEntries > diMomentumReachMaxEntries {
		return nil, errors.New("invalid measurement values")
	}
	if len(body.Cells) == 0 {
		return nil, errors.New("the artifact has no cells")
	}
	if len(body.Cells) > diMomentumReachMaxCells {
		return nil, fmt.Errorf("oversized: %d cells above %d", len(body.Cells), diMomentumReachMaxCells)
	}
	t := &diMomentumReachTable{
		SHA256: top.ContentSHA256, PublishedAtMs: body.PublishedAtMs, ExpiresAtMs: body.ExpiresAtMs,
		MeasurementSHA256: body.MeasurementSHA256, ProvenanceKind: body.Provenance.Kind,
		HorizonBars: m.HorizonBars, PullbackATR: m.PullbackATR,
		cells: make(map[diMomentumReachCellKey]*diMomentumReachCell, len(body.Cells)),
	}
	for i := range body.Cells {
		c := &body.Cells[i]
		if err := validateDIMomentumReachCell(c, m, body.MeasurementSHA256); err != nil {
			return nil, fmt.Errorf("cell %d: %v", i, err)
		}
		if _, dup := t.cells[c.Key]; dup {
			return nil, fmt.Errorf("cell %d: duplicate key %s|%s", i, candleIdentity{c.Key.Venue, c.Key.Network, c.Key.InstrumentClass, c.Key.Symbol, c.Key.Timeframe}, c.Key.Direction)
		}
		t.cells[c.Key] = c
	}
	return t, nil
}

func validateDIMomentumReachCell(c *diMomentumReachCell, m diMomentumReachMeasurement, measurementSHA string) error {
	k := c.Key
	if !(candleIdentity{Venue: k.Venue, Network: k.Network, InstrumentClass: k.InstrumentClass, Symbol: k.Symbol, Timeframe: k.Timeframe}).valid() {
		return errors.New("unknown key: the market identity is incomplete")
	}
	if k.Direction != "down" && k.Direction != "up" {
		return fmt.Errorf("unknown key: direction %q", k.Direction)
	}
	s := k.Signal
	if s.CalcVersion == "" || s.ClosureRule == "" || s.ATRMethod == "" || s.Period < diMomentumMinPeriod || s.ATRPeriod <= 0 || s.Rows <= 0 ||
		math.IsNaN(s.ADXThreshold) || math.IsInf(s.ADXThreshold, 0) || s.ADXThreshold < 0 || s.ADXThreshold > 100 {
		return errors.New("unknown key: the signal protocol is incomplete")
	}
	if k.MeasurementSHA256 != measurementSHA {
		return errors.New("unknown key: the cell names another measurement protocol")
	}
	full := c.Counts.Full
	for _, n := range []diMomentumReachCounts{full, c.Counts.FirstHalf, c.Counts.SecondHalf} {
		if n.Selected < 0 || n.Determinate < 0 || n.Ambiguous < 0 || n.Incomplete < 0 || n.Determinate+n.Ambiguous+n.Incomplete != n.Selected {
			return errors.New("invalid counts")
		}
	}
	if full.Determinate <= 0 || c.Counts.FirstHalf.Selected+c.Counts.SecondHalf.Selected != full.Selected ||
		c.Counts.FirstHalf.Determinate+c.Counts.SecondHalf.Determinate != full.Determinate {
		return errors.New("invalid counts")
	}
	if c.Sample.StartMs <= 0 || c.Sample.SplitMs <= c.Sample.StartMs || c.Sample.EndMs <= c.Sample.SplitMs {
		return errors.New("invalid dates: the sample range is not ordered")
	}
	if !diMomentumFinitePositive(c.SupportedMaxATR) || c.SupportedMaxATR != m.SupportedMaxATR {
		return errors.New("invalid supported_max_atr")
	}
	if len(c.Table) == 0 || len(c.Table) > m.MaxTableEntries {
		return fmt.Errorf("oversized or empty table: %d entries", len(c.Table))
	}
	for i, e := range c.Table {
		if !diMomentumFinitePositive(e.D) {
			return fmt.Errorf("non-finite or non-positive distance at entry %d", i)
		}
		if e.N < 0 || e.N > full.Determinate {
			return fmt.Errorf("count at entry %d is outside 0..%d", i, full.Determinate)
		}
		if i > 0 && (e.D <= c.Table[i-1].D || e.N > c.Table[i-1].N) {
			return fmt.Errorf("unordered table at entry %d", i)
		}
	}
	if c.Table[len(c.Table)-1].D != c.SupportedMaxATR {
		return errors.New("the table does not end at supported_max_atr")
	}
	return nil
}

func (c *diMomentumReachCell) levelFor(num, den int64) (diMomentumReachEntry, bool) {
	n := c.Counts.Full.Determinate
	var best diMomentumReachEntry
	found := false
	for _, e := range c.Table {
		if e.N > 0 && e.N*den >= num*n {
			best, found = e, true
		}
	}
	return best, found
}

func (c *diMomentumReachCell) shareAt(distanceATR float64) (int64, bool) {
	if len(c.Table) == 0 || !(distanceATR > 0) || distanceATR > c.Table[len(c.Table)-1].D {
		return 0, false
	}
	for _, e := range c.Table {
		if e.D >= distanceATR {
			return e.N, true
		}
	}
	return 0, false
}

func readDIMomentumReachArtifact(path string, allowFixture bool) (*diMomentumReachTable, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("unreadable: %v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("unreadable: %v", err)
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("unreadable: the path is not a regular file")
	}
	if st.Size() > diMomentumReachMaxBytes {
		return nil, fmt.Errorf("oversized: the file is above %d bytes", diMomentumReachMaxBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, diMomentumReachMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("unreadable: %v", err)
	}
	return parseDIMomentumReachArtifact(raw, allowFixture)
}

type diMomentumReachHolder struct {
	mu           sync.Mutex
	state        string
	table        *diMomentumReachTable
	reason       string
	allowFixture bool
	read         func(path string, allowFixture bool) (*diMomentumReachTable, error)
}

func newDIMomentumReachHolder() *diMomentumReachHolder {
	return &diMomentumReachHolder{state: diMomentumReachAbsent, read: readDIMomentumReachArtifact}
}

func (h *diMomentumReachHolder) snapshot() (string, *diMomentumReachTable) {
	if h == nil {
		return diMomentumReachAbsent, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state, h.table
}

func (h *diMomentumReachHolder) loaded() *diMomentumReachTable {
	state, t := h.snapshot()
	if state != diMomentumReachLoaded {
		return nil
	}
	return t
}

func (h *diMomentumReachHolder) start(path string, timeout time.Duration, logf func(format string, a ...any)) {
	h.mu.Lock()
	if h.state != diMomentumReachAbsent {
		h.mu.Unlock()
		return
	}
	h.state = diMomentumReachPending
	allow, read := h.allowFixture, h.read
	h.mu.Unlock()
	go func() {
		type result struct {
			t   *diMomentumReachTable
			err error
		}
		done := make(chan result, 1)
		go func() {
			t, err := read(path, allow)
			done <- result{t, err}
		}()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		var r result
		select {
		case r = <-done:
		case <-timer.C:
			r.err = fmt.Errorf("unreadable: the load did not finish within %s; a later result is discarded", timeout)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.err != nil {
			h.state, h.reason = diMomentumReachFailed, r.err.Error()
			logf("[di-momentum] WARN: reach artifact %s not loaded (%v); momentum warnings stay base-only until a restart with a valid file (trading unaffected)", path, r.err)
			return
		}
		h.state, h.table = diMomentumReachLoaded, r.t
		logf("[di-momentum] reach artifact loaded: content=%s cells=%d provenance=%s expires=%s (display only; trading unaffected)",
			r.t.SHA256[:12], len(r.t.cells), r.t.ProvenanceKind, time.UnixMilli(r.t.ExpiresAtMs).UTC().Format(time.RFC3339))
	}()
}
