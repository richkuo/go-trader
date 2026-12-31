//go:build pyintegration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	rhVenuePythonHeader = "X-Offline-Stub"
	rhVenueToken        = "venue-access-token"
	rhVenueTokenURL     = "https://api.robinhood.com/oauth2/token/"
	rhVenueNoConnection = "new_connection"
	rhVenueCloseUnread  = "close_unread"
)

type rhVenueHit struct {
	Method, URL string
	Header      http.Header
	Body        []byte
	Listed      bool
	Python      bool
}

type rhVenue struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	routes   rhRoutes
	counts   map[string]int
	hits     []rhVenueHit
	cutNext  bool
	released chan struct{}
	dead     *url.URL
}

type rhVenueListener struct {
	net.Listener
	v *rhVenue
}

func (l rhVenueListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.v.mu.Lock()
		cut := l.v.cutNext
		l.v.cutNext = false
		l.v.mu.Unlock()
		if !cut {
			return conn, nil
		}
		conn.(*net.TCPConn).SetLinger(0)
		conn.Close()
	}
}

func newRHVenue(t *testing.T) *rhVenue {
	t.Helper()
	v := &rhVenue{t: t, routes: rhRoutes{}, counts: map[string]int{}, released: make(chan struct{})}
	v.srv = httptest.NewUnstartedServer(http.HandlerFunc(v.serve))
	v.srv.Listener = rhVenueListener{v.srv.Listener, v}
	v.srv.Start()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	v.dead = &url.URL{Scheme: "http", Host: closed.Addr().String()}
	closed.Close()
	previousTransport, previousSession := http.DefaultTransport, robinhoodSession
	transport := previousTransport.(*http.Transport).Clone()
	transport.Proxy = v.beforeDial
	http.DefaultTransport = transport
	v.restart()
	t.Cleanup(func() {
		http.DefaultTransport, robinhoodSession = previousTransport, previousSession
		close(v.released)
		v.srv.Close()
	})
	return v
}

func (v *rhVenue) restart() { robinhoodSession = newRHSession(newRHTestClient(v.srv.URL)) }

func rhVenueURL(u *url.URL) string {
	return "https:/" + u.RequestURI()
}

func (v *rhVenue) next(key string, consume bool) (rhRoute, bool) {
	items, listed := v.routes[key]
	if !listed || len(items) == 0 {
		return nil, false
	}
	n := v.counts[key]
	if consume {
		v.counts[key]++
	}
	return items[min(n, len(items)-1)], true
}

func (v *rhVenue) beforeDial(req *http.Request) (*url.URL, error) {
	if !strings.HasPrefix(v.srv.URL, "http://"+req.URL.Host) {
		return nil, nil
	}
	address := rhVenueURL(req.URL)
	v.mu.Lock()
	defer v.mu.Unlock()
	item, _ := v.next(req.Method+" "+address, false)
	fault, _ := item["raise"].(string)
	if fault != rhVenueNoConnection && fault != rhVenueCloseUnread {
		return nil, nil
	}
	v.next(req.Method+" "+address, true)
	v.hits = append(v.hits, rhVenueHit{Method: req.Method, URL: address, Header: req.Header.Clone(), Listed: true})
	if fault == rhVenueNoConnection {
		return v.dead, nil
	}
	v.cutNext = true
	return nil, nil
}

