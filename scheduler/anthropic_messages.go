package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"trading-scheduler/strategyengine"
)

const (
	anthropicProductionURL   = "https://api.anthropic.com/v1/messages"
	anthropicVersion         = "2023-06-01"
	anthropicCallTimeout     = 60 * time.Second
	anthropicMaxReplyBytes   = 4 << 20
	anthropicMaxMessageRunes = 300
	modelCallRedacted        = "[redacted]"
	modelCallEscapeDepth     = 8
)

var (
	errModelCallKeyAbsent  = errors.New(llmEntryAnalysisAPIKeyEnv + " is not set")
	errModelCallKeyInvalid = errors.New(llmEntryAnalysisAPIKeyEnv + " holds a character that a request header cannot carry; nothing was sent")
	errModelCallKeyEcho    = errors.New("the model reply contains the API key")
	modelCallTokenCount    = regexp.MustCompile(`^[0-9]+$`)
)

type modelCallUsage = LLMEntryAnalysisUsage

type anthropicRequest struct {
	Model        string
	Effort       string
	System       string
	User         string
	Schema       json.RawMessage
	MaxTokens    int
	Timeout      time.Duration
	AllowKeyEcho bool
}

type anthropicReply struct {
	Text         string
	Model        string
	ModelDecoded string
	StopReason   string
	Usage        modelCallUsage
}

type anthropicClient struct {
	url string
	key string
}

func modelCallKey() (string, error) {
	key := os.Getenv(llmEntryAnalysisAPIKeyEnv)
	if key == "" {
		return "", errModelCallKeyAbsent
	}
	for i := range len(key) {
		if key[i] <= ' ' || key[i] >= 0x7f {
			return "", errModelCallKeyInvalid
		}
	}
	return key, nil
}

func newAnthropicClient() (*anthropicClient, error) {
	key, err := modelCallKey()
	if err != nil {
		return nil, err
	}
	url, err := anthropicMessagesURL()
	if err != nil {
		return nil, err
	}
	return &anthropicClient{url: url, key: key}, nil
}

func (c *anthropicClient) send(ctx context.Context, ask anthropicRequest) (anthropicReply, error) {
	output := map[string]any{"effort": ask.Effort}
	if ask.Schema != nil {
		output["format"] = map[string]any{"type": "json_schema", "schema": ask.Schema}
	}
	payload, err := json.Marshal(map[string]any{"model": ask.Model, "max_tokens": ask.MaxTokens, "output_config": output, "system": ask.System,
		"messages": []map[string]string{{"role": "user", "content": ask.User}}})
	if err != nil {
		return anthropicReply{}, fmt.Errorf("marshal the model request: %w", err)
	}
	timeout := ask.Timeout
	if timeout <= 0 {
		timeout = anthropicEntryTimeout()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return anthropicReply{}, fmt.Errorf("build the model request: %w", err)
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", c.key)
	req.Header.Set("Anthropic-Version", anthropicVersion)
	resp, err := egressExchangeClient(timeout).Do(req)
	if err != nil {
		return anthropicReply{}, fmt.Errorf("model request: %w", err)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, anthropicMaxReplyBytes+1))
	if readErr == nil && len(body) > anthropicMaxReplyBytes {
		readErr = fmt.Errorf("API reply is larger than %d bytes", anthropicMaxReplyBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if readErr != nil {
			body = nil
		}
		return anthropicReply{}, fmt.Errorf("API HTTP %d: %s", resp.StatusCode, anthropicErrorMessage(body, resp))
	}
	if readErr != nil {
		return anthropicReply{}, fmt.Errorf("read the model reply: %w", readErr)
	}
	reply, err := decodeAnthropicReply(body, ask.MaxTokens)
	if err == nil && !ask.AllowKeyEcho && strings.Contains(reply.Text, c.key) {
		reply.Text, err = "", errModelCallKeyEcho
	}
	return reply, err
}

func anthropicErrorMessage(body []byte, resp *http.Response) string {
	var reply struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if utf8.Valid(body) && json.Unmarshal(body, &reply) == nil {
		if text := strategyengine.PythonStrip(reply.Error.Message); text != "" {
			return modelCallExcerpt(text)
		}
	}
	return firstNonEmpty(strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode))), "request failed")
}

