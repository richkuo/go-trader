package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	improvementScript             = "shared_scripts/llm_strategy_improvement.py"
	improvementProvider           = tradeFeedbackProviderAPI
	improvementOriginKind         = "improvement_analysis"
	improvementPayloadLimit       = 768 << 10
	improvementInterruptedMessage = "the scheduler stopped before this analysis had a provider outcome; no provider call was made on restart"
)

type improvementAPIAdapter struct {
	ss *StatusServer
}

func (a *improvementAPIAdapter) Available() (bool, string) {
	s := a.ss.currentImprovementSettings()
	if reason := strategyImprovementUnavailableReason(s); reason != "" {
		return false, reason
	}
	return true, fmt.Sprintf("model %s, effort %s", s.APIModel, s.APIEffort)
}

func (a *improvementAPIAdapter) Prepare(req tradeFeedbackAnalysisSubmit, build *tradeFeedbackBundleBuild) (tradeFeedbackAdmission, *tradeReviewError) {
	return tradeFeedbackAdmission{}, reviewErr(http.StatusConflict, "the improvement provider is not a trade mark provider")
}

func (a *improvementAPIAdapter) Run(ctx context.Context, job *tradeFeedbackAnalysisJob) (tradeFeedbackProviderOutput, error) {
	budget := tradeFeedbackAPIProviderBudget(job.Deadline)
	if budget <= 0 {
		return tradeFeedbackProviderOutput{}, fmt.Errorf("no time left before the analysis deadline; the API was not called")
	}
	args := []string{"--model", job.Admission.Model, "--effort", job.Admission.Effort,
		"--timeout-s", strconv.FormatFloat(budget.Seconds(), 'f', 3, 64)}
	if tradeFeedbackAPIURLOverride != "" {
		args = append(args, "--api-url", tradeFeedbackAPIURLOverride)
	}
	stdout, stderr, runErr := spawnPythonProcessWithEnvLimited(ctx, improvementScript, args, job.Bundle, budget, nil,
		pythonOutputLimits{Stdout: tradeFeedbackAPIStdoutLimit, Stderr: tradeFeedbackAPIStderrLimit})
	var resp struct {
		Error         string          `json:"error"`
		ResultText    *string         `json:"result_text"`
		ModelReported string          `json:"model_reported"`
		Usage         json.RawMessage `json:"usage"`
	}
	parseErr := json.Unmarshal(stdout, &resp)
	var overflow *pythonOutputOverflowError
	switch {
	case errors.As(runErr, &overflow):
		return tradeFeedbackProviderOutput{}, runErr
	case parseErr == nil && resp.Error != "":
		return tradeFeedbackProviderOutput{Usage: tradeFeedbackAPIBilledUsage(resp.Usage)}, errors.New(resp.Error)
	case runErr != nil:
		return tradeFeedbackProviderOutput{}, fmt.Errorf("%v (stderr: %s)", runErr, firstLine(stderr))
	case parseErr != nil:
		return tradeFeedbackProviderOutput{}, fmt.Errorf("unreadable provider output: %v", parseErr)
	case resp.ResultText == nil:
		return tradeFeedbackProviderOutput{}, fmt.Errorf("the provider output has no result_text")
	}
	verification := "the service reported no model id"
	if reported := strings.TrimSpace(resp.ModelReported); reported != "" {
		verification = "service reported " + truncateUTF8(tradeFeedbackRedact(reported, a.ss.statusToken), tradeFeedbackAPIModelLabelLimit)
	}
	out := tradeFeedbackProviderOutput{Result: json.RawMessage(*resp.ResultText), Model: job.Admission.Model, ModelVerification: verification}
	if len(resp.Usage) > 0 && json.Valid(resp.Usage) && strings.TrimSpace(string(resp.Usage)) != "null" {
		out.Usage = resp.Usage
	}
	return out, nil
}

type improvementValidatorFactory func(configPath, configSHA256 string) tradeFeedbackValidator

func runImprovementValidator(configPath, configSHA256 string) tradeFeedbackValidator {
	return func(ctx context.Context, bundle []byte, result json.RawMessage, timeout time.Duration) ([]byte, string, error) {
		if timeout <= 0 {
			return nil, "", fmt.Errorf("no time left before the analysis deadline")
		}
		stdin, err := json.Marshal(struct {
			Bundle json.RawMessage `json:"bundle"`
			Result json.RawMessage `json:"result"`
		}{bundle, result})
		if err != nil {
			return nil, "", fmt.Errorf("encode validator input: %w", err)
		}
		stdout, stderr, runErr := spawnPythonProcessWithEnvLimited(ctx, improvementScript,
			[]string{"--validate-only", "--config", configPath, "--expected-config-sha256", configSHA256}, stdin, timeout, nil,
			pythonOutputLimits{Stdout: tradeFeedbackValidatorStdoutCap, Stderr: tradeFeedbackValidatorStderrCap})
		var resp struct {
			Error   string `json:"error"`
			Outcome string `json:"outcome"`
		}
		parseErr := json.Unmarshal(stdout, &resp)
		var overflow *pythonOutputOverflowError
		switch {
		case errors.As(runErr, &overflow):
			return nil, "", runErr
		case runErr != nil && parseErr == nil && resp.Error != "":
			return nil, "", fmt.Errorf("%s", resp.Error)
		case runErr != nil:
			return nil, "", fmt.Errorf("%v (stderr: %s)", runErr, firstLine(stderr))
		case parseErr != nil:
			return nil, "", fmt.Errorf("unreadable validator output: %v", parseErr)
		case resp.Outcome != tradeFeedbackAnalysisOK && resp.Outcome != tradeFeedbackAnalysisInvalid:
			return nil, "", fmt.Errorf("validator returned outcome %q", resp.Outcome)
		}
		return []byte(strings.TrimSpace(string(stdout))), resp.Outcome, nil
	}
}

