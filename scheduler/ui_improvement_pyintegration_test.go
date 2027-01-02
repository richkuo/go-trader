//go:build pyintegration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var siaRealCutoff = time.Date(2025, 6, 10, 0, 0, 0, 0, time.UTC)

func siaRealStrategy() StrategyConfig {
	return StrategyConfig{ID: "hl-sma-btc", Type: "perps", Platform: "hyperliquid", Symbol: "BTC", Timeframe: "1d",
		Args: []string{"sma_crossover", "BTC/USDT", "1d", "--mode=paper"}}
}

func siaWriteRealConfig(t *testing.T, path string, extra map[string]interface{}) {
	t.Helper()
	sc := map[string]interface{}{
		"id": "hl-sma-btc", "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []string{"sma_crossover", "BTC/USDT", "1d", "--mode=paper"}, "capital": 1000, "leverage": 2,
		"max_drawdown_pct": 40, "interval_seconds": 3600,
		"open_strategy":      map[string]interface{}{"name": "sma_crossover", "params": map[string]interface{}{"fast_period": 3, "slow_period": 8}},
		"close_strategy":     map[string]interface{}{"name": "tiered_tp_atr", "params": map[string]interface{}{"use_defaults": true}},
		"stop_loss_atr_mult": 2.0, "allowed_regimes": []string{"trending_up", "ranging"},
	}
	root := map[string]interface{}{"config_version": 17, "discord": map[string]interface{}{"enabled": false, "channels": map[string]interface{}{}},
		"regime": map[string]interface{}{"enabled": true, "period": 14, "adx_threshold": 20}, "strategies": []interface{}{sc}}
	for k, v := range extra {
		root[k] = v
	}
	raw, _ := json.MarshalIndent(root, "", "  ")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newSIARealEnv(t *testing.T) *siaEnv {
	t.Helper()
	root := tfaRepoRoot(t)
	e := newSIAEnv(t)
	t.Chdir(root)
	e.real = true
	e.cfgs = []StrategyConfig{siaRealStrategy()}
	e.cutoff = siaRealCutoff
	siaWriteRealConfig(t, e.configPath, nil)
	return e
}

func (e *siaEnv) seedRealEligible(n int) {
	for i := 0; i < n; i++ {
		e.seedPosition("hl-sma-btc", fmt.Sprintf("real-p%d", i), time.Date(2025, 3, 1+i*3, 0, 0, 0, 0, time.UTC), -1)
	}
}

func TestStrategyImprovementRealAllowlist(t *testing.T) {
	e := newSIARealEnv(t)
	e.start()
	digest := siaFileSHA(t, e.configPath)
	got, err := e.ss.loadImprovementAllowlist(context.Background(), digest, []string{"hl-sma-btc"})
	if err != nil {
		t.Fatal(err)
	}
	if got.EvidenceCutoff != "2025-06-10T00:00:00Z" || got.ConfigSHA256 != digest {
		t.Fatalf("cutoff %s digest %s", got.EvidenceCutoff, got.ConfigSHA256)
	}
	dims := got.Strategies["hl-sma-btc"].Dimensions
	if !dims["open"].Supported || !dims["exit"].Supported || !dims["gate"].Supported {
		t.Fatalf("dimensions = %+v", dims)
	}
	tun, _ := improvementSupportedTunables(got.Strategies["hl-sma-btc"])
	seen := map[string]bool{}
	for _, x := range tun {
		seen[x.Surface+"."+x.Param] = true
	}
	for _, want := range []string{"open.fast_period", "stop.stop_loss_atr_mult", "exit.tp_tiers.0.atr_multiple", "regime.trending_down"} {
		if !seen[want] {
			t.Errorf("missing tunable %s in %v", want, seen)
		}
	}
	siaWriteRealConfig(t, e.configPath, map[string]interface{}{"strategies": []interface{}{map[string]interface{}{
		"id": "hl-sma-btc", "type": "perps", "platform": "hyperliquid", "script": "shared_scripts/check_hyperliquid.py",
		"args": []string{"sma_crossover", "BTC/USDT", "1d", "--mode=paper"}, "capital": 1000, "leverage": 2, "max_drawdown_pct": 40,
		"open_strategy": map[string]interface{}{"name": "sma_crossover", "params": map[string]interface{}{"fast_period": 3, "slow_period": 8}}}}})
	next := siaFileSHA(t, e.configPath)
	edited, err := e.ss.loadImprovementAllowlist(context.Background(), next, []string{"hl-sma-btc"})
	if err != nil {
		t.Fatal(err)
	}
	if edited.ConfigSHA256 != next || edited.Strategies["hl-sma-btc"].Dimensions["exit"].Supported {
		t.Fatalf("an edited config was answered from the cache: %+v", edited.Strategies["hl-sma-btc"].Dimensions["exit"])
	}
	if _, err := e.ss.loadImprovementAllowlist(context.Background(), digest, []string{"hl-sma-btc", "nope"}); err == nil {
		t.Fatal("a stale digest was accepted")
	}
	out, err := exec.Command(".venv/bin/python3", "shared_scripts/strategy_tuner_schema.py", "--type", "perps", "--strategy", "sma_crossover",
		"--research-support", "--config", e.configPath, "--strategy-id", "hl-sma-btc").Output()
	if err != nil {
		t.Fatal(err)
	}
	var research map[string]json.RawMessage
	if err := json.Unmarshal(out, &research); err != nil || len(research) != 5 || research["research"] == nil {
		t.Fatalf("research-support output changed: %s", out)
	}
}

func siaRealBundle(t *testing.T, e *siaEnv) []byte {
	t.Helper()
	b, rerr := e.ss.buildImprovementBundle(context.Background(), defaultPaperPartition, e.ss.currentImprovementSettings(), time.Time{})
	if rerr != nil {
		t.Fatalf("build: %s", rerr.Msg)
	}
	if len(b.eligible) != 1 {
		t.Fatalf("eligible %v (%+v)", b.eligible, b.bundle.Exclusions)
	}
	return b.bundleJSON
}

func siaRealResult(loss, key string, change string, extra string) string {
	return `{"summary":"exits leak","confidence":"medium","proposals":[{"strategy_id":"hl-sma-btc","loss_source":"` + loss +
		`","change":` + change + `,"evidence":["` + key + `"],"rationale":"tighter"}` + extra + `]}`
}

func TestStrategyImprovementRealValidatorRefusals(t *testing.T) {
	e := newSIARealEnv(t)
	e.seedRealEligible(6)
	e.start()
	bundle := siaRealBundle(t, e)
	var b improvementBundle
	if err := json.Unmarshal(bundle, &b); err != nil {
		t.Fatal(err)
	}
	loss, key := b.Strategies[0].LossSource, b.Strategies[0].Evidence[0].Key
	digest := siaFileSHA(t, e.configPath)
	validate := runImprovementValidator(e.configPath, digest)
	run := func(result string) (improvementValidation, string, error) {
		wrapped, _ := json.Marshal(result)
		out, outcome, err := validate(context.Background(), bundle, wrapped, time.Minute)
		var v improvementValidation
		if err == nil {
			if jerr := json.Unmarshal(out, &v); jerr != nil {
				t.Fatal(jerr)
			}
		}
		return v, outcome, err
	}
	okChange := `{"surface":"open","param":"fast_period","values":[4,5]}`
	v, outcome, err := run(siaRealResult(loss, key, okChange, ""))
	if err != nil || outcome != "ok" || len(v.Overrides) != 1 {
		t.Fatalf("valid result = %s %v %+v", outcome, err, v)
	}
	if _, err := improvementSpecFor(&v, e.cfgs); err != nil {
		t.Fatalf("the scheduler contract refused the normalized override: %v", err)
	}
	for _, gate := range []string{`{"surface":"regime","param":"trending_down","values":["add"]}`, `{"surface":"stop","param":"stop_loss_atr_mult","values":[1.5,2.5]}`,
		`{"surface":"exit","param":"tp_tiers.0.atr_multiple","values":[1.0,2.0]}`} {
		if v, outcome, err := run(siaRealResult(loss, key, gate, "")); err != nil || outcome != "ok" {
			t.Fatalf("%s = %s %v %+v", gate, outcome, err, v.Reasons)
		}
	}
	refused := map[string]string{
		"unknown strategy":     strings.Replace(siaRealResult(loss, key, okChange, ""), `"strategy_id":"hl-sma-btc"`, `"strategy_id":"nope"`, 1),
		"repeated strategy":    siaRealResult(loss, key, okChange, `,{"strategy_id":"hl-sma-btc","loss_source":"`+loss+`","change":`+okChange+`,"evidence":["`+key+`"],"rationale":"x"}`),
		"wrong loss source":    siaRealResult(map[bool]string{true: "fees", false: "funding"}[loss != "fees"], key, okChange, ""),
		"unknown evidence":     siaRealResult(loss, "ek_0000000000000000", okChange, ""),
		"unsupported field":    siaRealResult(loss, key, `{"surface":"open","param":"nope","values":[4]}`, ""),
		"invalid value":        siaRealResult(loss, key, `{"surface":"open","param":"fast_period","values":[9]}`, ""),
		"bad type":             siaRealResult(loss, key, `{"surface":"open","param":"fast_period","values":["four"]}`, ""),
		"incumbent only":       siaRealResult(loss, key, `{"surface":"open","param":"fast_period","values":[3]}`, ""),
		"over-limit values":    siaRealResult(loss, key, `{"surface":"stop","param":"stop_loss_atr_mult","values":[1,1.1,1.2,1.3,1.4,1.5,1.6,1.7,1.8,1.9,2.1,2.2,2.3,2.4,2.5,2.6,2.7]}`, ""),
		"wrong regime choice":  siaRealResult(loss, key, `{"surface":"regime","param":"trending_up","values":["add"]}`, ""),
		"duplicate keys":       `{"summary":"a","summary":"b","confidence":"low","proposals":[]}`,
		"non-finite number":    siaRealResult(loss, key, `{"surface":"stop","param":"stop_loss_atr_mult","values":[NaN]}`, ""),
		"over-limit payload":   `{"summary":"` + strings.Repeat("x", 300000) + `","confidence":"low","proposals":[]}`,
		"unknown nested field": siaRealResult(loss, key, `{"surface":"open","param":"fast_period","values":[4],"extra":1}`, ""),
	}
	for name, result := range refused {
		v, outcome, err := run(result)
		if err != nil || outcome != "invalid" || len(v.Reasons) == 0 || len(v.Overrides) != 0 {
			t.Errorf("%s = %s %v reasons=%v overrides=%v", name, outcome, err, v.Reasons, v.Overrides)
		}
	}
	mixed := siaRealResult(loss, key, okChange, "")
	mixed = strings.Replace(mixed, `]}`, `,{"strategy_id":"nope","loss_source":"fees","change":`+okChange+`,"evidence":["`+key+`"],"rationale":"x"}]}`, 1)
	if v, outcome, _ := run(mixed); outcome != "invalid" || len(v.Overrides) != 0 {
		t.Fatalf("a mixed result kept overrides: %s %+v", outcome, v)
	}
	stale := runImprovementValidator(e.configPath, strings.Repeat("0", 64))
	wrapped, _ := json.Marshal(siaRealResult(loss, key, okChange, ""))
	if _, _, err := stale(context.Background(), bundle, wrapped, time.Minute); err == nil || !strings.Contains(err.Error(), "config changed") {
		t.Fatalf("a changed config was validated: %v", err)
	}
}

func TestStrategyImprovementRealEndToEnd(t *testing.T) {
	logs := captureTFALog(t)
	t.Setenv(tradeFeedbackAPIKeyEnv, tfaAPISecret)
	stub := newTFAAPIStub(t)
	e := newSIARealEnv(t)
	e.seedRealEligible(6)
	e.start()
	bundle := siaRealBundle(t, e)
	var b improvementBundle
	if err := json.Unmarshal(bundle, &b); err != nil {
		t.Fatal(err)
	}
	result := siaRealResult(b.Strategies[0].LossSource, b.Strategies[0].Evidence[0].Key, `{"surface":"open","param":"fast_period","values":[4,5]}`, "")
	stub.set("ok", result)
	cfgBefore := siaFileSHA(t, e.configPath)
	id := siaRequestID(t, e.submit())
	req := e.waitStatus(id, improvementRanked, improvementRankingFailed, improvementTuningFailed, improvementInvalid, improvementFailed)
	if got := strings.Join(siaKinds(t, e.store.primary(), id), ","); got != "accepted,ok,tuning_requested,tuning_started,ranked,suggestion" {
		t.Fatalf("event order = %s (outcome %+v)", got, req.Outcome)
	}
	if len(stub.calls()) != 1 || e.runner.callCount() != 1 || len(e.tuning.list()) != 1 {
		t.Fatalf("provider calls %d runs %d", len(stub.calls()), e.runner.callCount())
	}
	if siaFileSHA(t, e.configPath) != cfgBefore {
		t.Fatal("the analysis changed the config")
	}
	call := stub.calls()[0]
	body, _ := json.Marshal(call.Body)
	if call.APIKey != tfaAPISecret || strings.Contains(string(body), tfaAPISecret) {
		t.Fatal("the key went into the request body")
	}
	t.Run("EnginesAgree", func(t *testing.T) { paidImprovementEnginesAgree(t, e, stub, req, result) })
	rows, err := e.store.primary().db.Query(`SELECT payload_json || error || usage_json || bundle_json FROM strategy_improvement_events`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, tfaAPISecret) || strings.Contains(text, siaToken) {
			t.Fatal("a secret reached the audit")
		}
	}
	rows.Close()
	if strings.Contains(logs.String(), tfaAPISecret) {
		t.Fatal("a secret reached the log")
	}
	root, _, _ := resolveTuningPaths(e.configPath)
	runID := req.latest().Started.RunID
	var spec tuningRunSpec
	if err := readTuningJSON(filepath.Join(root, runID, tuningRunSpecFile), &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Origin == nil || spec.Origin.RequestID != id || spec.ExpectedConfigSHA256 != cfgBefore || spec.EvidenceBefore != "2025-06-10T00:00:00Z" {
		t.Fatalf("run spec binding = %+v", spec)
	}
}

func TestStrategyImprovementRealWorkerBinding(t *testing.T) {
	e := newSIARealEnv(t)
	digest := siaFileSHA(t, e.configPath)
	runDir := t.TempDir()
	job := func(expected, before string) tuningRunJob {
		return tuningRunJob{ID: "x", RunDir: runDir, ConfigPath: e.configPath, CacheDBPath: filepath.Join(t.TempDir(), "c.sqlite3"),
			Spec: tuningRunSpec{SchemaVersion: 1, StrategyIDs: []string{"hl-sma-btc"},
				Overrides:            map[string]tuningStrategyOverrides{"hl-sma-btc": {Params: map[string][]json.RawMessage{"fast_period": {json.RawMessage("4")}}, Freeze: []string{"slow_period"}}},
				Origin:               &tuningRunOrigin{Kind: improvementOriginKind, Partition: "paper", RequestID: "sia-x", Attempt: 1, SpecSHA256: "s"},
				ExpectedConfigSHA256: expected, EvidenceBefore: before}}
	}
	write := func(j tuningRunJob) {
		if err := writeTuningJSON(filepath.Join(runDir, tuningRunOverridesFile), j.Spec.Overrides); err != nil {
			t.Fatal(err)
		}
	}
	drift := job(strings.Repeat("0", 64), "2025-06-10T00:00:00Z")
	write(drift)
	if err := runTuningProcess(context.Background(), drift); err == nil || !strings.Contains(err.Error(), "config changed") {
		t.Fatalf("config drift while queued = %v", err)
	}
	late := job(digest, "2025-07-01T00:00:00Z")
	write(late)
	if err := runTuningProcess(context.Background(), late); err == nil || !strings.Contains(err.Error(), "evidence cutoff") {
		t.Fatalf("evidence overlapping the scoring window = %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, tuningRunResultsFile)); err == nil {
		t.Fatal("a refused worker wrote results")
	}
}
