package notifybroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/bwmarrin/discordgo"
)

const (
	CapabilitySendOnce = "send_once.v1"

	OpDiscordSendOnce  = "discord.send_once"
	OpTelegramSendOnce = "telegram.send_once"

	SendOutcomeDelivered = "delivered"
	SendOutcomeFailed    = "failed"
	SendOutcomeUnknown   = "unknown"
)

type DiscordSendOnceRequest struct {
	Destination string `json:"destination"`
	DM          bool   `json:"dm"`
	Content     string `json:"content"`
}

type TelegramSendOnceRequest struct {
	ChatID string `json:"chat_id"`
	Text   string `json:"text"`
}

type SendOnceResponse struct {
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

func DiscordSingleAttemptOptions(ctx context.Context) []discordgo.RequestOption {
	return []discordgo.RequestOption{discordgo.WithContext(ctx), discordgo.WithRetryOnRatelimit(false), discordgo.WithRestRetries(0)}
}

func ClassifyDiscordSendError(err error) string {
	if err == nil {
		return SendOutcomeDelivered
	}
	var rl *discordgo.RateLimitError
	if errors.As(err, &rl) {
		return SendOutcomeFailed
	}
	var rest *discordgo.RESTError
	if errors.As(err, &rest) && rest.Response != nil {
		if rest.Response.StatusCode >= 400 && rest.Response.StatusCode < 500 {
			return SendOutcomeFailed
		}
		return SendOutcomeUnknown
	}
	if errors.Is(err, discordgo.ErrJSONUnmarshal) {
		return SendOutcomeDelivered
	}
	return SendOutcomeUnknown
}

type DiscordOnceSession interface {
	ChannelMessageSend(channelID string, content string, options ...discordgo.RequestOption) (*discordgo.Message, error)
	RequestWithBucketID(method, urlStr string, data interface{}, bucketID string, options ...discordgo.RequestOption) ([]byte, error)
}

func discordOnceDMChannel(ctx context.Context, s DiscordOnceSession, recipient string) (string, error) {
	raw, err := s.RequestWithBucketID(http.MethodPost, discordgo.EndpointUserChannels("@me"), map[string]string{"recipient_id": recipient},
		discordgo.EndpointUserChannels("")+recipient, DiscordSingleAttemptOptions(ctx)...)
	if err != nil {
		return "", fmt.Errorf("direct message channel lookup did not succeed; no message was sent: %w", err)
	}
	var ch struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &ch) != nil || ch.ID == "" {
		return "", errors.New("direct message channel lookup returned no channel id; no message was sent")
	}
	return ch.ID, nil
}

func DiscordSendOnce(ctx context.Context, s DiscordOnceSession, destination string, dm bool, content string) SendOnceResponse {
	if len(content) > 2000 {
		content = content[:1997] + "..."
	}
	channelID := destination
	if dm {
		id, err := discordOnceDMChannel(ctx, s, destination)
		if err != nil {
			return SendOnceResponse{Outcome: SendOutcomeFailed, Detail: err.Error()}
		}
		channelID = id
	}
	_, err := s.ChannelMessageSend(channelID, content, DiscordSingleAttemptOptions(ctx)...)
	out := SendOnceResponse{Outcome: ClassifyDiscordSendError(err)}
	if err != nil {
		out.Detail = err.Error()
	}
	return out
}

func TelegramSendOnce(ctx context.Context, client *http.Client, url, chatID, text string, redact func(string) string) SendOnceResponse {
	if len(text) > 4096 {
		text = text[:4093] + "..."
	}
	body, _ := json.Marshal(map[string]string{"chat_id": chatID, "text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return SendOnceResponse{Outcome: SendOutcomeFailed, Detail: "request could not be built"}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return SendOnceResponse{Outcome: SendOutcomeUnknown, Detail: redact(err.Error())}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	decoded := json.Unmarshal(data, &parsed) == nil
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300 && decoded && parsed.OK:
		return SendOnceResponse{Outcome: SendOutcomeDelivered}
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return SendOnceResponse{Outcome: SendOutcomeFailed, Detail: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, parsed.Description)}
	default:
		return SendOnceResponse{Outcome: SendOutcomeUnknown, Detail: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, parsed.Description)}
	}
}

func (b *Broker) handleSendOnce(ctx context.Context, f *Frame) (json.RawMessage, error) {
	switch f.Op {
	case OpDiscordSendOnce:
		if b.rest == nil {
			return nil, errors.New("discord is not configured in the notification broker")
		}
		var req DiscordSendOnceRequest
		if err := decodeStrict(f.Payload, &req); err != nil {
			return nil, err
		}
		if err := ValidSnowflake(req.Destination); err != nil {
			return nil, fmt.Errorf("destination: %w", err)
		}
		if len(req.Content) > 2000 {
			return nil, errors.New("message is longer than 2000 characters")
		}
		out := DiscordSendOnce(ctx, b.rest, req.Destination, req.DM, req.Content)
		out.Detail = b.redact(out.Detail)
		return json.Marshal(out)
	case OpTelegramSendOnce:
		if !b.telegramEnabled() {
			return nil, errors.New("telegram is not configured in the notification broker")
		}
		var req TelegramSendOnceRequest
		if err := decodeStrict(f.Payload, &req); err != nil {
			return nil, err
		}
		if err := ValidTelegramChat(req.ChatID); err != nil {
			return nil, err
		}
		if len(req.Text) > 4096 {
			return nil, errors.New("telegram text is longer than 4096 bytes")
		}
		out := TelegramSendOnce(ctx, b.client, telegramAPIBase+b.telegramToken+"/sendMessage", req.ChatID, req.Text, b.redact)
		return json.Marshal(out)
	}
	return nil, fmt.Errorf("unknown operation %q", f.Op)
}

func (c *Client) SendOnce(ctx context.Context, op string, req any) SendOnceResponse {
	if c == nil {
		return SendOnceResponse{Outcome: SendOutcomeFailed, Detail: "no notification broker client"}
	}
	snap := c.Snapshot()
	if !snap.Ready() {
		return SendOnceResponse{Outcome: SendOutcomeFailed, Detail: "the notification broker is not connected; no frame was sent"}
	}
	if !snap.Hello.Has(CapabilitySendOnce) {
		return SendOnceResponse{Outcome: SendOutcomeFailed, Detail: "the notification broker does not offer " + CapabilitySendOnce + "; no frame was sent"}
	}
	var out SendOnceResponse
	if err := c.CallOn(ctx, snap, op, req, &out); err != nil {
		var callErr *CallError
		if errors.As(err, &callErr) {
			return SendOnceResponse{Outcome: SendOutcomeFailed, Detail: "the notification broker refused the request: " + callErr.Message}
		}
		if errors.Is(err, errNoFrameSent) {
			return SendOnceResponse{Outcome: SendOutcomeFailed, Detail: err.Error()}
		}
		return SendOnceResponse{Outcome: SendOutcomeUnknown, Detail: err.Error()}
	}
	switch out.Outcome {
	case SendOutcomeDelivered, SendOutcomeFailed, SendOutcomeUnknown:
		return out
	}
	return SendOnceResponse{Outcome: SendOutcomeUnknown, Detail: "the notification broker returned outcome " + out.Outcome}
}
