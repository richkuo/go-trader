package notifybroker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"trading-scheduler/internal/egresspolicy"
)

var (
	ErrBrokerUnavailable = errors.New("notification broker unavailable")
	ErrConnectionLost    = errors.New("the notification broker connection closed or was replaced")
	errNoFrameSent       = errors.New("no frame was sent")
)

func connectionLost() error {
	return fmt.Errorf("%w: %w", ErrBrokerUnavailable, ErrConnectionLost)
}

func noFrameSent(err error) error {
	return fmt.Errorf("%w: %w", errNoFrameSent, err)
}

type writeLock chan struct{}

func newWriteLock() writeLock { return make(writeLock, 1) }

func (l writeLock) Lock() { l <- struct{}{} }

func (l writeLock) Unlock() { <-l }

func (l writeLock) LockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		l.Unlock()
		return err
	}
	return nil
}

type CallError struct {
	Message string
	Detail  *ErrorDetail
}

func (e *CallError) Error() string {
	return e.Message
}

type EventHandler func(kind string, raw json.RawMessage)

type callResult struct {
	frame *Frame
	err   error
}

type clientConn struct {
	conn     net.Conn
	wmu      writeLock
	pending  map[uint64]chan callResult
	hello    HelloResponse
	helloSeq uint64
	ready    bool
	detached bool
}

type Snapshot struct {
	Hello HelloResponse
	conn  *clientConn
}

func (s Snapshot) Ready() bool {
	return s.conn != nil
}

type Client struct {
	socket    string
	brokerUID int
	events    []string
	onEvent   EventHandler

	mu         sync.Mutex
	cur        *clientConn
	nextID     uint64
	refreshSeq uint64
	closed     bool

	afterDial          func()
	beforeHelloPublish func()
}

func NewClient(socket string, brokerUID int, events []string, onEvent EventHandler) *Client {
	return &Client{
		socket:    socket,
		brokerUID: brokerUID,
		events:    append([]string(nil), events...),
		onEvent:   onEvent,
	}
}

func (c *Client) Start(ctx context.Context) error {
	err := c.connect(ctx)
	go c.maintain()
	return err
}

func copyHello(h HelloResponse) HelloResponse {
	h.Capabilities = append([]string(nil), h.Capabilities...)
	return h
}

func (c *Client) snapshotLocked(cc *clientConn) Snapshot {
	if c.closed || cc == nil || c.cur != cc || !cc.ready || cc.detached {
		return Snapshot{}
	}
	return Snapshot{Hello: copyHello(cc.hello), conn: cc}
}

func (c *Client) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked(c.cur)
}

func (c *Client) Current(s Snapshot) bool {
	if s.conn == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked(s.conn).Ready()
}

func (c *Client) Connected() bool {
	return c.Snapshot().Ready()
}

func decodeHello(raw json.RawMessage) (HelloResponse, error) {
	var hello HelloResponse
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return hello, errors.New("the broker hello reply has no payload")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return hello, errors.New("the broker hello reply is not an object")
	}
	if err := json.Unmarshal(trimmed, &hello); err != nil {
		return HelloResponse{}, fmt.Errorf("the broker hello reply is malformed: %v", err)
	}
	return hello, nil
}

func (c *Client) RefreshHello(ctx context.Context, s Snapshot) (Snapshot, error) {
	if s.conn == nil {
		return Snapshot{}, fmt.Errorf("%w: not connected", ErrBrokerUnavailable)
	}
	c.mu.Lock()
	c.refreshSeq++
	seq := c.refreshSeq
	c.mu.Unlock()
	raw, err := c.roundTrip(ctx, s.conn, true, false, OpHello, HelloRequest{})
	var hello HelloResponse
	if err == nil {
		hello, err = decodeHello(raw)
	}
	if err == nil && c.beforeHelloPublish != nil {
		c.beforeHelloPublish()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.snapshotLocked(s.conn)
	if !cur.Ready() {
		return Snapshot{}, connectionLost()
	}
	if err != nil {
		return cur, err
	}
	if seq > s.conn.helloSeq {
		s.conn.hello = hello
		s.conn.helloSeq = seq
	}
	return c.snapshotLocked(s.conn), nil
}

func (c *Client) detachLocked(cc *clientConn) map[uint64]chan callResult {
	if cc.detached {
		return nil
	}
	cc.detached = true
	cc.ready = false
	if c.cur == cc {
		c.cur = nil
	}
	pending := cc.pending
	cc.pending = nil
	return pending
}

func releaseDetached(cc *clientConn, pending map[uint64]chan callResult) {
	_ = cc.conn.Close()
	for _, ch := range pending {
		ch <- callResult{err: connectionLost()}
	}
}

func (c *Client) detach(cc *clientConn) {
	c.mu.Lock()
	pending := c.detachLocked(cc)
	c.mu.Unlock()
	releaseDetached(cc, pending)
}

func (c *Client) Close() {
	c.mu.Lock()
	c.closed = true
	cc := c.cur
	var pending map[uint64]chan callResult
	if cc != nil {
		pending = c.detachLocked(cc)
	}
	c.mu.Unlock()
	if cc != nil {
		releaseDetached(cc, pending)
	}
}

func (c *Client) connect(ctx context.Context) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBrokerUnavailable, err)
	}
	cred, err := egresspolicy.PeerCredentials(conn)
	if err != nil || cred.UID != c.brokerUID {
		conn.Close()
		if err == nil {
			err = fmt.Errorf("the broker socket is served by uid %d, not the broker uid %d", cred.UID, c.brokerUID)
		}
		return fmt.Errorf("%w: %v", ErrBrokerUnavailable, err)
	}
	if c.afterDial != nil {
		c.afterDial()
	}
	cc := &clientConn{conn: conn, wmu: newWriteLock(), pending: map[uint64]chan callResult{}}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		conn.Close()
		return fmt.Errorf("%w: the client is closed", ErrBrokerUnavailable)
	}
	if c.cur != nil {
		c.mu.Unlock()
		conn.Close()
		return fmt.Errorf("%w: another broker connection is open", ErrBrokerUnavailable)
	}
	c.cur = cc
	c.mu.Unlock()
	go c.readLoop(cc)
	raw, err := c.roundTrip(ctx, cc, false, false, OpHello, HelloRequest{Events: c.events})
	var hello HelloResponse
	if err == nil {
		hello, err = decodeHello(raw)
	}
	if err != nil {
		c.detach(cc)
		return err
	}
	if c.beforeHelloPublish != nil {
		c.beforeHelloPublish()
	}
	c.mu.Lock()
	if c.closed || c.cur != cc || cc.detached || ctx.Err() != nil {
		pending := c.detachLocked(cc)
		c.mu.Unlock()
		releaseDetached(cc, pending)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return connectionLost()
	}
	cc.hello = hello
	cc.ready = true
	c.mu.Unlock()
	return nil
}

