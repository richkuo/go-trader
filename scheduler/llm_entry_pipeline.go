package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"trading-scheduler/strategyengine"
)

const (
	llmEntryAnalysisEffort    = "low"
	llmEntryAnalysisMaxTokens = 16000
)

var llmEntryAnalysisJudgeSchema = json.RawMessage(`{"type":"object","properties":{"verdict":{"type":"string","enum":["bullish","bearish","mixed"]},"rationale":{"type":"string"}},"required":["verdict","rationale"],"additionalProperties":false}`)

type llmEntryJob struct {
	StrategyID      string          `json:"strategy_id"`
	Symbol          string          `json:"symbol"`
	Platform        string          `json:"platform"`
	Type            string          `json:"type"`
	Side            string          `json:"side"`
	EntryPrice      json.Number     `json:"entry_price"`
	Leverage        json.Number     `json:"leverage"`
	EntryATR        json.Number     `json:"entry_atr"`
	Timeframe       string          `json:"timeframe"`
	Regime          string          `json:"regime"`
	IsLive          bool            `json:"is_live"`
	Indicators      json.RawMessage `json:"indicators"`
	Model           string          `json:"model"`
	MaxDebateRounds int             `json:"max_debate_rounds"`
	WordCap         int             `json:"word_cap"`
}

type llmEntryMarket struct {
	Candles any
	Funding any
}

func (j llmEntryJob) summary() (string, error) {
	mode := "paper"
	if j.IsLive {
		mode = "live"
	}
	leverage, regime := "", ""
	if j.Leverage != "" {
		v, err := j.Leverage.Float64()
		if err != nil {
			return "", fmt.Errorf("leverage: %w", err)
		}
		if v != 0 {
			leverage = " at " + strconv.FormatFloat(v, 'g', 6, 64) + "x leverage"
		}
	}
	if j.Regime != "" {
		regime = ", market regime '" + j.Regime + "'"
	}
	return fmt.Sprintf("Strategy %s just opened a %s position on %s (%s, %s, %s) at %s%s, timeframe %s%s.",
		j.StrategyID, j.Side, j.Symbol, j.Platform, j.Type, mode, strategyengine.SpacedPythonJSON(j.EntryPrice), leverage, j.Timeframe, regime), nil
}

func (j llmEntryJob) technicalData(candles any) (string, error) {
	var indicators, atr any = strategyengine.OrderedObject{}, nil
	if len(j.Indicators) > 0 {
		decoded, err := strategyengine.DecodeOrderedJSON(j.Indicators)
		if err != nil {
			return "", fmt.Errorf("indicators: %w", err)
		}
		if decoded != nil {
			indicators = decoded
		}
	}
	if j.EntryATR != "" {
		atr = j.EntryATR
	}
	return strategyengine.SpacedPythonJSON(strategyengine.OrderedObject{{Name: "indicators", Value: indicators}, {Name: "entry_atr", Value: atr}, {Name: "ohlcv_summary", Value: candles}}), nil
}

func capModelWords(text string, limit int) string {
	words := strategyengine.PythonFields(text)
	if len(words) <= limit {
		return strings.Join(words, " ")
	}
	return strings.Join(words[:limit], " ") + " …"
}

