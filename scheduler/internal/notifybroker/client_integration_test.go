//go:build linux

package notifybroker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

type fakeBrokerSocket struct {
	t     *testing.T
	ln    net.Listener
	conns chan *fakeBrokerConn
	mu    sync.Mutex
	all   []*fakeBrokerConn
	wg    sync.WaitGroup
}

type fakeBrokerConn struct {
	conn   net.Conn
	frames chan *Frame
	wmu    sync.Mutex
}

func startFakeBrokerSocket(t *testing.T) (*fakeBrokerSocket, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "nbc")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "broker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeBrokerSocket{t: t, ln: ln, conns: make(chan *fakeBrokerConn, 16)}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			fc := &fakeBrokerConn{conn: conn, frames: make(chan *Frame, 64)}
			f.mu.Lock()
			f.all = append(f.all, fc)
			f.mu.Unlock()
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				defer close(fc.frames)
				r := bufio.NewReaderSize(conn, 64<<10)
				for {
					fr, err := readFrame(r)
					if err != nil {
						return
					}
					fc.frames <- fr
				}
			}()
			f.conns <- fc
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		f.mu.Lock()
		for _, c := range f.all {
			c.conn.Close()
		}
		f.mu.Unlock()
		f.wg.Wait()
		os.RemoveAll(dir)
	})
	return f, sock
}

func (f *fakeBrokerSocket) accept(t *testing.T) *fakeBrokerConn {
	t.Helper()
	select {
	case c := <-f.conns:
		return c
	case <-time.After(15 * time.Second):
		t.Fatal("the client never connected to the fake broker")
		return nil
	}
}

func (c *fakeBrokerConn) next(t *testing.T) *Frame {
	t.Helper()
	select {
	case fr, ok := <-c.frames:
		if !ok {
			t.Fatal("the client closed the connection before the expected frame")
		}
		return fr
	case <-time.After(10 * time.Second):
		t.Fatal("no frame from the client")
		return nil
	}
}

func (c *fakeBrokerConn) expectClosed(t *testing.T) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case fr, ok := <-c.frames:
			if !ok {
				return
			}
			t.Fatalf("unexpected frame %s:%s before the client closed the connection", fr.Type, fr.Op)
		case <-deadline:
			t.Fatal("the client kept the connection open")
		}
	}
}

func (c *fakeBrokerConn) expectQuiet(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case fr, ok := <-c.frames:
		if ok {
			t.Fatalf("unexpected frame %s:%s id %d", fr.Type, fr.Op, fr.ID)
		}
	case <-time.After(within):
	}
}

func (c *fakeBrokerConn) write(t *testing.T, line string) {
	t.Helper()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.conn.Write([]byte(line + "\n")); err != nil {
		t.Fatalf("fake broker write: %v", err)
	}
}

func (c *fakeBrokerConn) reply(t *testing.T, req *Frame, payload string, errMsg string) {
	t.Helper()
	f := &Frame{ID: req.ID, Type: FrameResponse, Op: req.Op, Error: errMsg}
	if payload != "" {
		f.Payload = json.RawMessage(payload)
	}
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	c.write(t, string(data))
}

func (c *fakeBrokerConn) expectHello(t *testing.T) *Frame {
	t.Helper()
	fr := c.next(t)
	if fr.Type != FrameRequest || fr.Op != OpHello {
		t.Fatalf("first frame = %s:%s, want the hello request", fr.Type, fr.Op)
	}
	return fr
}

const (
	helloAllOff  = `{"discord":false,"telegram":false,"github":false}`
	helloReadyV1 = `{"discord_user_id":"111","discord":true,"telegram":true,"github":false,"capabilities":["discord.command_policy.v1","cancel.v1"]}`
	helloReadyV2 = `{"discord_user_id":"222","discord":true,"telegram":false,"github":true,"capabilities":["discord.command_policy.v1"]}`
)

func newTestClient(t *testing.T, sock string, onEvent EventHandler) *Client {
	t.Helper()
	c := NewClient(sock, os.Getuid(), []string{EventDiscordInteraction}, onEvent)
	t.Cleanup(c.Close)
	return c
}

