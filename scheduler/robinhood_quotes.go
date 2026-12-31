package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const rhQuoteReads = 4

type rhCoinPrice struct {
	done  chan struct{}
	price float64
	proof mark
	err   error
}

type rhQuotes struct {
	opened chan struct{}
	err    error
	marks  map[string]*rhCoinPrice
	cancel context.CancelFunc
}

func startRHQuotes(session *rhSession, due []StrategyConfig, marked ...string) *rhQuotes {
	live := false
	marks := map[string]*rhCoinPrice{}
	for _, coin := range marked {
		marks[coin] = &rhCoinPrice{done: make(chan struct{})}
	}
	for _, sc := range due {
		if robinhoodCandleCheckStrategy(sc) {
			live = live || robinhoodIsLive(sc.Args)
			marks[robinhoodSymbol(sc.Args)] = &rhCoinPrice{done: make(chan struct{})}
		}
	}
	if len(marks) == 0 || !live && session.current() == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(shutdownReadOnlyCtx, rhReadBudget)
	q := &rhQuotes{opened: make(chan struct{}), marks: marks, cancel: cancel}
	go q.read(ctx, session, live)
	return q
}

func (q *rhQuotes) read(ctx context.Context, session *rhSession, live bool) {
	defer q.cancel()
	reader, err := q.open(ctx, session, live)
	q.err = err
	close(q.opened)
	var rows []map[string]any
	if err == nil {
		err = session.client.paused()
	}
	if err == nil {
		rows, err = reader.pairRows(ctx)
	}
	free := make(chan struct{}, rhQuoteReads)
	for coin, mark := range q.marks {
		if err != nil {
			mark.err = errors.New(session.redact(err.Error()))
			close(mark.done)
			continue
		}
		own := *reader
		go func() {
			free <- struct{}{}
			defer func() { <-free }()
			defer close(mark.done)
			if mark.price, mark.proof, mark.err = own.markPrice(ctx, rows, coin); mark.err != nil {
				mark.err = errors.New(session.redact(mark.err.Error()))
			}
		}()
	}
	for _, mark := range q.marks {
		<-mark.done
	}
}

func (q *rhQuotes) open(ctx context.Context, session *rhSession, live bool) (*rhReader, error) {
	token := session.current()
	if !live {
		if token == nil {
			return nil, errors.New("no Robinhood session is open")
		}
		return &rhReader{session: session, client: session.client, token: *token, renewed: true}, nil
	}
	return newRHReader(ctx, session)
}

func (r *rhReader) markPrice(ctx context.Context, rows []map[string]any, coin string) (float64, mark, error) {
	if err := r.client.paused(); err != nil {
		return 0, mark{}, err
	}
	pairID, _, err := rhPairFor(rows, coin)
	if err != nil {
		return 0, mark{}, err
	}
	body, err := r.quote(ctx, pairID)
	if err != nil {
		return 0, mark{}, err
	}
	price, ok := parseRHFloat(body["mark_price"])
	if !ok || price <= 0 {
		return 0, mark{}, errors.New("crypto quote: mark_price is not a finite positive number")
	}
	return price, rhQuoteMark(body, pairID, coin, price, time.Now().UTC()), nil
}

func rhQuoteMark(body map[string]any, pairID, coin string, price float64, now time.Time) mark {
	m := mark{Price: price, Source: "robinhood quote", ReceivedAt: now}
	id, symbol := strings.TrimSpace(rhText(body, "id")), strings.ToUpper(strings.TrimSpace(rhText(body, "symbol")))
	if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(rhText(body, "updated_at"))); err == nil {
		m.AsOf = at.UTC()
	}
	switch {
	case id != pairID:
		m.Reason = fmt.Sprintf("the quote names the pair id %q, and %q was requested", id, pairID)
	case symbol != strings.ToUpper(coin)+"USD":
		m.Reason = fmt.Sprintf("the quote names the pair %q, and %sUSD was requested", symbol, coin)
	default:
		m.Reason = markTimeProblem(m.AsOf, now)
	}
	return m
}

func (q *rhQuotes) riskMark(coin string) mark {
	if q == nil {
		return failedMark("robinhood quote", "no Robinhood session is open")
	}
	read := q.marks[coin]
	if read == nil {
		return failedMark("robinhood quote", "the quote read of this cycle does not cover %s", coin)
	}
	<-read.done
	if read.err != nil {
		return failedMark("robinhood quote", "%v", read.err)
	}
	return read.proof
}

func (q *rhQuotes) session() error {
	if q == nil {
		return errors.New("no Robinhood session was opened for this check")
	}
	<-q.opened
	return q.err
}

func (q *rhQuotes) mark(coin string) (float64, error) {
	if q == nil {
		return 0, errors.New("no Robinhood quote was read")
	}
	mark := q.marks[coin]
	if mark == nil {
		return 0, fmt.Errorf("the quote read of this cycle does not cover %s", coin)
	}
	<-mark.done
	return mark.price, mark.err
}

func (q *rhQuotes) wait(coin string) {
	if q != nil {
		q.session()
		q.mark(coin)
	}
}

func (q *rhQuotes) stop() {
	if q != nil {
		q.cancel()
	}
}

func (q *rhQuotes) checkPrice(live bool, coin string, fallback float64) (float64, string) {
	price, err := q.mark(coin)
	if err == nil {
		return price, ""
	}
	if !live {
		return fallback, ""
	}
	return fallback, fmt.Sprintf("[robinhood] WARN: no mark price for %s (%v); this check uses the Yahoo price", coin, err)
}

func robinhoodLoggedOutArgs(args []string) []string {
	out := append([]string{}, args...)
	for i, arg := range out {
		switch {
		case strings.HasPrefix(arg, "--mode="):
			out[i] = "--mode=" + edgeGateModePaper
		case arg == "--mode" && i+1 < len(out):
			out[i+1] = edgeGateModePaper
		}
	}
	return out
}
