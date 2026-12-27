package main

import (
	"sync"
	"time"
)

const (
	engineSpanComplete   = "complete"
	engineSpanOverflow   = "change_overflow"
	engineSpanMaxChanges = 256
)

var settingsJournalEngineTables = []settingsJournalTableSpec{
	{
		name: "settings_journal_engine_spans",
		ddl: `CREATE TABLE IF NOT EXISTS settings_journal_engine_spans (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    owner_key TEXT NOT NULL,
    run_id TEXT NOT NULL,
    boundary_seq INTEGER NOT NULL,
    span_seq INTEGER NOT NULL,
    chain_start_seq INTEGER NOT NULL,
    partition TEXT NOT NULL,
    covered_from TEXT NOT NULL,
    covered_to TEXT NOT NULL,
    evaluations INTEGER NOT NULL,
    engine_from TEXT NOT NULL,
    engine_to TEXT NOT NULL,
    change_count INTEGER NOT NULL,
    changes_total INTEGER NOT NULL,
    changes TEXT NOT NULL,
    status TEXT NOT NULL,
    boundary_digest TEXT NOT NULL,
    previous_boundary_digest TEXT NOT NULL,
    record_digest TEXT NOT NULL,
    UNIQUE(owner_key, run_id, boundary_seq)
)`,
		key: []string{"owner_key", "run_id", "boundary_seq"},
		columns: []string{"owner_key", "run_id", "boundary_seq", "span_seq", "chain_start_seq", "partition", "covered_from", "covered_to",
			"evaluations", "engine_from", "engine_to", "change_count", "changes_total", "changes", "status", "boundary_digest",
			"previous_boundary_digest", "record_digest"},
	},
}

type engineChange struct {
	At     string `json:"at"`
	Engine string `json:"engine"`
}

type engineSpanAcc struct {
	from        time.Time
	engineFrom  string
	engine      string
	evaluations int64
	changes     []engineChange
	overflow    bool
}

type settingsJournalEngineSpan struct {
	SpanSeq     int64
	CoveredFrom time.Time
	EngineFrom  string
	EngineTo    string
	Evaluations int64
	Changes     []engineChange
	Overflow    bool
}

type engineObserver struct {
	mu      sync.Mutex
	started time.Time
	spans   map[string]*engineSpanAcc
	spanSeq map[string]int64
}

func newEngineObserver(started time.Time) *engineObserver {
	return &engineObserver{started: started, spans: make(map[string]*engineSpanAcc), spanSeq: make(map[string]int64)}
}

func engineHistoryApplies(platform, strategyType string) bool {
	return platform == "hyperliquid" && (strategyType == "perps" || strategyType == "manual")
}

func (o *engineObserver) accLocked(id string) *engineSpanAcc {
	acc := o.spans[id]
	if acc == nil {
		acc = &engineSpanAcc{from: o.started}
		o.spans[id] = acc
	}
	return acc
}

func (o *engineObserver) note(id, engine string, at time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	acc := o.accLocked(id)
	acc.evaluations++
	if acc.engine == engine {
		return
	}
	acc.engine = engine
	if len(acc.changes) >= engineSpanMaxChanges {
		acc.overflow = true
		return
	}
	acc.changes = append(acc.changes, engineChange{At: formatTime(at), Engine: engine})
}

func (o *engineObserver) freeze(id string, at time.Time) *settingsJournalEngineSpan {
	o.mu.Lock()
	defer o.mu.Unlock()
	acc := o.accLocked(id)
	o.spanSeq[id]++
	span := &settingsJournalEngineSpan{SpanSeq: o.spanSeq[id], CoveredFrom: acc.from, EngineFrom: acc.engineFrom, EngineTo: acc.engine,
		Evaluations: acc.evaluations, Changes: acc.changes, Overflow: acc.overflow}
	o.spans[id] = &engineSpanAcc{from: at, engineFrom: acc.engine, engine: acc.engine}
	return span
}

func (j *settingsJournal) noteEngineDecision(id string, result *HyperliquidResult) {
	if !j.active() || result == nil || result.Degraded != "" || result.StrategyEngine == "" {
		return
	}
	j.engines.note(id, result.StrategyEngine, settingsJournalNow())
}

type settingsJournalEngineTail struct {
	spanSeq      int64
	input        int64
	boundarySeq  int64
	chainStart   int64
	changesTotal int64
	digest       string
	overflow     bool
}

func (w *settingsJournalWorker) engineRow(o *settingsJournalOwnerState, h *settingsJournalHeld, prev settingsJournalEngineTail, seq int64, at, boundaryDigest string) (settingsJournalRow, settingsJournalEngineTail) {
	e := h.engine
	tail := settingsJournalEngineTail{spanSeq: prev.spanSeq + e.SpanSeq - prev.input, input: h.engineLast, boundarySeq: seq, chainStart: seq, digest: boundaryDigest, overflow: e.Overflow}
	previous := ""
	if !e.Overflow && !prev.overflow && prev.spanSeq > 0 && e.SpanSeq == prev.input+1 && seq == prev.boundarySeq+1 {
		tail.chainStart, tail.changesTotal, previous = prev.chainStart, prev.changesTotal, prev.digest
	}
	tail.changesTotal += int64(len(e.Changes))
	status := engineSpanComplete
	if e.Overflow {
		status = engineSpanOverflow
	}
	changes := "[]"
	if len(e.Changes) > 0 {
		changes = settingsJournalJSON(e.Changes)
	}
	return newSettingsJournalRow("settings_journal_engine_spans", map[string]interface{}{
		"owner_key": o.ownerKey, "run_id": w.j.runID, "boundary_seq": seq, "span_seq": tail.spanSeq, "chain_start_seq": tail.chainStart,
		"partition": o.ref.Partition, "covered_from": formatTime(e.CoveredFrom), "covered_to": at, "evaluations": e.Evaluations,
		"engine_from": e.EngineFrom, "engine_to": e.EngineTo, "change_count": len(e.Changes), "changes_total": tail.changesTotal,
		"changes": changes, "status": status, "boundary_digest": boundaryDigest, "previous_boundary_digest": previous,
	}), tail
}