func expectUnready(t *testing.T, c *Client, desc string) {
	t.Helper()
	s := c.Snapshot()
	if c.Connected() || s.Ready() || !reflect.DeepEqual(s.Hello, HelloResponse{}) {
		t.Fatalf("%s: connected %v, snapshot ready %v hello %+v; want unready with an empty response", desc, c.Connected(), s.Ready(), s.Hello)
	}
	if err := c.Call(context.Background(), OpDiscordSend, DiscordSendRequest{ChannelID: "1", Content: "x"}, nil); !errors.Is(err, ErrBrokerUnavailable) {
		t.Fatalf("%s: a call before readiness = %v, want the broker unavailable", desc, err)
	}
}

func expectReady(t *testing.T, c *Client, want string, desc string) Snapshot {
	t.Helper()
	var hello HelloResponse
	if err := json.Unmarshal([]byte(want), &hello); err != nil {
		t.Fatal(err)
	}
	s := c.Snapshot()
	if !c.Connected() || !s.Ready() || !reflect.DeepEqual(s.Hello, hello) {
		t.Fatalf("%s: connected %v, snapshot ready %v hello %+v; want ready with %+v", desc, c.Connected(), s.Ready(), s.Hello, hello)
	}
	return s
}

func waitUnready(t *testing.T, c *Client, desc string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.Connected() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the client still reports ready", desc)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNotifyBrokerHelloHeldKeepsTheClientUnready(t *testing.T) {
	fake, sock := startFakeBrokerSocket(t)
	events := make(chan string, 4)
	c := newTestClient(t, sock, func(kind string, raw json.RawMessage) { events <- string(raw) })
	started := make(chan error, 1)
	go func() { started <- c.Start(context.Background()) }()

	conn1 := fake.accept(t)
	hello1 := conn1.expectHello(t)
	var req HelloRequest
	if err := json.Unmarshal(hello1.Payload, &req); err != nil || !reflect.DeepEqual(req.Events, []string{EventDiscordInteraction}) {
		t.Fatalf("hello request events = %v (%v)", req.Events, err)
	}
	expectUnready(t, c, "initial connection while hello is held")
	conn1.reply(t, hello1, helloAllOff, "")
	if err := <-started; err != nil {
		t.Fatalf("Start after a valid hello = %v", err)
	}
	expectReady(t, c, helloAllOff, "initial hello with every service off and no identity")
	t.Log("case: initial connection: unready while hello was held; a reply with every service off and no identity published readiness with that response")

	conn1.conn.Close()
	waitUnready(t, c, "after the broker closed the first connection")
	conn2 := fake.accept(t)
	hello2 := conn2.expectHello(t)
	expectUnready(t, c, "reconnect while hello is held")
	conn2.write(t, `{"type":"event","op":"discord.interaction","payload":{"n":1}}`)
	conn2.reply(t, hello2, helloReadyV1, "")
	deadline := time.Now().Add(10 * time.Second)
	for !c.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("the reconnect never became ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
	expectReady(t, c, helloReadyV1, "reconnect hello")
	select {
	case got := <-events:
		if got != `{"n":1}` {
			t.Fatalf("event after reconnect = %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the subscribed event on the replacement connection was not delivered")
	}
	conn2.write(t, `{"type":"event","op":"discord.message","payload":{"n":2}}`)
	select {
	case got := <-events:
		t.Fatalf("an unsubscribed event was delivered: %s", got)
	case <-time.After(200 * time.Millisecond):
	}
	t.Log("case: reconnect: unready while hello was held; the reply published the new response; subscribed events arrive on the replacement")
}

func TestNotifyBrokerHandshakeFailuresWithholdReadiness(t *testing.T) {
	cases := []struct {
		name  string
		act   func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame)
		short bool
	}{
		{name: "broker error", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			conn.reply(t, hello, "", "unknown event kind")
		}},
		{name: "missing payload", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			conn.reply(t, hello, "", "")
		}},
		{name: "null payload", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			conn.reply(t, hello, "null", "")
		}},
		{name: "array payload", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			conn.reply(t, hello, `[1,2]`, "")
		}},
		{name: "string payload", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			conn.reply(t, hello, `"ready"`, "")
		}},
		{name: "wrong field type", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			conn.reply(t, hello, `{"discord":"yes"}`, "")
		}},
		{name: "malformed frame", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			conn.write(t, `{"id":`)
		}},
		{name: "disconnect", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			conn.conn.Close()
		}},
		{name: "close", act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {
			c.Close()
		}},
		{name: "timeout", short: true, act: func(t *testing.T, c *Client, conn *fakeBrokerConn, hello *Frame) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, sock := startFakeBrokerSocket(t)
			c := newTestClient(t, sock, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			if tc.short {
				ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
			}
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.connect(ctx) }()
			conn := fake.accept(t)
			hello := conn.expectHello(t)
			expectUnready(t, c, tc.name+" before the reply")
			tc.act(t, c, conn, hello)
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("%s: the handshake succeeded", tc.name)
				}
				t.Logf("case: %s: the handshake failed with %v", tc.name, err)
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: the handshake never finished", tc.name)
			}
			expectUnready(t, c, tc.name+" after the handshake")
			c.mu.Lock()
			cur := c.cur
			c.mu.Unlock()
			if cur != nil {
				t.Fatalf("%s: the failed socket stays installed", tc.name)
			}
			if tc.name != "disconnect" {
				conn.expectClosed(t)
			}
		})
	}
}

