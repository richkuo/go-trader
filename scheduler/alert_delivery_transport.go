package main

import (
	"context"
	"strings"

	"trading-scheduler/internal/notifybroker"
)

type alertRoute struct {
	BackendID string
	Service   string
	Dest      string
	DM        bool
	notifier  Notifier
}

func (r alertRoute) String() string {
	mode := "channel"
	if r.DM {
		mode = "direct message"
	}
	return r.BackendID + " " + mode + " " + r.Dest
}

type singleAttemptSender interface {
	sendOnce(ctx context.Context, dest string, dm bool, content string) notifybroker.SendOnceResponse
}

const defaultMessageLimit = 2000

type messageLimiter interface {
	messageLimit() int
}

func (d *DiscordNotifier) messageLimit() int { return defaultMessageLimit }

func (t *TelegramNotifier) messageLimit() int { return telegramMaxMessageLen }

func (d *DiscordNotifier) sendOnce(ctx context.Context, dest string, dm bool, content string) notifybroker.SendOnceResponse {
	if d.broker != nil {
		if len(content) > 2000 {
			content = content[:1997] + "..."
		}
		return d.broker.c.SendOnce(ctx, notifybroker.OpDiscordSendOnce, notifybroker.DiscordSendOnceRequest{Destination: dest, DM: dm, Content: content})
	}
	session, ok := d.transport.(notifybroker.DiscordOnceSession)
	if !ok {
		return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeFailed, Detail: "no single-attempt Discord transport; no message was sent"}
	}
	return notifybroker.DiscordSendOnce(ctx, session, dest, dm, content)
}

func (t *TelegramNotifier) sendOnce(ctx context.Context, dest string, _ bool, content string) notifybroker.SendOnceResponse {
	if len(content) > telegramMaxMessageLen {
		content = content[:telegramMaxMessageLen-3] + "..."
	}
	if t.broker != nil {
		return t.broker.SendOnce(ctx, notifybroker.OpTelegramSendOnce, notifybroker.TelegramSendOnceRequest{ChatID: dest, Text: content})
	}
	if t.client == nil {
		return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeFailed, Detail: "no Telegram client"}
	}
	redact := func(s string) string {
		if t.botToken == "" {
			return s
		}
		return strings.ReplaceAll(s, t.botToken, "[REDACTED]")
	}
	return notifybroker.TelegramSendOnce(ctx, t.client, t.baseURL+t.botToken+"/sendMessage", dest, content, redact)
}

func sendAlertOnce(ctx context.Context, route alertRoute, content string) notifybroker.SendOnceResponse {
	sender, ok := route.notifier.(singleAttemptSender)
	if !ok {
		return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeFailed, Detail: "the backend has no single-attempt transport; no message was sent"}
	}
	return sender.sendOnce(ctx, route.Dest, route.DM, content)
}
