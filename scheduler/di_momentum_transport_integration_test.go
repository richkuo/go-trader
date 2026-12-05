package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"trading-scheduler/internal/notifybroker"
)

type diMomRewrite struct{ target *url.URL }

func (r diMomRewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = r.target.Scheme, r.target.Host, r.target.Host
	return http.DefaultTransport.RoundTrip(out)
}

func TestDIMomentumDirectTransportsSendOnce(t *testing.T) {
	var messages, channels atomic.Int64
	var status atomic.Int64
	var hang atomic.Bool
	var lastChannel atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/users/@me/channels") {
			channels.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"777","type":1}`))
			return
		}
		messages.Add(1)
		lastChannel.Store(r.URL.Path)
		if hang.Load() {
			io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		code := int(status.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code < 300 {
			w.Write([]byte(`{"id":"1","ok":true,"result":{}}`))
			return
		}
		w.Write([]byte(`{"message":"no","code":50001,"ok":false,"description":"rejected","retry_after":0.01,"global":false}`))
	}))
	defer srv.Close()
	target, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: diMomRewrite{target: target}}

	session, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatal(err)
	}
	session.Client = client
	discord := &DiscordNotifier{transport: session}
	telegram := &TelegramNotifier{botToken: "tg-token", client: client, baseURL: srv.URL + "/bot"}

	for _, c := range []struct {
		name   string
		dest   diMomentumDestination
		status int
		hang   bool
		want   string
	}{
		{"discord owner DM", diMomentumDestination{Dest: "123", DM: true, notifier: discord}, 200, false, notifybroker.SendOutcomeDelivered},
		{"discord channel rejected", diMomentumDestination{Dest: "123", notifier: discord}, 403, false, notifybroker.SendOutcomeFailed},
		{"discord rate limited", diMomentumDestination{Dest: "123", notifier: discord}, 429, false, notifybroker.SendOutcomeFailed},
		{"discord server error", diMomentumDestination{Dest: "123", notifier: discord}, 500, false, notifybroker.SendOutcomeUnknown},
		{"discord timeout", diMomentumDestination{Dest: "123", notifier: discord}, 200, true, notifybroker.SendOutcomeUnknown},
		{"telegram ok", diMomentumDestination{Dest: "555", DM: true, notifier: telegram}, 200, false, notifybroker.SendOutcomeDelivered},
		{"telegram rejected", diMomentumDestination{Dest: "555", notifier: telegram}, 400, false, notifybroker.SendOutcomeFailed},
		{"telegram timeout", diMomentumDestination{Dest: "555", notifier: telegram}, 200, true, notifybroker.SendOutcomeUnknown},
		{"no single-attempt transport", diMomentumDestination{Dest: "1", notifier: &diMomPlainNotifier{}}, 200, false, notifybroker.SendOutcomeFailed},
	} {
		messages.Store(0)
		status.Store(int64(c.status))
		hang.Store(c.hang)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		res := diMomentumDeliver(ctx, c.dest, "momentum warning")
		cancel()
		if res.Outcome != c.want {
			t.Fatalf("%s: outcome %q (%s), want %q", c.name, res.Outcome, res.Detail, c.want)
		}
		wantRequests := int64(1)
		if c.name == "no single-attempt transport" {
			wantRequests = 0
		}
		if n := messages.Load(); n != wantRequests {
			t.Fatalf("%s: %d message requests, want %d", c.name, n, wantRequests)
		}
		if strings.Contains(res.Detail, "tg-token") {
			t.Fatalf("%s: detail leaks the token", c.name)
		}
	}
	if channels.Load() != 1 {
		t.Fatalf("the owner DM opened %d DM channels, want 1", channels.Load())
	}
}

type diMomPlainNotifier struct{}

func (diMomPlainNotifier) SendMessage(string, string) error                    { return nil }
func (diMomPlainNotifier) SendDM(string, string) error                         { return nil }
func (diMomPlainNotifier) AskDM(string, string, time.Duration) (string, error) { return "", nil }
func (diMomPlainNotifier) Close()                                              {}