func readyClient(t *testing.T, c *Client, fake *fakeBrokerSocket, helloJSON string) (*fakeBrokerConn, Snapshot) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.connect(context.Background()) }()
	conn := fake.accept(t)
	conn.reply(t, conn.expectHello(t), helloJSON, "")
	if err := <-done; err != nil {
		t.Fatalf("connect: %v", err)
	}
	return conn, expectReady(t, c, helloJSON, "connect")
}

type callOutcome struct {
	err error
	out map[string]any
}

func goCall(c *Client, s Snapshot, ctx context.Context, cancellable bool) chan callOutcome {
	ch := make(chan callOutcome, 1)
	go func() {
		var out map[string]any
		var err error
		if cancellable {
			err = c.CallCancellableOn(ctx, s, OpDiscordCommandList, DiscordCommandListRequest{}, &out)
		} else {
			err = c.CallOn(ctx, s, OpDiscordSend, DiscordSendRequest{ChannelID: "1", Content: "x"}, &out)
		}
		ch <- callOutcome{err: err, out: out}
	}()
	return ch
}

func waitOutcome(t *testing.T, ch chan callOutcome, desc string) callOutcome {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: the call never returned", desc)
		return callOutcome{}
	}
}

func TestNotifyBrokerDisconnectReleasesOnlyItsOwnWaiters(t *testing.T) {
	fake, sock := startFakeBrokerSocket(t)
	c := newTestClient(t, sock, nil)
	conn1, snap1 := readyClient(t, c, fake, helloReadyV1)
	c.mu.Lock()
	cc1 := c.cur
	c.mu.Unlock()

	old := goCall(c, snap1, context.Background(), false)
	if fr := conn1.next(t); fr.Op != OpDiscordSend {
		t.Fatalf("first socket frame = %s", fr.Op)
	}
	conn1.conn.Close()
	o := waitOutcome(t, old, "the waiter on the closed socket")
	if !errors.Is(o.err, ErrConnectionLost) || !errors.Is(o.err, ErrBrokerUnavailable) {
		t.Fatalf("waiter on the closed socket = %v, want a connection-lost transport error", o.err)
	}
	waitUnready(t, c, "after the first socket closed")
	t.Log("case: the socket closed with a request in flight: its waiter finished with a connection-lost transport error")

	conn2, snap2 := readyClient(t, c, fake, helloReadyV2)
	if err := c.CallOn(context.Background(), snap1, OpDiscordSend, DiscordSendRequest{ChannelID: "1", Content: "x"}, nil); !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("a call pinned to the closed selection = %v, want connection lost", err)
	}
	if c.Current(snap1) || !c.Current(snap2) {
		t.Fatal("the selection currency is wrong after the replacement")
	}
	fresh := goCall(c, snap2, context.Background(), false)
	req := conn2.next(t)
	if req.Op != OpDiscordSend {
		t.Fatalf("replacement frame = %s, want only the new call", req.Op)
	}
	c.detach(cc1)
	select {
	case o := <-fresh:
		t.Fatalf("the old socket cleanup released a replacement call: %v", o.err)
	case <-time.After(100 * time.Millisecond):
	}
	expectReady(t, c, helloReadyV2, "after a late cleanup of the old socket")
	conn2.reply(t, req, `{"id":"7"}`, "")
	if o := waitOutcome(t, fresh, "the replacement call"); o.err != nil || o.out["id"] != "7" {
		t.Fatalf("replacement call = %v %v", o.out, o.err)
	}
	t.Log("case: a late cleanup of the old socket left the replacement ready and its pending call answered by the replacement")
}