func (v *rhVenue) serve(w http.ResponseWriter, r *http.Request) {
	address := rhVenueURL(r.URL)
	key := r.Method + " " + address
	body, _ := io.ReadAll(r.Body)
	python := r.Header.Get(rhVenuePythonHeader) != ""
	r.Header.Del(rhVenuePythonHeader)
	v.mu.Lock()
	item, listed := v.next(key, true)
	if !listed && address == rhVenueTokenURL {
		item, listed = rhRoute{"json": map[string]any{"access_token": rhVenueToken, "token_type": "Bearer", "refresh_token": "venue-refresh-token", "expires_in": 86400, "scope": "internal"}}, true
	}
	v.hits = append(v.hits, rhVenueHit{Method: r.Method, URL: address, Header: r.Header.Clone(), Body: body, Listed: listed, Python: python})
	v.mu.Unlock()
	if sides, ok := item["sides"].(map[string]rhRoute); ok {
		for side, reply := range sides {
			if bytes.Contains(body, []byte(`"side": "`+side+`"`)) {
				item = reply
			}
		}
	}
	if !listed {
		http.Error(w, "unlisted request", http.StatusNotImplemented)
		return
	}
	if fault, _ := item["raise"].(string); python && fault != "" {
		w.Header().Set("X-Offline-Raise", fault)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	hold := func(d time.Duration) {
		var limit <-chan time.Time
		if d > 0 {
			limit = time.After(d)
		}
		select {
		case <-limit:
		case <-r.Context().Done():
		case <-v.released:
		}
	}
	switch s := item["sleep_s"].(type) {
	case int:
		hold(time.Duration(s) * time.Second)
	case float64:
		hold(time.Duration(s * float64(time.Second)))
	}
	reply := []byte(fmt.Sprint(item["text"]))
	if value, ok := item["json"]; ok {
		var b bytes.Buffer
		encoder := json.NewEncoder(&b)
		encoder.SetEscapeHTML(false)
		encoder.Encode(value)
		reply = b.Bytes()
	}
	if !python {
		reply = bytes.ReplaceAll(reply, []byte("https://"+robinhoodNummusHost+"/"), []byte(v.srv.URL+"/"+robinhoodNummusHost+"/"))
	}
	w.Header().Set("Content-Type", "application/json")
	if headers, ok := item["headers"].(map[string]string); ok {
		for name, value := range headers {
			w.Header().Set(name, value)
		}
	}
	status, _ := item["status"].(int)
	if status == 0 {
		status = http.StatusOK
	}
	switch item["raise"] {
	case "read_timeout":
		hold(0)
		return
	case "connection":
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.(*net.TCPConn).SetLinger(0)
			conn.Close()
		}
		return
	case "cut_body", "slow_body":
		w.Header().Set("Content-Length", fmt.Sprint(len(reply)))
		w.WriteHeader(status)
		w.Write(reply[:len(reply)/2])
		w.(http.Flusher).Flush()
		if item["raise"] == "slow_body" {
			hold(0)
		}
		panic(http.ErrAbortHandler)
	}
	w.WriteHeader(status)
	w.Write(reply)
}

func (v *rhVenue) set(routes rhRoutes) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.routes, v.counts, v.hits = routes, map[string]int{}, nil
}

func (v *rhVenue) seen() []rhVenueHit {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]rhVenueHit(nil), v.hits...)
}

func (v *rhVenue) reference(t *testing.T) {
	t.Helper()
	t.Setenv("RH_OFFLINE_STUB_MODE", "forward")
	t.Setenv("RH_OFFLINE_STUB_FORWARD", v.srv.URL)
}

func rhVenueModeRoutes(mode string) rhRoutes {
	down := func(status int, detail string) []rhRoute {
		return []rhRoute{{"status": status, "json": map[string]any{"detail": detail}}}
	}
	page := func(rows ...any) []rhRoute {
		return []rhRoute{{"json": map[string]any{"next": nil, "results": rows}}}
	}
	routes := rhRoutes{
		"GET " + rhTestSession:  page(),
		"GET " + rhTestPairs:    down(503, "offline"),
		"GET " + rhTestAccounts: down(503, "offline"),
		"GET " + rhTestHoldings: down(503, "offline"),
	}
	switch mode {
	case "login_rejected":
		routes["POST "+rhVenueTokenURL] = down(400, "the venue rejected the credentials")
	case "transport_error":
		routes["POST "+rhVenueTokenURL] = []rhRoute{{"raise": "connection"}}
	case "transport_error_secret":
		routes["POST "+rhVenueTokenURL] = down(400, "refused offline-user offline-pass JBSWY3DPEHPK3PXP")
	case "order_accepted", "order_rejected", "order_unknown":
		routes = rhWith(rhWith(routes, rhPrepRoutes()), rhRoutes{
			"GET " + rhTestAccounts: page(map[string]any{"id": robinhoodStdoutAccount}),
			"GET " + rhTestHoldings: page(rhAvailable("BTC", "0.5", "0.5")),
		})
		switch mode {
		case "order_accepted":
			order := map[string]any{"id": "offline-order-1", "state": "unconfirmed", "average_price": nil, "cumulative_quantity": "0"}
			routes["POST "+rhTestOrders] = []rhRoute{{"status": 201, "json": order}}
			routes["GET "+rhOrderURL("offline-order-1")] = down(503, "offline")
			routes["POST "+rhOrderURL("offline-order-1")+"cancel/"] = down(503, "offline")
		case "order_rejected":
			routes["POST "+rhTestOrders] = down(400, "insufficient buying power")
		default:
			routes["POST "+rhTestOrders] = down(503, "offline")
		}
	}
	return routes
}
