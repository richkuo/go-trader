package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	hlChannelFDEnv       = "GO_TRADER_HL_CHANNEL_FD"
	hlChannelVersion     = 1
	hlChannelMaxLine     = 4 << 10
	hlChannelMaxPlan     = 64
	hlChannelMaxBatch    = 1000
	hlChannelMaxPermits  = 256
	hlChannelDetailBytes = 400
	hlChannelDrainWait   = 500 * time.Millisecond
	hlChannelAdmitWait   = 12 * time.Second
	hlChannelWriteWait   = 2 * time.Second

	hlChildKindInfo     = "info"
	hlChildKindExchange = "exchange"

	hlOfficialMainnetHost = "https://api.hyperliquid.xyz"
	hlOfficialTestnetHost = "https://api.hyperliquid-testnet.xyz"
)

type hlChildOp struct {
	id       string
	bound    int
	recorded atomic.Bool
}

type hlChildClass struct {
	name  string
	read  feedRestReason
	fills feedRestReason
	order feedRestReason
	bound int
	entry bool
}

const (
	hlChildRead          = "read"
	hlChildTool          = "tool"
	hlChildWallet        = "wallet"
	hlChildEntry         = "entry"
	hlChildClose         = "close"
	hlChildStop          = "stop"
	hlChildCancel        = "cancel"
	hlChildOpenOrders    = "open_orders"
	hlChildLimitStatus   = "limit_status"
	hlChildEntryRecovery = "entry_recovery"
	hlChildQuoteRead     = "quote_read"
)

var hlChildClasses = map[string]hlChildClass{
	hlChildRead:          {read: feedRestHLPythonRead, fills: feedRestHLPythonRead, order: feedRestHLPythonRead},
	hlChildTool:          {read: feedRestHLTool, fills: feedRestHLTool, order: feedRestHLTool},
	hlChildWallet:        {read: feedRestHLWalletCheck, fills: feedRestHLWalletCheck, order: feedRestHLWalletCheck},
	hlChildEntry:         {read: feedRestHLSignedEntry, fills: feedRestHLFeeLookup, order: feedRestHLSignedEntry, bound: 400, entry: true},
	hlChildClose:         {read: feedRestHLSignedClose, fills: feedRestHLCloseFills, order: feedRestHLSignedClose, bound: 600},
	hlChildStop:          {read: feedRestHLSignedStop, fills: feedRestHLCloseFills, order: feedRestHLSignedStop, bound: 600},
	hlChildCancel:        {read: feedRestHLSignedCancel, fills: feedRestHLCloseFills, order: feedRestHLSignedCancel, bound: 200},
	hlChildOpenOrders:    {read: feedRestHLOpenOrders, fills: feedRestHLOpenOrders, order: feedRestHLPythonRead, bound: 200},
	hlChildLimitStatus:   {read: feedRestHLLimitStatus, fills: feedRestHLLimitStatus, order: feedRestHLPythonRead},
	hlChildEntryRecovery: {read: feedRestHLEntryRecovery, fills: feedRestHLEntryRecovery, order: feedRestHLPythonRead, bound: 400},
	hlChildQuoteRead:     {read: feedRestHLQuoteRead, fills: feedRestHLQuoteRead, order: feedRestHLPythonRead},
}

func hlChildClassNamed(name string) hlChildClass {
	c, ok := hlChildClasses[name]
	if !ok {
		name = hlChildRead
		c = hlChildClasses[name]
	}
	c.name = name
	return c
}

func hlChildReadClass(reason feedRestReason) hlChildClass {
	c := hlChildClass{name: string(reason), read: reason, fills: reason, order: feedRestHLPythonRead}
	if feedMustSendReason(string(reason)) {
		c.bound = 400
	}
	return c
}

func (c hlChildClass) mandatory() bool { return feedMustSendReason(string(c.read)) }

func hlChildSideEffectClass(script string, args []string) hlChildClass {
	if venueCloseScript(script) {
		return hlChildClassNamed(hlChildClose)
	}
	has := func(flag string) bool { return slices.Contains(args, flag) }
	prefixed := func(flag string) bool {
		return slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, flag) })
	}
	switch {
	case has("--update-stop-loss"), has("--sync-protection"):
		return hlChildClassNamed(hlChildStop)
	case has("--cancel-order"), has("--quote-cancel"):
		return hlChildClassNamed(hlChildCancel)
	case has("--list-open-order-oids"):
		return hlChildClassNamed(hlChildOpenOrders)
	case has("--limit-status"):
		return hlChildClassNamed(hlChildLimitStatus)
	case has("--execute") && (has("--close-full-position") || prefixed("--close-mode=") || hlArgPositive(args, "--prev-pos-qty=")):
		return hlChildClassNamed(hlChildClose)
	case has("--quote-place") && has("--role="+quoteRoleStop):
		return hlChildClassNamed(hlChildStop)
	case has("--quote-place") && has("--reduce-only"):
		return hlChildClassNamed(hlChildClose)
	case has("--execute"), has("--limit-open"), has("--quote-place"):
		return hlChildClassNamed(hlChildEntry)
	}
	return hlChildClassNamed(hlChildRead)
}