func TestNotifyBrokerLateHelloCannotPublishForItsReplacement(t *testing.T) {
	fake, sock := startFakeBrokerSocket(t)
	c := newTestClient(t, sock, nil)
	gate := make(chan struct{})
	reached := make(chan struct{})
	var once sync.Once
	c.beforeHelloPublish = func() {
		first := false
		once.Do(func() { first = true })
		if first {
			close(reached)
			<-gate
		}
	}
	first := make(chan error, 1)
	go func() { first <- c.connect(context.Background()) }()
	conn1 := fake.accept(t)
	conn1.reply(t, conn1.expectHello(t), helloReadyV1, "")
	<-reached
	conn1.conn.Close()
	waitInstalledCleared(t, c)

	second := make(chan error, 1)
	go func() { second <- c.connect(context.Background()) }()
	conn2 := fake.accept(t)
	hello2 := conn2.expectHello(t)
	close(gate)
	if err := <-first; !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("late handshake = %v, want connection lost", err)
	}
	expectUnready(t, c, "after the late first handshake while the replacement hello is held")
	conn2.reply(t, hello2, helloReadyV2, "")
	if err := <-second; err != nil {
		t.Fatalf("replacement handshake = %v", err)
	}
	expectReady(t, c, helloReadyV2, "replacement")
	t.Log("case: a first handshake decoded before its socket closed did not publish after a replacement was installed; the replacement published its own reply")
}

func waitInstalledCleared(t *testing.T, c *Client) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		cur := c.cur
		c.mu.Unlock()
		if cur == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the closed socket was never detached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNotifyBrokerRefreshPublishesOnlyForItsReadyConnection(t *testing.T) {
	fake, sock := startFakeBrokerSocket(t)
	c := newTestClient(t, sock, nil)
	conn1, snap1 := readyClient(t, c, fake, helloAllOff)

	type refreshOutcome struct {
		s   Snapshot
		err error
	}
	refresh := func(s Snapshot) chan refreshOutcome {
		ch := make(chan refreshOutcome, 1)
		go func() {
			r, err := c.RefreshHello(context.Background(), s)
			ch <- refreshOutcome{r, err}
		}()
		return ch
	}

	r1 := refresh(snap1)
	f1 := conn1.expectHello(t)
	r2 := refresh(snap1)
	f2 := conn1.expectHello(t)
	conn1.reply(t, f2, `{"discord_user_id":"new","discord":true}`, "")
	if o := <-r2; o.err != nil || o.s.Hello.DiscordUserID != "new" {
		t.Fatalf("second refresh = %+v %v", o.s.Hello, o.err)
	}
	conn1.reply(t, f1, `{"discord_user_id":"old","discord":true}`, "")
	if o := <-r1; o.err != nil || o.s.Hello.DiscordUserID != "new" {
		t.Fatalf("out-of-order first refresh = %+v %v, want the newer response kept", o.s.Hello, o.err)
	}
	expectReady(t, c, `{"discord_user_id":"new","discord":true}`, "after out-of-order refreshes")
	t.Log("case: two refreshes answered out of order: the newer response stays published")

	r3 := refresh(snap1)
	conn1.reply(t, conn1.expectHello(t), "", "broker busy")
	if o := <-r3; o.err == nil || o.s.Hello.DiscordUserID != "new" || !o.s.Ready() {
		t.Fatalf("failed refresh = %+v %v, want the last valid response kept", o.s, o.err)
	}
	expectReady(t, c, `{"discord_user_id":"new","discord":true}`, "after a failed refresh")
	t.Log("case: a refresh error keeps the last valid response while its connection stays ready")

	gate := make(chan struct{})
	reached := make(chan struct{})
	var once sync.Once
	c.beforeHelloPublish = func() {
		first := false
		once.Do(func() { first = true })
		if first {
			close(reached)
			<-gate
		}
	}
	r4 := refresh(c.Snapshot())
	conn1.reply(t, conn1.expectHello(t), `{"discord_user_id":"late","discord":true}`, "")
	<-reached
	conn1.conn.Close()
	waitInstalledCleared(t, c)
	second := make(chan error, 1)
	go func() { second <- c.connect(context.Background()) }()
	conn2 := fake.accept(t)
	conn2.reply(t, conn2.expectHello(t), helloReadyV2, "")
	if err := <-second; err != nil {
		t.Fatalf("replacement handshake = %v", err)
	}
	close(gate)
	if o := <-r4; !errors.Is(o.err, ErrConnectionLost) || o.s.Ready() {
		t.Fatalf("late refresh = %+v %v, want connection lost", o.s, o.err)
	}
	expectReady(t, c, helloReadyV2, "after a late refresh from the closed socket")
	if _, err := c.RefreshHello(context.Background(), snap1); !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("a refresh pinned to the closed selection = %v, want connection lost", err)
	}
	conn2.expectQuiet(t, 100*time.Millisecond)
	t.Log("case: a refresh decoded before its socket closed did not publish over the replacement; a refresh pinned to the closed selection sent nothing")
}

