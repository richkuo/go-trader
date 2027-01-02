package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	improvementAllowlistSchema = "tune_live_improvement_allowlist/v1"
	improvementMetaTimeout     = 300 * time.Second
	improvementMetaStdoutLimit = 4 << 20
	improvementMetaStderrLimit = 64 << 10
)

type improvementTunable struct {
	Surface       string          `json:"surface"`
	Param         string          `json:"param"`
	Type          string          `json:"type"`
	Incumbent     json.RawMessage `json:"incumbent,omitempty"`
	Member        *bool           `json:"member,omitempty"`
	Choices       json.RawMessage `json:"choices,omitempty"`
	ResearchRange json.RawMessage `json:"research_range,omitempty"`
	MinExclusive  *float64        `json:"min_exclusive,omitempty"`
}

type improvementDimensionSupport struct {
	Supported bool                 `json:"supported"`
	Status    string               `json:"status"`
	Reason    string               `json:"reason"`
	Tunables  []improvementTunable `json:"tunables"`
}

type improvementAllowlistStrategy struct {
	OK         bool                                   `json:"ok"`
	Error      string                                 `json:"error,omitempty"`
	Dimensions map[string]improvementDimensionSupport `json:"dimensions"`
}

type improvementAllowlist struct {
	Schema         string                                  `json:"schema"`
	ConfigSHA256   string                                  `json:"config_sha256"`
	ScoringWindows map[string][]*string                    `json:"scoring_windows"`
	Stage2Windows  []string                                `json:"stage2_windows"`
	EvidenceCutoff string                                  `json:"evidence_cutoff"`
	MaxValues      int                                     `json:"max_values"`
	MaxCandidates  int                                     `json:"max_candidates"`
	Strategies     map[string]improvementAllowlistStrategy `json:"strategies"`
	Error          string                                  `json:"error,omitempty"`
}

type improvementMetaFunc func(ctx context.Context, configPath, digest string, ids []string) (*improvementAllowlist, error)

var (
	improvementMetaMu    sync.Mutex
	improvementMetaCache = map[string]improvementAllowlistStrategy{}
	improvementMetaHead  = map[string]improvementAllowlist{}
)

func cloneImprovementStrategy(s improvementAllowlistStrategy) improvementAllowlistStrategy {
	raw, err := json.Marshal(s)
	if err != nil {
		return s
	}
	var out improvementAllowlistStrategy
	if json.Unmarshal(raw, &out) != nil {
		return s
	}
	return out
}

func runImprovementAllowlistScript(ctx context.Context, configPath string, ids []string) (*improvementAllowlist, error) {
	lease := admitPythonTool(pythonToolImprovementMetadata)
	if err := lease.refusal(pythonToolImprovementMetadata); err != nil {
		return nil, err
	}
	args := []string{"--improvement-allowlist", "--config", configPath}
	for _, id := range ids {
		args = append(args, "--strategy-id", id)
	}
	stdout, stderr, runErr := spawnPythonProcessWithEnvLimited(lease.context(ctx), tradeFeedbackMetaScript, args, nil, improvementMetaTimeout, nil,
		pythonOutputLimits{Stdout: improvementMetaStdoutLimit, Stderr: improvementMetaStderrLimit})
	var out improvementAllowlist
	parseErr := json.Unmarshal(stdout, &out)
	var overflow *pythonOutputOverflowError
	switch {
	case errors.As(runErr, &overflow):
		return nil, runErr
	case parseErr == nil && out.Error != "":
		return nil, errors.New(out.Error)
	case runErr != nil:
		return nil, fmt.Errorf("%v (stderr: %s)", runErr, firstLine(stderr))
	case parseErr != nil:
		return nil, fmt.Errorf("unreadable allow-list output: %v", parseErr)
	case out.Schema != improvementAllowlistSchema:
		return nil, fmt.Errorf("allow-list schema %q is not %s", out.Schema, improvementAllowlistSchema)
	}
	return &out, nil
}

func improvementCutoffTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("the worker published an unreadable evidence cutoff %q", s)
	}
	return t.UTC(), nil
}

func (ss *StatusServer) loadImprovementAllowlist(ctx context.Context, digest string, ids []string) (*improvementAllowlist, error) {
	run := runImprovementAllowlistScript
	if ss.improvementMeta != nil {
		run = func(ctx context.Context, path string, ids []string) (*improvementAllowlist, error) {
			return ss.improvementMeta(ctx, path, digest, ids)
		}
	}
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	improvementMetaMu.Lock()
	head, haveHead := improvementMetaHead[digest]
	var missing []string
	have := map[string]improvementAllowlistStrategy{}
	for _, id := range sorted {
		s, ok := improvementMetaCache[digest+"\x00"+id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		have[id] = cloneImprovementStrategy(s)
	}
	improvementMetaMu.Unlock()
	if !haveHead || len(missing) > 0 {
		got, err := run(ctx, ss.configPath, missing)
		if err != nil {
			return nil, err
		}
		if got.ConfigSHA256 != digest {
			return nil, fmt.Errorf("the config changed while the tuning metadata was read (worker read %s, expected %s)", shortDigest(got.ConfigSHA256), shortDigest(digest))
		}
		if _, err := improvementCutoffTime(got.EvidenceCutoff); err != nil {
			return nil, err
		}
		improvementMetaMu.Lock()
		h := *got
		h.Strategies = nil
		for k := range improvementMetaHead {
			if k != digest {
				delete(improvementMetaHead, k)
			}
		}
		for k := range improvementMetaCache {
			if !strings.HasPrefix(k, digest+"\x00") {
				delete(improvementMetaCache, k)
			}
		}
		improvementMetaHead[digest] = h
		for _, id := range missing {
			s, ok := got.Strategies[id]
			if !ok {
				s = improvementAllowlistStrategy{OK: false, Error: "the worker returned no metadata for this strategy"}
			}
			if s.OK {
				improvementMetaCache[digest+"\x00"+id] = cloneImprovementStrategy(s)
			}
		}
		head = h
		improvementMetaMu.Unlock()
		out := head
		out.Strategies = map[string]improvementAllowlistStrategy{}
		for _, id := range sorted {
			if s, ok := got.Strategies[id]; ok {
				out.Strategies[id] = cloneImprovementStrategy(s)
				continue
			}
			if s, ok := have[id]; ok {
				out.Strategies[id] = s
			}
		}
		return &out, nil
	}
	out := head
	out.Strategies = have
	return &out, nil
}

func improvementSupportedTunables(s improvementAllowlistStrategy) ([]improvementTunable, []string) {
	var out []improvementTunable
	var reasons []string
	for _, dim := range []string{tuningDimensionOpen, tuningDimensionExit, tuningDimensionGate} {
		d, ok := s.Dimensions[dim]
		switch {
		case !ok:
			reasons = append(reasons, dim+": metadata absent")
		case !d.Supported:
			reasons = append(reasons, dim+": "+strings.TrimSpace(d.Status+" "+d.Reason))
		default:
			out = append(out, d.Tunables...)
		}
	}
	return out, reasons
}