func hlArgPositive(args []string, prefix string) bool {
	for _, a := range args {
		if text, ok := strings.CutPrefix(a, prefix); ok {
			v, err := strconv.ParseFloat(text, 64)
			return err == nil && v > 0
		}
	}
	return false
}

type hlChildClassCtxKey struct{}

func withHLChildClass(ctx context.Context, c hlChildClass) context.Context {
	return context.WithValue(ctx, hlChildClassCtxKey{}, c)
}

func hlChildClassFrom(ctx context.Context) hlChildClass {
	if c, ok := ctx.Value(hlChildClassCtxKey{}).(hlChildClass); ok {
		return c
	}
	return hlChildClassNamed(hlChildRead)
}

type hlChannelRequest struct {
	ID         int64              `json:"id"`
	Msg        string             `json:"m"`
	Version    int                `json:"v,omitempty"`
	Operation  string             `json:"operation,omitempty"`
	Script     string             `json:"script,omitempty"`
	Host       string             `json:"host,omitempty"`
	Kind       string             `json:"kind,omitempty"`
	Type       string             `json:"type,omitempty"`
	Interval   string             `json:"interval,omitempty"`
	StartMs    int64              `json:"start,omitempty"`
	EndMs      int64              `json:"end,omitempty"`
	ReduceOnly bool               `json:"reduce_only,omitempty"`
	Trigger    bool               `json:"trigger,omitempty"`
	Batch      int                `json:"n,omitempty"`
	Permit     int64              `json:"permit,omitempty"`
	Status     int                `json:"status,omitempty"`
	RetryAfter string             `json:"retry_after,omitempty"`
	Rows       int                `json:"rows,omitempty"`
	Plan       []hlChannelRequest `json:"plan,omitempty"`
}

type hlChannelReply struct {
	ID          int64    `json:"id"`
	OK          bool     `json:"ok"`
	Version     int      `json:"v,omitempty"`
	State       string   `json:"state,omitempty"`
	Hosts       []string `json:"hosts,omitempty"`
	Mandatory   bool     `json:"mandatory,omitempty"`
	AfterEntry  bool     `json:"after_entry,omitempty"`
	Permit      int64    `json:"permit,omitempty"`
	Cause       string   `json:"cause,omitempty"`
	Detail      string   `json:"detail,omitempty"`
	PausedUntil int64    `json:"paused_until_ms,omitempty"`
	Retry       bool     `json:"retry,omitempty"`
}

func (m *hlChannelRequest) issue() string {
	for _, text := range []string{m.Operation, m.Script, m.Host, m.Kind, m.Type, m.Interval} {
		if len(text) > 200 || strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return "a field is too long or holds control characters"
		}
	}
	if m.Batch < 0 || m.Batch > hlChannelMaxBatch || m.Status < 0 || m.Status > 999 || len(m.Plan) > hlChannelMaxPlan || m.Rows < -1 || m.Rows > 10_000_000 {
		return "a number is outside its range"
	}
	return ""
}