func (c *Client) maintain() {
	backoff := time.Second
	for {
		c.mu.Lock()
		cur := c.cur
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return
		}
		if cur != nil {
			time.Sleep(time.Second)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := c.connect(ctx)
		cancel()
		if err == nil {
			backoff = time.Second
			continue
		}
		time.Sleep(backoff)
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (c *Client) readLoop(cc *clientConn) {
	r := bufio.NewReaderSize(cc.conn, 64<<10)
	for {
		f, err := readFrame(r)
		if err != nil {
			break
		}
		switch f.Type {
		case FrameResponse:
			c.mu.Lock()
			ch := cc.pending[f.ID]
			delete(cc.pending, f.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- callResult{frame: f}
			}
		case FrameEvent:
			if f.ID != 0 || c.onEvent == nil {
				continue
			}
			subscribed := false
			for _, k := range c.events {
				if k == f.Op {
					subscribed = true
				}
			}
			if subscribed {
				go c.onEvent(f.Op, f.Payload)
			}
		}
	}
	c.detach(cc)
}

func decodeOut(raw json.RawMessage, out any) error {
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *Client) Call(ctx context.Context, op string, req any, out any) error {
	s := c.Snapshot()
	if !s.Ready() {
		return fmt.Errorf("%w: not connected", ErrBrokerUnavailable)
	}
	return c.CallOn(ctx, s, op, req, out)
}

func (c *Client) CallOn(ctx context.Context, s Snapshot, op string, req any, out any) error {
	return c.callOn(ctx, s, op, req, out, false)
}

func (c *Client) CallCancellableOn(ctx context.Context, s Snapshot, op string, req any, out any) error {
	return c.callOn(ctx, s, op, req, out, true)
}

func (c *Client) callOn(ctx context.Context, s Snapshot, op string, req any, out any, cancellable bool) error {
	if s.conn == nil {
		return fmt.Errorf("%w: not connected", ErrBrokerUnavailable)
	}
	raw, err := c.roundTrip(ctx, s.conn, true, cancellable, op, req)
	if err != nil {
		return err
	}
	return decodeOut(raw, out)
}

func (c *Client) sendCancel(cc *clientConn, id uint64) {
	c.mu.Lock()
	supported := c.snapshotLocked(cc).Ready() && cc.hello.Has(CapabilityCancel)
	c.mu.Unlock()
	if !supported {
		return
	}
	data, err := encodeFrame(&Frame{ID: id, Type: FrameCancel})
	if err != nil {
		return
	}
	cc.wmu.Lock()
	_ = cc.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, _ = cc.conn.Write(data)
	cc.wmu.Unlock()
}

func (c *Client) roundTrip(ctx context.Context, cc *clientConn, requireReady, cancellable bool, op string, req any) (json.RawMessage, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, noFrameSent(err)
	}
	c.mu.Lock()
	if c.closed || c.cur != cc || cc.detached || (requireReady && !cc.ready) {
		c.mu.Unlock()
		return nil, noFrameSent(connectionLost())
	}
	c.nextID++
	id := c.nextID
	ch := make(chan callResult, 1)
	cc.pending[id] = ch
	c.mu.Unlock()
	data, err := encodeFrame(&Frame{ID: id, Type: FrameRequest, Op: op, Payload: payload})
	if err != nil {
		c.mu.Lock()
		delete(cc.pending, id)
		c.mu.Unlock()
		return nil, noFrameSent(err)
	}
	if ctxErr := cc.wmu.LockContext(ctx); ctxErr != nil {
		c.mu.Lock()
		delete(cc.pending, id)
		c.mu.Unlock()
		return nil, noFrameSent(ctxErr)
	}
	_ = cc.conn.SetWriteDeadline(time.Now().Add(requestTimeout))
	written, err := cc.conn.Write(data)
	cc.wmu.Unlock()
	if err != nil {
		c.detach(cc)
		lost := fmt.Errorf("%w: %w: %v", ErrBrokerUnavailable, ErrConnectionLost, err)
		if written == 0 {
			return nil, noFrameSent(lost)
		}
		return nil, lost
	}
	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		if res.frame.Error != "" {
			return nil, &CallError{Message: res.frame.Error, Detail: res.frame.ErrorDetail}
		}
		return res.frame.Payload, nil
	case <-ctx.Done():
		c.mu.Lock()
		_, inFlight := cc.pending[id]
		delete(cc.pending, id)
		c.mu.Unlock()
		if cancellable && inFlight {
			c.sendCancel(cc, id)
		}
		return nil, ctx.Err()
	}
}