func decodeAnthropicReply(body []byte, maxTokens int) (anthropicReply, error) {
	var reply anthropicReply
	if !utf8.Valid(body) {
		return reply, errors.New("API response is not valid UTF-8 text")
	}
	decoded, err := decodeHLReply(body)
	if err != nil {
		return reply, fmt.Errorf("API response: %w", err)
	}
	fields, ok := decoded.(map[string]any)
	if !ok {
		return reply, errors.New("API response is not a JSON object")
	}
	reply.Usage.Calls = 1
	if usage, ok := fields["usage"].(map[string]any); ok {
		reply.Usage.InputTokens, reply.Usage.OutputTokens = modelCallTokens(usage["input_tokens"]), modelCallTokens(usage["output_tokens"])
	}
	model, _ := fields["model"].(string)
	reply.Model, reply.ModelDecoded = modelCallExcerpt(model), model
	reply.StopReason, _ = fields["stop_reason"].(string)
	switch reply.StopReason {
	case "end_turn":
	case "refusal":
		details, _ := fields["stop_details"].(map[string]any)
		category, _ := details["category"].(string)
		return reply, fmt.Errorf("model refused (category: %s)", firstNonEmpty(modelCallExcerpt(category), "unspecified"))
	case "max_tokens":
		return reply, fmt.Errorf("reply cut off at max_tokens=%d", maxTokens)
	default:
		return reply, fmt.Errorf("unexpected stop_reason %s", modelCallExcerpt(string(strategyengine.PythonJSON(fields["stop_reason"]))))
	}
	parts, ok := fields["content"].([]any)
	if !ok && fields["content"] != nil {
		return reply, errors.New("API response content is not a list")
	}
	var text strings.Builder
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok {
			return reply, errors.New("API response content holds a part that is not an object")
		}
		if part["type"] != "text" {
			continue
		}
		piece, ok := part["text"].(string)
		if _, present := part["text"]; present && !ok {
			return reply, errors.New("API response content holds a text part without text")
		}
		text.WriteString(piece)
	}
	if reply.Text = strategyengine.PythonStrip(text.String()); reply.Text == "" {
		return reply, errors.New("empty completion")
	}
	return reply, nil
}

func modelCallTokens(v any) int {
	token, _ := v.(json.Number)
	if !modelCallTokenCount.MatchString(string(token)) {
		return 0
	}
	n, err := strconv.Atoi(string(token))
	if err != nil {
		return 0
	}
	return n
}

func addModelCallUsage(total *modelCallUsage, one modelCallUsage) {
	total.Calls += one.Calls
	if one.InputTokens <= math.MaxInt-total.InputTokens {
		total.InputTokens += one.InputTokens
	}
	if one.OutputTokens <= math.MaxInt-total.OutputTokens {
		total.OutputTokens += one.OutputTokens
	}
}

func redactModelCallText(text string) string {
	key := os.Getenv(llmEntryAnalysisAPIKeyEnv)
	if strings.TrimSpace(key) == "" {
		return processEgress.redact(text)
	}
	var pairs []string
	quotedJSON, _ := json.Marshal(key)
	quotedGo := strconv.Quote(key)
	pythonText := strings.ReplaceAll(key, `\`, `\\`)
	for _, form := range []string{strings.ReplaceAll(pythonText, `'`, `\'`), pythonText, string(quotedJSON[1 : len(quotedJSON)-1]), quotedGo[1 : len(quotedGo)-1], key, strings.TrimSpace(key)} {
		if form != "" {
			pairs = append(pairs, form, modelCallRedacted)
		}
	}
	text = strings.NewReplacer(pairs...).Replace(text)
	if strings.Contains(text, `\`) {
		text = escapedModelCallKey(strings.TrimSpace(key)).ReplaceAllLiteralString(text, modelCallRedacted)
	}
	return processEgress.redact(text)
}

type modelCallKeyPattern struct {
	key     string
	pattern *regexp.Regexp
}

var modelCallKeyPatternCache atomic.Pointer[modelCallKeyPattern]

func escapedModelCallKey(key string) *regexp.Regexp {
	if cached := modelCallKeyPatternCache.Load(); cached != nil && cached.key == key {
		return cached.pattern
	}
	var out strings.Builder
	afterSlash := false
	for _, char := range key {
		if char == '\\' {
			if !afterSlash {
				out.WriteString(`\\+(?:(?i:u005c)\\*)?`)
			}
			afterSlash = true
			continue
		}
		plain := regexp.QuoteMeta(string(char))
		escaped := fmt.Sprintf("(?i:u%04x)", char)
		if strings.ContainsRune(`"'/`, char) {
			escaped += "|" + plain
		}
		if afterSlash {
			fmt.Fprintf(&out, "(?:%s|%s)", escaped, plain)
		} else {
			fmt.Fprintf(&out, `(?:\\+(?:%s)|%s)`, escaped, plain)
		}
		afterSlash = false
	}
	pattern := regexp.MustCompile(out.String())
	modelCallKeyPatternCache.Store(&modelCallKeyPattern{key: key, pattern: pattern})
	return pattern
}

func decodeJSONEscapes(text string) string {
	if !strings.Contains(text, `\`) {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' && i+1 < len(text) {
			if next := text[i+1]; next == '\\' || next == '"' || next == '/' {
				out.WriteByte(next)
				i++
				continue
			}
			if text[i+1] == 'u' && i+6 <= len(text) {
				if unit, err := strconv.ParseUint(text[i+2:i+6], 16, 16); err == nil {
					out.WriteRune(rune(unit))
					i += 5
					continue
				}
			}
		}
		out.WriteByte(text[i])
	}
	return out.String()
}

func modelCallKeyRemains(text string) bool {
	key := strings.TrimSpace(os.Getenv(llmEntryAnalysisAPIKeyEnv))
	if key == "" {
		return false
	}
	for range modelCallEscapeDepth {
		if strings.Contains(text, key) {
			return true
		}
		decoded := decodeJSONEscapes(text)
		if decoded == text {
			return false
		}
		text = decoded
	}
	return true
}

func modelCallExcerpt(text string) string {
	runes := []rune(redactModelCallText(text))
	return string(runes[:min(anthropicMaxMessageRunes, len(runes))])
}

func modelCallLogText(text string) string {
	return strings.Join(strings.Fields(redactModelCallText(text)), " ")
}
