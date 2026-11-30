package main

import (
	"strings"
	"testing"
	"time"
)

func certMismatchConfig() *Config {
	return &Config{
		Regime: &RegimeConfig{Enabled: true, Windows: RegimeWindowsMap{
			"slow": {Period: 50},
		}},
		Strategies: []StrategyConfig{{
			ID:                      "s",
			Args:                    []string{"sma", "BTC", "1h"},
			RegimeDirectionalWindow: "slow",
			RegimeDirectionalPolicy: &RegimeDirectionalPolicy{TrendRegime: map[string]RegimeDirectionalEntry{
				"trending_up": {Direction: DirectionLong},
			}},
		}},
	}
}

func installCertEntry(t *testing.T, window *RegimeWindowSpec) {
	t.Helper()
	prev := getDirectionalCertStore()
	t.Cleanup(func() { setDirectionalCertStore(prev) })
	set := &DirectionalCertSet{Entries: []DirectionalCertEntry{{
		Asset: "BTC", Timeframe: "1h", Classifier: "adx",
		States: map[string]string{"trending_up": DirectionLong},
		Window: window,
	}}}
	set.buildIndex()
	setDirectionalCertStore(set)
}

func TestDirectionalCertOtherWindowIsNamedAndExactOrLegacyStayQuiet(t *testing.T) {
	const (
		baseSummary = "[#1085] s: regime_directional_policy CERTIFIED for (BTC,1h,adx) — directional selection ACTIVE"
		baseInspect = "certified — directional selection ACTIVE"
		recorded    = `{"classifier":"adx","period":14,"adx_threshold":20}`
		configured  = `{"classifier":"adx","period":50,"adx_threshold":20}`
	)
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	cfg := certMismatchConfig()
	sc := cfg.Strategies[0]

	installCertEntry(t, &RegimeWindowSpec{Classifier: "adx", Period: 14, ADXThreshold: 20})
	if strategyDirectionalCertStatus(sc, cfg.Regime, now) != CertActive {
		t.Fatal("a different period window must stay certified")
	}
	summary := strings.Join(directionalCertStartupSummary(cfg), "\n")
	status, cell := directionalCertInspectStatus(sc, cfg)
	js := directionInspectJSON(sc, cfg, nil)
	cert := js["regime_directional_certification"].(map[string]interface{})
	for _, text := range []string{summary, status, cert["status"].(string)} {
		if !strings.Contains(text, recorded) || !strings.Contains(text, configured) {
			t.Fatalf("status %q does not name both windows", text)
		}
	}
	if !strings.Contains(summary, "CERTIFIED") || !strings.Contains(summary, "directional selection ACTIVE") {
		t.Fatalf("summary dropped the active certification: %s", summary)
	}
	if !strings.HasPrefix(status, baseInspect) || cell != "(BTC,1h,adx)" {
		t.Fatalf("inspect = %q %q", status, cell)
	}

	installCertEntry(t, &RegimeWindowSpec{Classifier: "adx", Period: 50, ADXThreshold: 20})
	summary = strings.Join(directionalCertStartupSummary(cfg), "\n")
	status, _ = directionalCertInspectStatus(sc, cfg)
	js = directionInspectJSON(sc, cfg, nil)
	cert = js["regime_directional_certification"].(map[string]interface{})
	if summary != baseSummary || status != baseInspect || cert["status"] != baseInspect {
		t.Fatalf("exact window added a note: summary %q status %q json %q", summary, status, cert["status"])
	}

	installCertEntry(t, nil)
	summary = strings.Join(directionalCertStartupSummary(cfg), "\n")
	status, _ = directionalCertInspectStatus(sc, cfg)
	js = directionInspectJSON(sc, cfg, nil)
	cert = js["regime_directional_certification"].(map[string]interface{})
	if summary != baseSummary || status != baseInspect || cert["status"] != baseInspect {
		t.Fatalf("legacy entry changed the status: summary %q status %q json %q", summary, status, cert["status"])
	}
}
