package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"trading-scheduler/internal/notifybroker"
)

type alertHostRewrite struct{ target *url.URL }

func (r alertHostRewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = r.target.Scheme, r.target.Host, r.target.Host
	return http.DefaultTransport.RoundTrip(out)
}

type alertReply struct {
	status int
	body   string
	hang   bool
}

type alertServices struct {
	t      *testing.T
	client *http.Client
	url    string

	mu       sync.Mutex
	replies  map[string]alertReply
	requests []string
	release  chan struct{}
}

func newAlertServices(t *testing.T) *alertServices {
	t.Helper()
	s := &alertServices{t: t, replies: map[string]alertReply{}, release: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	target, _ := url.Parse(srv.URL)
	s.client, s.url = &http.Client{Transport: alertHostRewrite{target: target}}, srv.URL
	t.Cleanup(func() {
		close(s.release)
		srv.Close()
	})
	return s
}

func (s *alertServices) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RecipientID string `json:"recipient_id"`
		Content     string `json:"content"`
		ChatID      string `json:"chat_id"`
		Text        string `json:"text"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	key, text, ok := "", "", `{"id":"1","ok":true,"result":{"message_id":1}}`
	switch {
	case strings.HasSuffix(r.URL.Path, "/users/@me/channels"):
		key, ok = "lookup "+body.RecipientID, `{"id":"dm-`+body.RecipientID+`","type":1}`
	case body.ChatID != "":
		key, text = "telegram "+body.ChatID, " "+body.Text
	default:
		key, text = "message "+strings.TrimSuffix(r.URL.Path[strings.LastIndex(r.URL.Path, "/channels/")+len("/channels/"):], "/messages"), " "+body.Content
	}
	s.mu.Lock()
	s.requests = append(s.requests, key+text)
	reply := s.replies[key]
	s.mu.Unlock()
	if reply.hang {
		select {
		case <-r.Context().Done():
		case <-s.release:
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if reply.body != "" {
		ok = reply.body
	}
	if reply.status == 0 || reply.status == http.StatusOK {
		io.WriteString(w, ok)
		return
	}
	w.WriteHeader(reply.status)
	io.WriteString(w, `{"message":"no","code":50001,"ok":false,"description":"rejected","retry_after":0.01,"global":false}`)
}

func (s *alertServices) reply(key string, r alertReply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replies[key] = r
}

func (s *alertServices) seen(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, r := range s.requests {
		if strings.HasPrefix(r, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func (s *alertServices) discord() *DiscordNotifier {
	s.t.Helper()
	session, err := discordgo.New("Bot discord-token")
	if err != nil {
		s.t.Fatal(err)
	}
	session.Client = s.client
	return &DiscordNotifier{transport: session}
}

func (s *alertServices) telegram() *TelegramNotifier {
	return &TelegramNotifier{botToken: "tg-token", client: s.client, baseURL: s.url + "/bot"}
}

type alertStubbornTransport struct {
	next    http.RoundTripper
	started *atomic.Int64
	release chan struct{}
}

func (s alertStubbornTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.started.Add(1)
	<-s.release
	return s.next.RoundTrip(req)
}

type alertLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *alertLog) logf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, a...))
}

func (l *alertLog) containing(needle string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []string{}
	for _, line := range l.lines {
		if strings.Contains(line, needle) {
			out = append(out, line)
		}
	}
	return out
}

func alertWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func alertSubmit(t *testing.T, s *alertDeliveryService, feature alertFeature, route alertRoute, content string) chan alertResult {
	t.Helper()
	results := make(chan alertResult, 4)
	if got := s.submit(alertRequest{Feature: feature, Route: route, Content: content, OnResult: func(r alertResult) { results <- r }}); got.State != alertAccepted {
		t.Fatalf("submit %q: %+v", content, got)
	}
	return results
}

func alertOutcome(t *testing.T, results chan alertResult) alertResult {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("the attempt gave no result")
		return alertResult{}
	}
}

func TestAlertDeliveryDirectTransports(t *testing.T) {
	const quick = 300 * time.Millisecond

	t.Run("OneRequestAndOneOutcomeForEachAttempt", func(t *testing.T) {
		web := newAlertServices(t)
		log := &alertLog{}
		s := newAlertDeliveryService(log.logf)
		s.attemptLimit = quick
		discord, telegram := web.discord(), web.telegram()
		dm := func(dest string) alertRoute {
			return alertRoute{BackendID: "discord#0", Dest: dest, DM: true, notifier: discord}
		}
		channel := func(dest string) alertRoute {
			return alertRoute{BackendID: "discord#0", Dest: dest, notifier: discord}
		}
		chat := func(dest string) alertRoute {
			return alertRoute{BackendID: "telegram#1", Dest: dest, DM: true, notifier: telegram}
		}
		none := []string{}
		for _, c := range []struct {
			name    string
			route   alertRoute
			key     string
			reply   alertReply
			want    string
			message []string
		}{
			{"discord direct message", dm("101"), "", alertReply{}, notifybroker.SendOutcomeDelivered, []string{"message dm-101 warning"}},
			{"discord channel", channel("201"), "", alertReply{}, notifybroker.SendOutcomeDelivered, []string{"message 201 warning"}},
			{"discord channel rejected", channel("202"), "message 202", alertReply{status: 403}, notifybroker.SendOutcomeFailed, []string{"message 202 warning"}},
			{"discord rate limited", channel("203"), "message 203", alertReply{status: 429}, notifybroker.SendOutcomeFailed, []string{"message 203 warning"}},
			{"discord server error", channel("204"), "message 204", alertReply{status: 500}, notifybroker.SendOutcomeUnknown, []string{"message 204 warning"}},
			{"discord timeout", channel("205"), "message 205", alertReply{hang: true}, notifybroker.SendOutcomeUnknown, []string{"message 205 warning"}},
			{"lookup forbidden", dm("102"), "lookup 102", alertReply{status: 403}, notifybroker.SendOutcomeFailed, none},
			{"lookup rate limited", dm("103"), "lookup 103", alertReply{status: 429}, notifybroker.SendOutcomeFailed, none},
			{"lookup server error", dm("104"), "lookup 104", alertReply{status: 500}, notifybroker.SendOutcomeFailed, none},
			{"lookup timeout", dm("105"), "lookup 105", alertReply{hang: true}, notifybroker.SendOutcomeFailed, none},
			{"lookup without an identifier", dm("106"), "lookup 106", alertReply{body: `{"type":1}`}, notifybroker.SendOutcomeFailed, none},
			{"telegram", chat("301"), "", alertReply{}, notifybroker.SendOutcomeDelivered, []string{"telegram 301 warning"}},
			{"telegram rejected", chat("302"), "telegram 302", alertReply{status: 400}, notifybroker.SendOutcomeFailed, []string{"telegram 302 warning"}},
			{"telegram timeout", chat("303"), "telegram 303", alertReply{hang: true}, notifybroker.SendOutcomeUnknown, []string{"telegram 303 warning"}},
			{"no single-attempt transport", alertRoute{BackendID: "x#2", Dest: "901", notifier: alertPlainNotifier{}}, "", alertReply{}, notifybroker.SendOutcomeFailed, none},
		} {
			web.reply(c.key, c.reply)
			res := alertOutcome(t, alertSubmit(t, s, alertFeatureMomentum, c.route, "warning"))
			if res.Outcome != c.want {
				t.Fatalf("%s: outcome %+v, want %q", c.name, res, c.want)
			}
			if strings.Contains(res.Detail, "tg-token") || strings.Contains(res.Detail, "discord-token") {
				t.Fatalf("%s: the detail shows a token: %s", c.name, res.Detail)
			}
			got := append(append(web.seen("message "+c.route.Dest), web.seen("message dm-"+c.route.Dest)...), web.seen("telegram "+c.route.Dest)...)
			if !reflect.DeepEqual(got, c.message) {
				t.Fatalf("%s: message requests %q, want %q", c.name, got, c.message)
			}
			if lookups := len(web.seen("lookup " + c.route.Dest)); c.route.DM && c.route.notifier == Notifier(discord) && lookups != 1 {
				t.Fatalf("%s: %d channel lookups, want 1", c.name, lookups)
			}
		}
		for _, c := range []struct {
			route alertRoute
			limit int
		}{{dm("107"), 2000}, {chat("304"), 4096}} {
			alertOutcome(t, alertSubmit(t, s, alertFeatureFeed, c.route, strings.Repeat("x", 5000)))
			got := append(web.seen("message dm-"+c.route.Dest+" "), web.seen("telegram "+c.route.Dest+" ")...)
			if len(got) != 1 || len(got[0][strings.LastIndex(got[0], " ")+1:]) != c.limit || !strings.HasSuffix(got[0], "x...") {
				t.Fatalf("%s: a long text must be one message of %d bytes, got %d message(s)", c.route, c.limit, len(got))
			}
		}
		alertWait(t, "the unused lanes to retire", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return len(s.lanes) == 0
		})
	})

	t.Run("AStalledLookupLeavesTheOtherRecipientsOfTheSessionFree", func(t *testing.T) {
		web := newAlertServices(t)
		web.reply("lookup 101", alertReply{hang: true})
		s := newAlertDeliveryService((&alertLog{}).logf)
		discord := web.discord()
		stalled := alertSubmit(t, s, alertFeatureFeed, alertRoute{BackendID: "discord#0", Dest: "101", DM: true, notifier: discord}, "a")
		alertWait(t, "the stalled lookup", func() bool { return len(web.seen("lookup 101")) == 1 })
		healthy := alertSubmit(t, s, alertFeatureFeed, alertRoute{BackendID: "discord#0", Dest: "102", DM: true, notifier: discord}, "b")
		if res := alertOutcome(t, healthy); res.Outcome != notifybroker.SendOutcomeDelivered {
			t.Fatalf("the healthy recipient: %+v", res)
		}
		if len(stalled) != 0 {
			t.Fatal("the stalled attempt ended before the healthy recipient got its message")
		}
	})

	t.Run("ASendThatIgnoresItsContextKeepsItsLane", func(t *testing.T) {
		web := newAlertServices(t)
		log := &alertLog{}
		s := newAlertDeliveryService(log.logf)
		s.attemptLimit, s.settleLimit = time.Second, 50*time.Millisecond
		var started atomic.Int64
		release := make(chan struct{})
		telegram := web.telegram()
		telegram.client = &http.Client{Transport: alertStubbornTransport{next: web.client.Transport, started: &started, release: release}}
		route := alertRoute{BackendID: "telegram#0", Dest: "301", DM: true, notifier: telegram}
		first := alertSubmit(t, s, alertFeatureFeed, route, "first")
		if res := alertOutcome(t, first); res.Outcome != notifybroker.SendOutcomeUnknown {
			t.Fatalf("an uncertain send: %+v", res)
		}
		second := alertSubmit(t, s, alertFeatureMomentum, route, "second")
		alertWait(t, "the held lane log", func() bool { return len(log.containing("ignored its cancellation")) == 1 })
		time.Sleep(200 * time.Millisecond)
		if len(second) != 0 || started.Load() != 1 {
			t.Fatal("a second send started while the first one still ran")
		}
		close(release)
		if res := alertOutcome(t, second); res.Outcome != notifybroker.SendOutcomeDelivered {
			t.Fatalf("the next message after the late reply: %+v", res)
		}
		if len(first) != 0 {
			t.Fatal("the late reply gave a second result")
		}
	})

	t.Run("ShutdownDrainsFeedWorkBehindAStalledAdvisorySend", func(t *testing.T) {
		web := newAlertServices(t)
		web.reply("telegram 301", alertReply{hang: true})
		log := &alertLog{}
		s := newAlertDeliveryService(log.logf)
		route := alertRoute{BackendID: "telegram#0", Dest: "301", DM: true, notifier: web.telegram()}
		disk := alertSubmit(t, s, alertFeatureDisk, route, "disk")
		alertWait(t, "the stalled disk send", func() bool { return len(web.seen("telegram 301 disk")) == 1 })
		dropped := alertSubmit(t, s, alertFeatureMomentum, route, "momentum")
		feed := alertSubmit(t, s, alertFeatureFeed, route, "feed")
		web.reply("telegram 301", alertReply{})
		started := time.Now()
		s.stop()
		if d := time.Since(started); d > s.drainLimit/2 {
			t.Fatalf("the drain took %s behind a cancelled send", d)
		}
		if res := alertOutcome(t, disk); res.Outcome != notifybroker.SendOutcomeUnknown {
			t.Fatalf("the cancelled disk send: %+v", res)
		}
		if res := alertOutcome(t, feed); res.Outcome != notifybroker.SendOutcomeDelivered {
			t.Fatalf("the accepted feed alert: %+v", res)
		}
		if len(dropped) != 0 || len(web.seen("telegram 301 momentum")) != 0 || len(log.containing("dropped 1 pending momentum message")) != 1 {
			t.Fatalf("pending momentum work must be dropped with a log: %q", log.containing(""))
		}
		for _, f := range []alertFeature{alertFeatureFeed, alertFeatureMomentum, alertFeatureDisk} {
			if got := s.submit(alertRequest{Feature: f, Route: route}); got.State != alertStopped {
				t.Fatalf("a %s message after the stop: %+v", f, got)
			}
		}

		idle := newAlertDeliveryService(log.logf)
		web.reply("telegram 302", alertReply{hang: true})
		route.Dest = "302"
		alertSubmit(t, idle, alertFeatureDisk, route, "disk")
		alertWait(t, "the second stalled disk send", func() bool { return len(web.seen("telegram 302 disk")) == 1 })
		started = time.Now()
		idle.stop()
		if d := time.Since(started); d > time.Second {
			t.Fatalf("a stop without feed work took %s", d)
		}
	})
}

type alertPlainNotifier struct{}

func (alertPlainNotifier) SendMessage(string, string) error                    { return nil }
func (alertPlainNotifier) SendDM(string, string) error                         { return nil }
func (alertPlainNotifier) AskDM(string, string, time.Duration) (string, error) { return "", nil }
func (alertPlainNotifier) Close()                                              {}