type improvementProposal struct {
	Index      int             `json:"index"`
	StrategyID string          `json:"strategy_id"`
	LossSource string          `json:"loss_source"`
	Surface    string          `json:"surface"`
	Param      string          `json:"param"`
	Values     json.RawMessage `json:"values"`
	Dimension  string          `json:"dimension"`
	Candidates int             `json:"candidates"`
	Incumbent  json.RawMessage `json:"incumbent"`
	Evidence   []string        `json:"evidence"`
	Rationale  string          `json:"rationale"`
}

type improvementValidation struct {
	Outcome      string                     `json:"outcome"`
	Reasons      []string                   `json:"reasons"`
	Schema       string                     `json:"schema,omitempty"`
	ConfigSHA256 string                     `json:"config_sha256,omitempty"`
	Summary      string                     `json:"summary,omitempty"`
	Confidence   string                     `json:"confidence,omitempty"`
	Proposals    []improvementProposal      `json:"proposals"`
	Overrides    map[string]json.RawMessage `json:"overrides"`
}

type improvementOutcomePayload struct {
	ResultText string                 `json:"result_text,omitempty"`
	Validation *improvementValidation `json:"validation,omitempty"`
	Spec       *tuningRunSpec         `json:"spec,omitempty"`
}

type improvementAcceptedPayload struct {
	Eligible   []string               `json:"eligible"`
	Exclusions []improvementExclusion `json:"exclusions"`
}

func improvementSpecDigest(spec tuningRunSpec) (string, error) {
	spec.Origin = nil
	spec.ExpectedConfigSHA256 = ""
	spec.EvidenceBefore = ""
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	canon, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

func improvementSpecFor(v *improvementValidation, roster []StrategyConfig) (*tuningRunSpec, error) {
	if v == nil || len(v.Overrides) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(v.Overrides))
	for id := range v.Overrides {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	spec, err := validateTuningStartRequest(tuningStartRequest{StrategyIDs: ids, Overrides: v.Overrides}, roster)
	if err != nil {
		return nil, err
	}
	return &spec, nil
}

func boundedImprovementPayload(p improvementOutcomePayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if len(raw) > improvementPayloadLimit {
		p.ResultText = truncateUTF8(p.ResultText, 4096)
		raw, err = json.Marshal(p)
		if err != nil {
			return "", err
		}
		if len(raw) > improvementPayloadLimit {
			return "", fmt.Errorf("the validated result is larger than %d bytes", improvementPayloadLimit)
		}
	}
	return string(raw), nil
}

func (svc *strategyImprovementService) outcomeWriter(p RiskPartition, accepted improvementEvent) func(*tradeFeedbackAnalysisJob, tradeFeedbackAnalysisTerminal) error {
	return func(job *tradeFeedbackAnalysisJob, term tradeFeedbackAnalysisTerminal) error {
		ev := improvementEvent{Partition: p.String(), RequestID: accepted.RequestID, Kind: term.Status, Provider: accepted.Provider,
			Model: term.Model, ModelVerification: term.ModelVerification, Effort: accepted.Effort, Error: term.Error,
			UsageJSON: term.UsageJSON, CreatedAt: term.CreatedAt}
		if ev.Model == "" {
			ev.Model = accepted.Model
		}
		payload := improvementOutcomePayload{ResultText: term.ResultJSON}
		if term.ValidationJSON != "" {
			var v improvementValidation
			if err := json.Unmarshal([]byte(term.ValidationJSON), &v); err != nil {
				ev.Kind = improvementFailed
				ev.Error = "unreadable validation output: " + err.Error()
			} else {
				payload.Validation = &v
			}
		}
		if ev.Kind == improvementOK && payload.Validation != nil {
			spec, err := improvementSpecFor(payload.Validation, svc.ss.tuningStrategySnapshot())
			switch {
			case err != nil:
				ev.Kind = improvementInvalid
				ev.Error = truncateUTF8("the scheduler tuning contract refused the normalized proposals: "+err.Error(), tradeFeedbackAnalysisErrorLimit)
				payload.Validation.Outcome = improvementInvalid
				payload.Validation.Reasons = append(payload.Validation.Reasons, ev.Error)
				payload.Validation.Overrides = nil
			case spec != nil:
				digest, err := improvementSpecDigest(*spec)
				if err != nil {
					return err
				}
				payload.Spec = spec
				ev.SpecSHA256 = digest
			}
		}
		raw, err := boundedImprovementPayload(payload)
		if err != nil {
			ev.Kind = improvementFailed
			ev.Error = err.Error()
			ev.SpecSHA256 = ""
			raw, _ = boundedImprovementPayload(improvementOutcomePayload{})
		}
		ev.PayloadJSON = raw
		if _, err := job.db.AppendImprovementEvent(&ev, nil); err != nil {
			svc.setUnresolved(p, accepted.RequestID, err.Error())
			return err
		}
		svc.clearUnresolved(p, accepted.RequestID)
		if ev.Kind == improvementOK && ev.SpecSHA256 != "" {
			svc.notify(improvementNotice{partition: p, requestID: accepted.RequestID})
		}
		return nil
	}
}

func decodeImprovementOutcome(ev *improvementEvent) (improvementOutcomePayload, error) {
	var p improvementOutcomePayload
	if ev == nil || ev.PayloadJSON == "" {
		return p, nil
	}
	err := json.Unmarshal([]byte(ev.PayloadJSON), &p)
	return p, err
}
