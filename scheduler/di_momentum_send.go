package main

import (
	"context"
	"strings"

	"trading-scheduler/internal/notifybroker"
)

type diMomentumOnceSender interface {
	diMomentumSendOnce(ctx context.Context, dest string, dm bool, content string) notifybroker.SendOnceResponse
}

const diMomentumDefaultContentLimit = 2000

type diMomentumContentLimiter interface {
	diMomentumContentLimit() int
}

func (d *DiscordNotifier) diMomentumContentLimit() int { return 2000 }

func (t *TelegramNotifier) diMomentumContentLimit() int { return telegramMaxMessageLen }

func diMomentumContentLimitFor(dests []diMomentumDestination) int {
	limit := 0
	for _, d := range dests {
		n := diMomentumDefaultContentLimit
		if l, ok := d.notifier.(diMomentumContentLimiter); ok && d.notifier != nil {
			n = l.diMomentumContentLimit()
		}
		if limit == 0 || n < limit {
			limit = n
		}
	}
	return limit
}

func (d *DiscordNotifier) diMomentumSendOnce(ctx context.Context, dest string, dm bool, content string) notifybroker.SendOnceResponse {
	if d.broker != nil {
		if len(content) > 2000 {
			content = content[:1997] + "..."
		}
		return d.broker.c.SendOnce(ctx, notifybroker.OpDiscordSendOnce, notifybroker.DiscordSendOnceRequest{Destination: dest, DM: dm, Content: content})
	}
	if d.transport == nil {
		return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeFailed, Detail: "no Discord transport"}
	}
	return notifybroker.DiscordSendOnce(ctx, d.transport, dest, dm, content)
}

func (t *TelegramNotifier) diMomentumSendOnce(ctx context.Context, dest string, _ bool, content string) notifybroker.SendOnceResponse {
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

func diMomentumDeliver(ctx context.Context, d diMomentumDestination, content string) notifybroker.SendOnceResponse {
	sender, ok := d.notifier.(diMomentumOnceSender)
	if !ok || d.notifier == nil {
		return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeFailed, Detail: "the backend has no single-attempt transport; no message was sent"}
	}
	return sender.diMomentumSendOnce(ctx, d.Dest, d.DM, content)
}
