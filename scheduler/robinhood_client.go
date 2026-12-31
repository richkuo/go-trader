package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const (
	robinhoodAPIHost    = "api.robinhood.com"
	robinhoodNummusHost = "nummus.robinhood.com"

	rhConnectTimeout = 5 * time.Second
	rhReplyTimeout   = 10 * time.Second
	rhMaxBody        = 8 << 20
	rhRequestLimit   = 120
	rhLimitPause     = time.Minute
	rhLongestPause   = 72 * time.Hour

	rhFormContent = "application/x-www-form-urlencoded; charset=utf-8"
	rhJSONContent = "application/json"
	rhRedacted    = "[redacted]"
)

type rhHost struct{ name, base string }

func (h rhHost) owns(link string) bool {
	next, err := url.Parse(link)
	if err != nil {
		return false
	}
	base, err := url.Parse(h.base)
	return err == nil && next.User == nil && next.Scheme == base.Scheme && next.Host == base.Host
}

type rhClient struct {
	api, nummus rhHost
	budget      *venueRequestBudget
}

func newRHClient(apiBase, nummusBase string) *rhClient {
	return &rhClient{
		api:    rhHost{name: robinhoodAPIHost, base: apiBase},
		nummus: rhHost{name: robinhoodNummusHost, base: nummusBase},
		budget: newVenueRequestBudget(rhRequestLimit),
	}
}

type rhCall struct {
	method, url, contentType, authorization string
	body                                    []byte
}

type rhReply struct {
	status int
	data   []byte
}

type rhTransportError struct {
	class     string
	connected bool
}

func (e *rhTransportError) Error() string { return e.class }

var errRHTimer = errors.New("a Robinhood request timer ended")

func (c *rhClient) roundTrip(parent context.Context, call rhCall) (rhReply, *rhTransportError) {
	var connected atomic.Bool
	failure := func(ctx context.Context, err error) *rhTransportError {
		class := "no connection"
		switch {
		case errors.Is(context.Cause(ctx), errRHTimer):
			class = "timeout"
		case errors.Is(parent.Err(), context.DeadlineExceeded):
			class = "the time budget ended"
		case parent.Err() != nil:
			class = "canceled"
		case connected.Load():
			class = "the connection was lost"
		case processEgress.isActive():
			class = egressFailureClass(err)
		}
		return &rhTransportError{class: class, connected: connected.Load()}
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	if err := ctx.Err(); err != nil {
		return rhReply{}, failure(ctx, err)
	}
	timer := time.AfterFunc(rhConnectTimeout, func() { cancel(errRHTimer) })
	defer timer.Stop()
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		connected.Store(true)
		if timer.Stop() {
			timer.Reset(rhReplyTimeout)
		}
	}})
	var body io.Reader
	if call.body != nil {
		body = bytes.NewReader(call.body)
	}
	req, err := http.NewRequestWithContext(traced, call.method, call.url, body)
	if err != nil {
		return rhReply{}, &rhTransportError{class: "the request address is not valid"}
	}
	req.GetBody = nil
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=1")
	req.Header.Set("User-Agent", "*")
	req.Header.Set("X-Robinhood-API-Version", "1.431.4")
	req.Header.Set("Content-Type", call.contentType)
	if call.authorization != "" {
		req.Header.Set("Authorization", call.authorization)
	}
	resp, err := egressExchangeClient(0).Do(req)
	if err != nil {
		return rhReply{}, failure(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		if until, longer := c.budget.pause(resp.Header.Get("Retry-After"), rhLimitPause, rhLongestPause); longer {
			fmt.Fprintf(os.Stderr, "[robinhood] WARN: status 429 from %s; no mark price read leaves before %s\n", req.URL.Hostname(), until.UTC().Format(time.RFC3339))
		}
	}
	reply := rhReply{status: resp.StatusCode}
	data, err := io.ReadAll(io.LimitReader(resp.Body, rhMaxBody+1))
	if err != nil {
		return reply, failure(ctx, err)
	}
	if len(data) > rhMaxBody {
		return reply, &rhTransportError{class: "the reply is too large", connected: true}
	}
	reply.data = data
	return reply, nil
}

func (c *rhClient) paused() error {
	_, err := c.budget.admit(0, venueRequestTrading)
	return err
}

func (r rhReply) document() (any, bool) {
	d := json.NewDecoder(bytes.NewReader(r.data))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return nil, false
	}
	var rest any
	return v, errors.Is(d.Decode(&rest), io.EOF)
}

func (r rhReply) object() map[string]any {
	v, ok := r.document()
	if !ok {
		return nil
	}
	m, _ := v.(map[string]any)
	return m
}

func rhText(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func rhRedact(text string, secrets ...string) string {
	for _, secret := range append([]string{os.Getenv("ROBINHOOD_PASSWORD"), os.Getenv("ROBINHOOD_TOTP_SECRET")}, secrets...) {
		if strings.TrimSpace(secret) != "" {
			text = strings.ReplaceAll(text, secret, rhRedacted)
		}
	}
	return processEgress.redact(text)
}
