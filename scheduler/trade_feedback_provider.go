package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	paidAnalysisMaxTokens      = 32000
	paidAnalysisReadyArg       = "--check-ready"
	paidAnalysisNotCalled      = "the API was not called"
	paidAnalysisAnswerWithheld = "the model reply holds the API key in a form that could not be removed; the reply was dropped"
	paidAnalysisErrorWithheld  = "the error text was withheld: it holds the API key in a form that could not be removed"
	paidAnalysisLabelWithheld  = "the service reported a model id that was withheld"
)

//go:embed trade_feedback_prompts.json
var paidAnalysisPromptsJSON []byte

var paidAnalysisPrompts = sync.OnceValues(func() (prompts paidAnalysisPromptSet, err error) {
	dec := json.NewDecoder(bytes.NewReader(paidAnalysisPromptsJSON))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&prompts); err == nil && (prompts.TradeMarks == "" || prompts.Improvement == "") {
		err = errors.New("a prompt is missing")
	}
	return prompts, err
})

type paidAnalysisPromptSet struct {
	TradeMarks  string `json:"trade_marks"`
	Improvement string `json:"strategy_improvement"`
}

type paidAnalysisSpec struct {
	Tool        string
	Script      string
	CheckArgs   []string
	Prompt      func(paidAnalysisPromptSet) string
	StatusToken string
}

