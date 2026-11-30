package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tuningLaunchContractCase struct {
	Name      string          `json:"name"`
	OmitEntry bool            `json:"omit_entry"`
	Entry     json.RawMessage `json:"entry"`
	Go        struct {
		Accept    bool            `json:"accept"`
		Persisted json.RawMessage `json:"persisted"`
		Error     string          `json:"error"`
	} `json:"go"`
}

func loadTuningLaunchContract(t *testing.T) []tuningLaunchContractCase {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "backtest", "testdata", "tune_live_launch_contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Schema string                     `json:"schema"`
		Cases  []tuningLaunchContractCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Schema != "tune_live_launch_contract/v1" || len(doc.Cases) == 0 {
		t.Fatalf("launch contract schema=%q cases=%d", doc.Schema, len(doc.Cases))
	}
	return doc.Cases
}

func postTuningStart(ss *StatusServer, body string, header map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/tuning/runs", strings.NewReader(body))
	r.Host = "localhost"
	r.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	ss.handleAPITuningRuns(w, r)
	return w
}

func TestTuningLaunchContractMatchesWorkerFixture(t *testing.T) {
	for _, tc := range loadTuningLaunchContract(t) {
		tc := tc
		t.Run(tc.Name, func(t *testing.T) {
			configPath := writeTuningTestConfig(t, t.TempDir())
			mgr, err := newTuningRunManager(configPath, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ss := NewStatusServer(nil, nil, "", []StrategyConfig{{ID: "spot-a"}, {ID: "spot-b"}}, nil)
			ss.configPath = configPath
			ss.tuning = mgr
			body := `{"strategy_ids":["spot-a"]}`
			if !tc.OmitEntry {
				body = `{"strategy_ids":["spot-a"],"overrides":{"spot-a":` + string(tc.Entry) + `}}`
			}
			configBefore, _ := os.ReadFile(configPath)
			rr := postTuningStart(ss, body, nil)
			configAfter, _ := os.ReadFile(configPath)
			if string(configBefore) != string(configAfter) {
				t.Fatal("a research launch must never write the config")
			}
			if !tc.Go.Accept {
				if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), tc.Go.Error) {
					t.Fatalf("status=%d body=%s, want 400 containing %q", rr.Code, rr.Body.String(), tc.Go.Error)
				}
				if runs := mgr.list(); len(runs) != 0 {
					t.Fatalf("a refused launch persisted %d runs", len(runs))
				}
				return
			}
			if rr.Code != http.StatusAccepted {
				t.Fatalf("status=%d body=%s, want 202", rr.Code, rr.Body.String())
			}
			var rec tuningRunRecord
			if err := json.Unmarshal(rr.Body.Bytes(), &rec); err != nil {
				t.Fatal(err)
			}
			runDir := filepath.Join(mgr.rootDir, rec.ID)
			overridesRaw, err := os.ReadFile(filepath.Join(runDir, tuningRunOverridesFile))
			if tc.OmitEntry {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a launch with no override wrote an overrides file (err=%v)", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var persisted map[string]json.RawMessage
			if err := json.Unmarshal(overridesRaw, &persisted); err != nil {
				t.Fatal(err)
			}
			if !canonicalJSONEqual(persisted["spot-a"], tc.Go.Persisted) {
				t.Fatalf("persisted override = %s, want %s", persisted["spot-a"], tc.Go.Persisted)
			}
			detail, err := mgr.detail(rec.ID)
			if err != nil {
				t.Fatal(err)
			}
			specOverride, _ := json.Marshal(detail.Spec.Overrides["spot-a"])
			if !canonicalJSONEqual(specOverride, tc.Go.Persisted) {
				t.Fatalf("run spec override = %s, want %s", specOverride, tc.Go.Persisted)
			}
		})
	}
}

func TestTuningLaunchTradeFeedbackHeaderRefusesExitAndGate(t *testing.T) {
	for _, entry := range []string{`{"dimension":"exit"}`, `{"dimension":"gate","gate_grid":[["ranging"]]}`} {
		configPath := writeTuningTestConfig(t, t.TempDir())
		mgr, err := newTuningRunManager(configPath, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ss := NewStatusServer(nil, nil, "", []StrategyConfig{{ID: "spot-a"}}, nil)
		ss.configPath = configPath
		ss.tuning = mgr
		body := `{"strategy_ids":["spot-a"],"overrides":{"spot-a":` + entry + `}}`
		rr := postTuningStart(ss, body, map[string]string{tradeFeedbackResearchHeader: "req:0:" + strings.Repeat("a", 64)})
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "open-dimension entry research") {
			t.Fatalf("header launch of %s = %d %s, want 400 refusal", entry, rr.Code, rr.Body.String())
		}
		if runs := mgr.list(); len(runs) != 0 {
			t.Fatalf("a refused header launch persisted %d runs", len(runs))
		}
	}
}