func TestNotifyBrokerCloseWinsAgainstALateDial(t *testing.T) {
	fake, sock := startFakeBrokerSocket(t)
	c := newTestClient(t, sock, nil)
	gate := make(chan struct{})
	reached := make(chan struct{})
	c.afterDial = func() {
		close(reached)
		<-gate
	}
	done := make(chan error, 1)
	go func() { done <- c.connect(context.Background()) }()
	conn := fake.accept(t)
	<-reached
	c.Close()
	close(gate)
	if err := <-done; !errors.Is(err, ErrBrokerUnavailable) {
		t.Fatalf("a dial that finished after Close = %v, want the broker unavailable", err)
	}
	conn.expectClosed(t)
	expectUnready(t, c, "after Close won against a late dial")
	t.Log("case: Close ran while a dial was finishing: the new socket was closed without a hello and the client stays unready")
}

func TestNotifyBrokerCancelGoesToTheOwningSocket(t *testing.T) {
	fake, sock := startFakeBrokerSocket(t)
	c := newTestClient(t, sock, nil)
	conn1, snap1 := readyClient(t, c, fake, helloReadyV1)
	ctx, cancel := context.WithCancel(context.Background())
	call := goCall(c, snap1, ctx, true)
	req := conn1.next(t)
	cancel()
	if o := waitOutcome(t, call, "the cancelled call"); !errors.Is(o.err, context.Canceled) {
		t.Fatalf("cancelled call = %v", o.err)
	}
	fr := conn1.next(t)
	if fr.Type != FrameCancel || fr.ID != req.ID {
		t.Fatalf("frame after cancel = %s id %d, want a cancel for %d", fr.Type, fr.ID, req.ID)
	}
	t.Log("case: a cancelled command request sent its cancel frame on the socket that carries it")

	conn1.conn.Close()
	waitUnready(t, c, "after the first socket closed")
	conn2, snap2 := readyClient(t, c, fake, helloReadyV2)
	ctx2, cancel2 := context.WithCancel(context.Background())
	call2 := goCall(c, snap2, ctx2, true)
	conn2.next(t)
	cancel2()
	waitOutcome(t, call2, "the cancelled call on a broker without cancel.v1")
	conn2.expectQuiet(t, 200*time.Millisecond)
	t.Log("case: a broker connection that does not advertise cancel.v1 received no cancel frame")
}