func hlMeteredHosts() []string {
	var out []string
	for _, h := range []string{hlMainnetURL, hlTestnetURL, hlOfficialMainnetHost, hlOfficialTestnetHost} {
		if h = feedHostOf(h); !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

type hlOpenChildPermit struct {
	permit *feedRequestPermit
	batch  int
	bound  int
}

type hlReservedChildPermit struct {
	key    string
	permit *feedRequestPermit
}

type hlChildChannel struct {
	conn  net.Conn
	class hlChildClass
	op    *hlChildOp
	tool  bool

	mu       sync.Mutex
	next     int64
	open     map[int64]hlOpenChildPermit
	reserved []hlReservedChildPermit
	entered  bool
	bye      bool
	faulted  string
	done     chan struct{}
}

func newHLChildChannel(conn net.Conn, class hlChildClass) *hlChildChannel {
	return &hlChildChannel{conn: conn, class: class, op: &hlChildOp{id: feedRandomID(8), bound: class.bound}, open: map[int64]hlOpenChildPermit{}, done: make(chan struct{})}
}

func openHLChildChannel(ctx context.Context) (*hlChildChannel, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, fmt.Errorf("open the Hyperliquid request channel: %w", err)
	}
	parent, child := os.NewFile(uintptr(fds[0]), "hl-channel-parent"), os.NewFile(uintptr(fds[1]), "hl-channel-child")
	conn, err := net.FileConn(parent)
	parent.Close()
	if err != nil {
		child.Close()
		return nil, nil, fmt.Errorf("open the Hyperliquid request channel: %w", err)
	}
	return newHLChildChannel(conn, hlChildClassFrom(ctx)), child, nil
}

func attachHLChildChannel(ctx context.Context, cmd *exec.Cmd) (*hlChildChannel, *os.File) {
	if !hlWeight.participates() {
		return nil, nil
	}
	c, end, err := openHLChildChannel(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[hl-channel] WARN: %v\n", err)
		if !hlWeight.shared() {
			return nil, nil
		}
		if cmd.Env == nil {
			cmd.Env = os.Environ()
		}
		cmd.Env = append(cmd.Env, hlChannelFDEnv+"=-1")
		return nil, nil
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, end)
	cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%d", hlChannelFDEnv, 2+len(cmd.ExtraFiles)))
	go c.serve()
	return c, end
}

func (c *hlChildChannel) serve() {
	defer close(c.done)
	reader := bufio.NewReaderSize(c.conn, hlChannelMaxLine)
	for {
		line, err := reader.ReadSlice('\n')
		if err != nil {
			c.mu.Lock()
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, syscall.ECONNRESET) {
				c.faulted = "the child sent an unreadable message"
			} else if len(line) > 0 {
				c.faulted = "the child sent an incomplete message"
			}
			c.mu.Unlock()
			c.conn.Close()
			return
		}
		if why := c.handle(line); why != "" {
			c.mu.Lock()
			c.faulted = why
			c.mu.Unlock()
			fmt.Fprintf(os.Stderr, "[hl-channel] WARN: operation=%s closed: %s\n", c.class.name, why)
			c.conn.Close()
			return
		}
	}
}

func (c *hlChildChannel) reply(r hlChannelReply) string {
	r.Detail = hlChannelDetail(r.Detail)
	data, err := json.Marshal(r)
	if err != nil {
		return err.Error()
	}
	c.conn.SetWriteDeadline(time.Now().Add(hlChannelWriteWait))
	if _, err := c.conn.Write(append(data, '\n')); err != nil && !errors.Is(err, syscall.EPIPE) {
		return "the reply could not be written"
	}
	return ""
}

func hlChannelDetail(text string) string {
	text = redactHLKeyLike(text)
	if len(text) > hlChannelDetailBytes {
		text = strings.ToValidUTF8(text[:hlChannelDetailBytes], "")
	}
	return text
}

func (c *hlChildChannel) handle(line []byte) string {
	var m hlChannelRequest
	if err := json.Unmarshal(line, &m); err != nil {
		return "the child sent malformed JSON"
	}
	if why := m.issue(); why != "" {
		return why
	}
	switch m.Msg {
	case "hello":
		if m.Version != hlChannelVersion {
			return fmt.Sprintf("the child speaks protocol %d, not %d", m.Version, hlChannelVersion)
		}
		if c.tool {
			hlWeight.setKind("tool:" + filepath.Base(m.Script))
			c.class = hlToolClass(m.Operation, m.Script)
			c.op.bound = c.class.bound
		}
		state := "none"
		if hlWeight.shared() {
			state = "shared"
		}
		return c.reply(hlChannelReply{ID: m.ID, OK: true, Version: hlChannelVersion, State: state, Hosts: hlMeteredHosts(), Mandatory: c.class.mandatory(), AfterEntry: c.class.entry})
	case "admit":
		return c.reply(c.admit(m))
	case "preflight":
		return c.reply(c.preflight(m))
	case "done":
		c.finishPermit(m)
		return ""
	case "uncovered":
		r := c.admit(hlChannelRequest{ID: m.ID, Host: m.Host, Kind: hlChildKindInfo, Type: "uncovered"})
		if r.OK && r.Permit != 0 {
			c.finishPermit(hlChannelRequest{Permit: r.Permit})
		}
		return c.reply(r)
	case "bye":
		c.mu.Lock()
		c.bye = true
		c.mu.Unlock()
		return ""
	}
	return "the child sent an unknown message"
}