func runEntryPipeline(job llmEntryJob, market llmEntryMarket, ask func(system, user string, schema json.RawMessage) (string, error)) (*LLMEntryAnalysisResult, error) {
	entry, err := job.summary()
	if err != nil {
		return nil, err
	}
	technical, err := job.technicalData(market.Candles)
	if err != nil {
		return nil, err
	}
	style := fmt.Sprintf("Write for a smart 18-year-old with no trading background: plain language, "+
		"no jargon, no indicator names without a one-word gloss. "+
		"Keep it to %d words or fewer; the digest cuts everything after word %d.", job.WordCap, job.WordCap)
	note := func(system, user string) (string, error) {
		text, err := ask(system+style, entry+"\n"+user, nil)
		return capModelWords(text, job.WordCap), err
	}

	notes := map[string]string{}
	if notes["technical"], err = note("You are the technical analyst on a trading desk. ",
		"Technical data (the strategy's own entry indicators plus recent price stats; null means unavailable):\n"+technical+
			"\nGive your read on this entry's price/momentum picture."); err != nil {
		return nil, err
	}
	if market.Funding != nil {
		if notes["derivatives"], err = note("You are the derivatives analyst on a trading desk. ",
			"Funding-rate data (positive = longs pay shorts):\n"+strategyengine.SpacedPythonJSON(market.Funding)+
				"\nGive your read on what positioning/funding implies for this entry."); err != nil {
			return nil, err
		}
	}
	var listed, transcript []string
	for _, name := range slices.Sorted(maps.Keys(notes)) {
		listed = append(listed, "- "+name+": "+notes[name])
	}
	analysts := "Analyst notes:\n" + strings.Join(listed, "\n")
	for range job.MaxDebateRounds {
		for _, side := range []struct{ name, system string }{
			{"bull", "You are the bull researcher: argue the strongest honest case FOR this entry. "},
			{"bear", "You are the bear researcher: argue the strongest honest case AGAINST this entry. "},
		} {
			text, err := note(side.system, analysts+"\nDebate so far:\n"+cmp.Or(strings.Join(transcript, "\n"), "(none yet)"))
			if err != nil {
				return nil, err
			}
			transcript = append(transcript, side.name+": "+text)
		}
	}
	judged, err := ask("You are the risk manager issuing the desk's final read on an already-open "+
		"position. This is commentary only — the trade stands regardless. "+
		"Give a verdict (bullish, bearish or mixed) and the rationale for it. "+style,
		entry+"\n"+analysts+"\nDebate:\n"+cmp.Or(strings.Join(transcript, "\n"), "(debate skipped)"), llmEntryAnalysisJudgeSchema)
	if err != nil {
		return nil, err
	}
	verdict, rationale, err := parseEntryJudge(judged)
	if err != nil {
		return nil, err
	}
	return &LLMEntryAnalysisResult{Verdict: verdict, Rationale: capModelWords(rationale, job.WordCap), PerAnalyst: notes, Model: job.Model}, nil
}

func parseEntryJudge(text string) (verdict, rationale string, err error) {
	decoded, err := decodeHLReply([]byte(text))
	if err != nil {
		return "", "", errors.New("judge output is not valid JSON")
	}
	fields, _ := decoded.(map[string]any)
	first, hasVerdict := fields["verdict"]
	second, hasRationale := fields["rationale"]
	if len(fields) != 2 || !hasVerdict || !hasRationale {
		return "", "", errors.New("judge output does not match the verdict schema")
	}
	if verdict, _ = first.(string); !llmEntryAnalysisVerdicts[verdict] {
		return "", "", fmt.Errorf("judge verdict %s is not one of bullish, bearish, mixed", modelCallExcerpt(string(strategyengine.PythonJSON(first))))
	}
	if rationale, _ = second.(string); strategyengine.PythonStrip(rationale) == "" {
		return "", "", errors.New("judge rationale is empty")
	}
	return verdict, rationale, nil
}

var entryReviewReplyFault = func() {}

func runGoEntryAnalysis(ctx context.Context, job llmEntryAnalysisJob) (res *LLMEntryAnalysisResult, err error) {
	var usage LLMEntryAnalysisUsage
	defer func() {
		if caught := recover(); caught != nil {
			res, err = nil, fmt.Errorf("panic: %v", caught)
		}
		if err != nil {
			err = &llmEntryAnalysisFailure{err: err, usage: &usage}
		}
	}()
	var in llmEntryJob
	if err := json.Unmarshal(job.Input, &in); err != nil {
		return nil, fmt.Errorf("read input: %w", err)
	}
	client, err := newAnthropicClient()
	if err != nil {
		return nil, err
	}
	market := readEntryMarket(ctx, job)
	res, err = runEntryPipeline(in, market, func(system, user string, schema json.RawMessage) (string, error) {
		reply, err := client.send(ctx, anthropicRequest{Model: in.Model, Effort: llmEntryAnalysisEffort, System: system, User: user, Schema: schema, MaxTokens: llmEntryAnalysisMaxTokens})
		addModelCallUsage(&usage, reply.Usage)
		entryReviewReplyFault()
		return reply.Text, err
	})
	if err != nil {
		return nil, err
	}
	if strings.Contains(res.Rationale, client.key) {
		return nil, errModelCallKeyEcho
	}
	res.Usage = &usage
	return res, nil
}