var (
	paidAnalysisReplyFault = func() {}
	paidAnalysisDigestRE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func paidAnalysisKeyReason() string {
	if strings.TrimSpace(os.Getenv(tradeFeedbackAPIKeyEnv)) == "" {
		return tradeFeedbackAPIKeyEnv + " is not set in the scheduler environment"
	}
	if _, err := modelCallKey(); err != nil {
		return tradeFeedbackAPIKeyEnv + " holds a character that a request header cannot carry"
	}
	return ""
}

func paidAnalysisBundleRefusal(bundle []byte) string {
	if modelCallKeyRemains(string(bundle)) {
		return "the analysis bundle holds the value of " + tradeFeedbackAPIKeyEnv + "; remove it from the notes and the strategy settings"
	}
	return ""
}

func paidAnalysisURL() (string, error) {
	if tradeFeedbackAPIURLOverride != "" {
		return tradeFeedbackAPIURLOverride, nil
	}
	return anthropicMessagesURL()
}

func cleanPaidText(text, statusToken string) string {
	return tradeFeedbackRedact(redactModelCallText(text), statusToken)
}

func cleanPaidError(text, statusToken string) string {
	if text = cleanPaidText(text, statusToken); modelCallKeyRemains(text) {
		return paidAnalysisErrorWithheld
	}
	return text
}

func paidModelVerification(reported, statusToken string) string {
	label := []rune(cleanPaidText(reported, statusToken))
	text := strings.TrimSpace(string(label[:min(tradeFeedbackAPIModelLabelLimit, len(label))]))
	text = truncateUTF8(cleanPaidText(text, statusToken), tradeFeedbackAPIModelLabelLimit)
	switch {
	case text == "":
		return "the service reported no model id"
	case modelCallKeyRemains(text):
		return paidAnalysisLabelWithheld
	}
	return "service reported " + text
}

func paidUsageJSON(usage modelCallUsage) json.RawMessage {
	if usage.Calls <= 0 {
		return nil
	}
	raw, _ := json.Marshal(usage)
	return raw
}

func paidReportedUsage(raw json.RawMessage, stderr []byte) modelCallUsage {
	if decoded, err := decodeHLReply(raw); err == nil {
		if fields, ok := decoded.(map[string]any); ok {
			return modelCallUsage{Calls: modelCallTokens(fields["calls"]), InputTokens: modelCallTokens(fields["input_tokens"]), OutputTokens: modelCallTokens(fields["output_tokens"])}
		}
	}
	if usage := llmEntryAnalysisReportedUsage(nil, stderr); usage != nil {
		return *usage
	}
	return modelCallUsage{}
}

func pythonLines(text string) []string {
	var lines []string
	start := 0
	for i, r := range text {
		if i < start {
			continue
		}
		switch r {
		case '\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
			lines = append(lines, text[start:i])
			start = i + len(string(r))
			if r == '\r' && strings.HasPrefix(text[start:], "\n") {
				start++
			}
		}
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

func stripReplyFence(text string) string {
	text = strategyengine.PythonStrip(text)
	lines := pythonLines(text)
	if n := len(lines); n >= 2 && strings.HasPrefix(lines[0], "```") && strategyengine.PythonStrip(lines[n-1]) == "```" {
		return strategyengine.PythonStrip(strings.Join(lines[1:n-1], "\n"))
	}
	return text
}

func runPaidAnalysis(ctx context.Context, job *tradeFeedbackAnalysisJob, spec paidAnalysisSpec) (out tradeFeedbackProviderOutput, err error) {
	var usage modelCallUsage
	defer func() {
		if caught := recover(); caught != nil {
			err = fmt.Errorf("panic: %v", caught)
		}
		if err != nil {
			out = tradeFeedbackProviderOutput{Usage: paidUsageJSON(usage)}
			err = errors.New(cleanPaidError(err.Error(), spec.StatusToken))
		}
	}()
	if reason := paidAnalysisKeyReason(); reason != "" {
		return out, fmt.Errorf("%s; %s", reason, paidAnalysisNotCalled)
	}
	budget := tradeFeedbackAPIProviderBudget(job.Deadline)
	if budget <= 0 {
		return out, fmt.Errorf("no time left before the analysis deadline; %s", paidAnalysisNotCalled)
	}
	end := time.Now().Add(budget)
	digest, err := checkPaidAnalysisReady(ctx, spec, job.Bundle, budget)
	if err != nil {
		return out, fmt.Errorf("readiness check: %w; %s", err, paidAnalysisNotCalled)
	}
	system := ""
	if job.Admission.Engine == supportJobEngineGo {
		prompts, err := paidAnalysisPrompts()
		if err != nil {
			return out, fmt.Errorf("the embedded analysis prompts are unreadable: %w; %s", err, paidAnalysisNotCalled)
		}
		system = spec.Prompt(prompts)
		if sum := sha256.Sum256([]byte(system)); hex.EncodeToString(sum[:]) != digest {
			return out, fmt.Errorf("the prompt in this scheduler binary differs from the prompt of %s; update both with scripts/update.sh --restart; %s", spec.Script, paidAnalysisNotCalled)
		}
	}
	if ctx.Err() != nil {
		return out, fmt.Errorf("the analysis ended before the send: %w; %s", ctx.Err(), paidAnalysisNotCalled)
	}
	left := time.Until(end)
	if left <= 0 {
		return out, fmt.Errorf("the readiness check used the time for the call; %s", paidAnalysisNotCalled)
	}
	url, err := paidAnalysisURL()
	if err != nil {
		return out, err
	}
	if err := job.Lease.refusal(spec.Tool); err != nil {
		return out, fmt.Errorf("%w; %s", err, paidAnalysisNotCalled)
	}
	send := sendPaidPython
	if job.Admission.Engine == supportJobEngineGo {
		send = sendPaidGo
	}
	text, reported, err := send(ctx, paidSend{Job: job, Script: spec.Script, System: system, URL: url, Timeout: left}, &usage)
	if err != nil {
		return out, err
	}
	job.Lease = paidPythonToolLease(spec.Tool)
	if text = cleanPaidText(text, spec.StatusToken); modelCallKeyRemains(text) {
		return out, errors.New(paidAnalysisAnswerWithheld)
	}
	return tradeFeedbackProviderOutput{Result: json.RawMessage(text), Model: job.Admission.Model,
		ModelVerification: paidModelVerification(reported, spec.StatusToken), Usage: paidUsageJSON(usage)}, nil
}

func checkPaidAnalysisReady(ctx context.Context, spec paidAnalysisSpec, bundle []byte, timeout time.Duration) (string, error) {
	stdout, stderr, runErr := spawnPythonProcessWithEnvLimited(ctx, spec.Script, spec.CheckArgs, bundle, timeout, map[string]string{tradeFeedbackAPIKeyEnv: ""},
		pythonOutputLimits{Stdout: tradeFeedbackValidatorStdoutCap, Stderr: tradeFeedbackValidatorStderrCap})
	var refused struct {
		Error string `json:"error"`
	}
	if pythonToolUnavailable(runErr) {
		return "", runErr
	}
	if runErr != nil {
		if json.Unmarshal(stdout, &refused) == nil && refused.Error != "" {
			return "", errors.New(refused.Error)
		}
		return "", fmt.Errorf("%v (stderr: %s)", runErr, llmEntryAnalysisStderrLine(stderr))
	}
	var ready struct {
		Status       string `json:"status"`
		PromptSHA256 string `json:"prompt_sha256"`
	}
	dec := json.NewDecoder(bytes.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ready); err != nil {
		return "", fmt.Errorf("unreadable checker output: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("unreadable checker output: data after the first value")
	}
	if ready.Status != "ready" || !paidAnalysisDigestRE.MatchString(ready.PromptSHA256) {
		return "", errors.New("the checker did not report that it is ready")
	}
	return ready.PromptSHA256, nil
}

type paidSend struct {
	Job     *tradeFeedbackAnalysisJob
	Script  string
	System  string
	URL     string
	Timeout time.Duration
}

func sendPaidGo(ctx context.Context, ask paidSend, usage *modelCallUsage) (text, reported string, err error) {
	key, err := modelCallKey()
	if err != nil {
		return "", "", err
	}
	started := time.Now()
	client := &anthropicClient{url: ask.URL, key: key}
	reply, err := client.send(ctx, anthropicRequest{Model: ask.Job.Admission.Model, Effort: ask.Job.Admission.Effort, System: ask.System,
		User: strategyengine.PythonStrip(string(ask.Job.Bundle)), MaxTokens: paidAnalysisMaxTokens, Timeout: ask.Timeout, AllowKeyEcho: true})
	*usage = reply.Usage
	paidAnalysisReplyFault()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && time.Since(started) >= ask.Timeout {
			err = fmt.Errorf("the API call timed out after %s", ask.Timeout.Round(time.Millisecond))
		}
		return "", "", err
	}
	return stripReplyFence(reply.Text), reply.ModelDecoded, nil
}

func sendPaidPython(ctx context.Context, ask paidSend, usage *modelCallUsage) (text, reported string, err error) {
	args := []string{"--model", ask.Job.Admission.Model, "--effort", ask.Job.Admission.Effort,
		"--timeout-s", strconv.FormatFloat(ask.Timeout.Seconds(), 'f', 3, 64)}
	if ask.URL != anthropicProductionURL {
		args = append(args, "--api-url", ask.URL)
	}
	stdout, stderr, runErr := spawnPythonProcessWithEnvLimited(ctx, ask.Script, args, ask.Job.Bundle, ask.Timeout, nil,
		pythonOutputLimits{Stdout: tradeFeedbackAPIStdoutLimit, Stderr: tradeFeedbackAPIStderrLimit})
	var resp struct {
		Error         string          `json:"error"`
		ResultText    *string         `json:"result_text"`
		ModelReported string          `json:"model_reported"`
		Usage         json.RawMessage `json:"usage"`
	}
	parseErr := json.Unmarshal(stdout, &resp)
	*usage = paidReportedUsage(resp.Usage, stderr)
	var overflow *pythonOutputOverflowError
	switch {
	case errors.As(runErr, &overflow):
		return "", "", runErr
	case parseErr == nil && resp.Error != "":
		return "", "", errors.New(resp.Error)
	case runErr != nil:
		return "", "", fmt.Errorf("%v (stderr: %s)", runErr, llmEntryAnalysisStderrLine(stderr))
	case parseErr != nil:
		return "", "", fmt.Errorf("unreadable provider output: %w", parseErr)
	case resp.ResultText == nil:
		return "", "", errors.New("the provider output has no result_text")
	}
	return *resp.ResultText, resp.ModelReported, nil
}