func hlToolClass(operation, script string) hlChildClass {
	switch filepath.Base(script) {
	case filepath.Base(hyperliquidCheckScript), filepath.Base(hyperliquidLiveCloseScript):
		switch operation {
		case hlChildClose, hlChildStop, hlChildCancel, hlChildEntry, hlChildOpenOrders, hlChildLimitStatus, hlChildEntryRecovery, hlChildQuoteRead:
			return hlChildClassNamed(operation)
		}
	}
	return hlChildClassNamed(hlChildTool)
}

func (c *hlChildChannel) reasonFor(m hlChannelRequest) feedRestReason {
	c.mu.Lock()
	entered := c.entered
	c.mu.Unlock()
	if m.Kind != hlChildKindExchange {
		switch {
		case hlFillsRequest(m.Type):
			return c.class.fills
		case c.class.entry && entered:
			return feedRestHLSignedStop
		}
		return c.class.read
	}
	protective := c.class.entry || feedActionReason(string(c.class.order))
	switch m.Type {
	case "cancel", "cancelByCloid":
		if c.class.entry && !entered {
			return c.class.order
		}
		if protective {
			return feedRestHLSignedCancel
		}
	case "order":
		if c.class.entry && m.ReduceOnly && m.Trigger {
			return feedRestHLSignedStop
		}
	}
	return c.class.order
}

func hlFillsRequest(reqType string) bool {
	return reqType == "userFillsByTime" || reqType == "userFills"
}

func (c *hlChildChannel) price(m hlChannelRequest) (string, int) {
	if m.Kind == hlChildKindExchange {
		return hlExchangeWeightType, max(m.Batch, 0)
	}
	bound, err := -1, error(nil)
	switch m.Type {
	case "candleSnapshot":
		bound, err = hlCandleRowBound(m.Interval, m.StartMs, m.EndMs)
	case "fundingHistory":
		if m.EndMs > 0 {
			bound, err = hlFundingRowBound(m.StartMs, m.EndMs)
		}
	}
	if err != nil {
		bound = -1
	}
	return m.Type, bound
}

func hlReservedKey(host, reqType string, reason feedRestReason) string {
	return host + "\x00" + reqType + "\x00" + string(reason)
}

func (c *hlChildChannel) acquire(m hlChannelRequest) (*feedRequestPermit, string, error) {
	host := feedHostOf(m.Host)
	if !slices.Contains(hlMeteredHosts(), host) || m.Kind != hlChildKindInfo && m.Kind != hlChildKindExchange {
		return nil, "", fmt.Errorf("the request names no Hyperliquid endpoint")
	}
	reason := c.reasonFor(m)
	reqType, rows := c.price(m)
	key := hlReservedKey(host, reqType, reason)
	ctx, cancel := context.WithTimeout(context.Background(), hlChannelAdmitWait)
	defer cancel()
	ctx = withFeedInput(withFeedReason(withFeedLedger(ctx, hlWeight.childLedger()), string(reason)), string(reason))
	if c.op.bound > 0 && feedMustSendReason(string(reason)) {
		ctx = context.WithValue(ctx, feedOpCtxKey{}, c.op)
	}
	permit, err := feedBudgetAcquireBounded(ctx, host, reqType, rows)
	return permit, key, err
}

func (c *hlChildChannel) refusal(id int64, err error) hlChannelReply {
	r := hlChannelReply{ID: id, Cause: "refused", Detail: err.Error()}
	var paused *feedHostPausedError
	switch {
	case errors.As(err, &paused):
		r.Cause, r.PausedUntil = "host_paused", paused.Until.UnixMilli()
	case feedWeightRefusalCause(err) != "":
		r.Cause = feedWeightRefusalCause(err)
	}
	return r
}

func (c *hlChildChannel) takeReserved(m hlChannelRequest) *feedRequestPermit {
	reqType, _ := c.price(m)
	key := hlReservedKey(feedHostOf(m.Host), reqType, c.reasonFor(m))
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, r := range c.reserved {
		if r.key == key {
			c.reserved = slices.Delete(c.reserved, i, i+1)
			return r.permit
		}
	}
	return nil
}

