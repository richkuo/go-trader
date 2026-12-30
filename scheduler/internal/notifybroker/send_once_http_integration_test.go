package notifybroker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

type rewriteTransport struct {
	target *url.URL
}

func (r rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme = r.target.Scheme
	out.URL.Host = r.target.Host
	out.Host = r.target.Host
	return http.DefaultTransport.RoundTrip(out)
}

type sendOnceServer struct {
	srv      *httptest.Server
	messages atomic.Int64
	channels atomic.Int64
	status   atomic.Int64
	lookup   atomic.Int64
	hang     atomic.Bool
}

func newSendOnceServer(t *testing.T) *sendOnceServer {
	t.Helper()
	s := &sendOnceServer{}
	s.status.Store(200)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/users/@me/channels"):
			s.channels.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if code := int(s.lookup.Load()); code != 0 {
				w.WriteHeader(code)
				w.Write([]byte(`{"message":"no","code":50007}`))
				return
			}
			w.Write([]byte(`{"id":"777","type":1}`))
			return
		case strings.Contains(r.URL.Path, "/messages"), strings.HasSuffix(r.URL.Path, "/sendMessage"):
			s.messages.Add(1)
		}
		if s.hang.Load() {
			io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		code := int(s.status.Load())
		w.Header().Set("Content-Type", "application/json")
		if code == 429 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			w.Write([]byte(`{"message":"rate limited","retry_after":0.01,"global":false,"ok":false,"description":"Too Many Requests"}`))
			return
		}
		w.WriteHeader(code)
		if code < 300 {
			w.Write([]byte(`{"id":"1","ok":true}`))
			return
		}
		w.Write([]byte(`{"message":"no","code":50001,"ok":false,"description":"rejected"}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *sendOnceServer) client() *http.Client {
	u, _ := url.Parse(s.srv.URL)
	return &http.Client{Transport: rewriteTransport{target: u}, Timeout: 20 * time.Second}
}

func TestBrokerSendOnceMakesOneUpstreamRequestPerOutcome(t *testing.T) {
	s := newSendOnceServer(t)
	rest, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatal(err)
	}
	rest.Client = s.client()
	b := &Broker{rest: rest, telegramToken: "tg-token", client: s.client(), Destinations: map[string]bool{"telegram": true}}

	hello, err := b.handle(context.Background(), nil, &Frame{Op: OpHello})
	if err != nil {
		t.Fatal(err)
	}
	var hr HelloResponse
	if err := json.Unmarshal(hello, &hr); err != nil || !hr.Has(CapabilitySendOnce) {
		t.Fatalf("hello does not list %s: %s", CapabilitySendOnce, hello)
	}

	for _, c := range []struct {
		name   string
		op     string
		req    any
		status int
		hang   bool
		want   string
	}{
		{"discord ok", OpDiscordSendOnce, DiscordSendOnceRequest{Destination: "123", DM: true, Content: "hi"}, 200, false, SendOutcomeDelivered},
		{"discord 4xx", OpDiscordSendOnce, DiscordSendOnceRequest{Destination: "123", Content: "hi"}, 403, false, SendOutcomeFailed},
		{"discord 429", OpDiscordSendOnce, DiscordSendOnceRequest{Destination: "123", Content: "hi"}, 429, false, SendOutcomeFailed},
		{"discord 502", OpDiscordSendOnce, DiscordSendOnceRequest{Destination: "123", Content: "hi"}, 502, false, SendOutcomeUnknown},
		{"discord timeout", OpDiscordSendOnce, DiscordSendOnceRequest{Destination: "123", Content: "hi"}, 200, true, SendOutcomeUnknown},
		{"telegram ok", OpTelegramSendOnce, TelegramSendOnceRequest{ChatID: "555", Text: "hi"}, 200, false, SendOutcomeDelivered},
		{"telegram 4xx", OpTelegramSendOnce, TelegramSendOnceRequest{ChatID: "555", Text: "hi"}, 400, false, SendOutcomeFailed},
		{"telegram 500", OpTelegramSendOnce, TelegramSendOnceRequest{ChatID: "555", Text: "hi"}, 500, false, SendOutcomeUnknown},
		{"telegram timeout", OpTelegramSendOnce, TelegramSendOnceRequest{ChatID: "555", Text: "hi"}, 200, true, SendOutcomeUnknown},
	} {
		s.messages.Store(0)
		s.status.Store(int64(c.status))
		s.hang.Store(c.hang)
		payload, _ := json.Marshal(c.req)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		raw, err := b.handle(ctx, nil, &Frame{Op: c.op, Payload: payload})
		cancel()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var out SendOnceResponse
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if out.Outcome != c.want {
			t.Fatalf("%s: outcome %q (%s), want %q", c.name, out.Outcome, out.Detail, c.want)
		}
		if n := s.messages.Load(); n != 1 {
			t.Fatalf("%s: %d upstream message requests, want exactly 1", c.name, n)
		}
		if strings.Contains(out.Detail, "tg-token") || strings.Contains(out.Detail, "test-token") {
			t.Fatalf("%s: detail leaks a token: %s", c.name, out.Detail)
		}
	}
	s.status.Store(200)
	s.hang.Store(false)
	for _, code := range []int64{403, 500} {
		s.messages.Store(0)
		s.lookup.Store(code)
		payload, _ := json.Marshal(DiscordSendOnceRequest{Destination: "124", DM: true, Content: "hi"})
		raw, err := b.handle(context.Background(), nil, &Frame{Op: OpDiscordSendOnce, Payload: payload})
		var out SendOnceResponse
		if err != nil || json.Unmarshal(raw, &out) != nil || out.Outcome != SendOutcomeFailed || s.messages.Load() != 0 {
			t.Fatalf("a channel lookup answered with %d: outcome %+v (%v), %d message requests, want failed and none", code, out, err, s.messages.Load())
		}
	}
	if _, err := b.handle(context.Background(), nil, &Frame{Op: OpDiscordSendOnce, Payload: json.RawMessage(`{"destination":"abc","content":"x"}`)}); err == nil {
		t.Fatal("a malformed destination must be refused before any request")
	}
}