func (c *hlChildChannel) admit(m hlChannelRequest) hlChannelReply {
	if hlWeight.ensure() == nil {
		return hlChannelReply{ID: m.ID, OK: true}
	}
	c.mu.Lock()
	full := len(c.open) >= hlChannelMaxPermits
	c.mu.Unlock()
	if full {
		return hlChannelReply{ID: m.ID, Cause: "refused", Detail: "too many Hyperliquid requests of this program are open"}
	}
	permit := c.takeReserved(m)
	if permit == nil {
		var err error
		if permit, _, err = c.acquire(m); err != nil {
			r := c.refusal(m.ID, err)
			r.Retry = c.reasonFor(m) == feedRestHLFillHistory && feedWeightWaitable(feedWeightRefusalCause(err))
			return r
		}
	}
	if err := permit.beginSend(); err != nil {
		permit.closeOpen()
		return c.refusal(m.ID, err)
	}
	_, bound := c.price(m)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	c.open[c.next] = hlOpenChildPermit{permit: permit, batch: max(m.Batch, 0), bound: bound}
	if c.class.entry && m.Kind == hlChildKindExchange && m.Type == "order" && !(m.ReduceOnly && m.Trigger) {
		c.entered = true
	}
	return hlChannelReply{ID: m.ID, OK: true, Permit: c.next}
}

func (c *hlChildChannel) preflight(m hlChannelRequest) hlChannelReply {
	if hlWeight.ensure() == nil {
		return hlChannelReply{ID: m.ID, OK: true}
	}
	var got []hlReservedChildPermit
	for _, item := range m.Plan {
		err := fmt.Errorf("the plan is invalid: %s", item.issue())
		var permit *feedRequestPermit
		var key string
		if item.issue() == "" {
			permit, key, err = c.acquire(item)
		}
		if err != nil {
			for _, r := range got {
				r.permit.closeOpen()
			}
			return c.refusal(m.ID, err)
		}
		if permit != nil {
			got = append(got, hlReservedChildPermit{key: key, permit: permit})
		}
	}
	c.mu.Lock()
	c.reserved = append(c.reserved, got...)
	c.mu.Unlock()
	return hlChannelReply{ID: m.ID, OK: true}
}

func (c *hlChildChannel) finishPermit(m hlChannelRequest) {
	c.mu.Lock()
	p, ok := c.open[m.Permit]
	delete(c.open, m.Permit)
	c.mu.Unlock()
	if !ok {
		return
	}
	p.permit.finish(m.Status, m.RetryAfter)
	switch {
	case m.Status != 200:
	case p.permit.reqType == hlExchangeWeightType:
		p.permit.settle(p.batch)
	case hlInfoRowCap(p.permit.reqType) == 0:
		p.permit.settle(0)
	case m.Rows < 0:
		p.permit.retain()
	case p.bound >= 0 && m.Rows > p.permit.rowBound(p.bound), m.Rows > hlInfoRowCap(p.permit.reqType):
		p.permit.violation(max(p.bound, 0), m.Rows)
	default:
		p.permit.settle(m.Rows)
	}
	p.permit.closeOpen()
}

func (c *hlChildChannel) finish() {
	if c == nil {
		return
	}
	select {
	case <-c.done:
	case <-time.After(hlChannelDrainWait):
		c.conn.Close()
		select {
		case <-c.done:
		case <-time.After(2 * feedAuthorityOrdinaryWait):
		}
	}
	c.mu.Lock()
	open, reserved := c.open, c.reserved
	c.open, c.reserved = map[int64]hlOpenChildPermit{}, nil
	broken := c.faulted != "" || !c.bye
	c.mu.Unlock()
	for _, p := range open {
		p.permit.closeOpen()
	}
	for _, r := range reserved {
		r.permit.closeOpen()
	}
	if a := hlWeight.sharing(); a != nil {
		a.closeOp(c.op, broken)
	}
}

func (c *hlChildChannel) abort() {
	if c == nil {
		return
	}
	c.conn.Close()
	<-c.done
}

func runHLRequestHelper(args []string) int {
	if len(args) != 1 || args[0] != fmt.Sprintf("--protocol=%d", hlChannelVersion) {
		fmt.Fprintf(os.Stderr, "usage: go-trader %s --protocol=%d (started by shared_tools/hl_request_channel.py with its channel as standard input)\n", hlRequestHelperCommand, hlChannelVersion)
		return 2
	}
	conn, err := net.FileConn(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: standard input is not a request channel: %v\n", hlRequestHelperCommand, err)
		return 2
	}
	ch := newHLChildChannel(conn, hlChildClassNamed(hlChildTool))
	ch.tool = true
	go ch.serve()
	<-ch.done
	ch.finish()
	return 0
}

const hlRequestHelperCommand = "hl-request-helper"
