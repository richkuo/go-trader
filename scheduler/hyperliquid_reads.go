package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	hlReadsPython = "python"
	hlReadsGo     = "go"
	hlReadsMixed  = "mixed"

	hlReadExceptionScript  = "custom_script"
	hlReadExceptionAccount = "account_address_unset"
)

type HyperliquidClientConfig struct {
	Reads  string `json:"reads,omitempty"`
	Orders string `json:"orders,omitempty"`
}

func hyperliquidClientReads(cfg *Config) string {
	if cfg == nil || cfg.HyperliquidClient == nil || cfg.HyperliquidClient.Reads != hlReadsGo {
		return hlReadsPython
	}
	return hlReadsGo
}

func hyperliquidClientOrders(cfg *Config) string {
	if hyperliquidClientReads(cfg) != hlReadsGo || cfg.HyperliquidClient.Orders != hlReadsGo {
		return hlReadsPython
	}
	return hlReadsGo
}

func validateHyperliquidClientJSON(data []byte) []string {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return nil
	}
	keys := make([]string, 0, len(root))
	for key := range root {
		if strings.EqualFold(key, "hyperliquid_client") {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var errs []string
	for _, key := range keys {
		if key != "hyperliquid_client" {
			errs = append(errs, fmt.Sprintf("unknown root key %q (did you mean hyperliquid_client?)", key))
			continue
		}
		raw := root[key]
		if string(bytes.TrimSpace(raw)) == "null" {
			continue
		}
		var block map[string]json.RawMessage
		if err := json.Unmarshal(raw, &block); err != nil {
			errs = append(errs, "hyperliquid_client must be an object with the fields reads and orders")
			continue
		}
		modes := map[string]string{}
		for _, field := range sortedStringKeys(block) {
			switch field {
			case "reads", "orders":
				var mode string
				if err := json.Unmarshal(block[field], &mode); err != nil || (mode != hlReadsPython && mode != hlReadsGo) {
					errs = append(errs, fmt.Sprintf("hyperliquid_client.%s must be %q or %q, got %s", field, hlReadsPython, hlReadsGo, string(block[field])))
					continue
				}
				modes[field] = mode
			default:
				errs = append(errs, fmt.Sprintf("hyperliquid_client: unknown field %q (allowed fields: reads, orders)", field))
			}
		}
		if modes["orders"] == hlReadsGo && modes["reads"] != hlReadsGo {
			errs = append(errs, `hyperliquid_client.orders "go" needs hyperliquid_client.reads "go"`)
		}
	}
	return errs
}

type hlReadSelection struct {
	Mode       string
	Orders     string
	Generation int64
}

var (
	hlReadSelectionState atomic.Pointer[hlReadSelection]
	hlReadPublishMu      sync.Mutex
	hlReadNow            = time.Now
)

func currentHLReadSelection() hlReadSelection {
	if sel := hlReadSelectionState.Load(); sel != nil {
		return *sel
	}
	return hlReadSelection{Mode: hlReadsPython, Orders: hlReadsPython}
}

func publishHLReadSelection(cfg *Config) hlReadSelection {
	hlReadPublishMu.Lock()
	defer hlReadPublishMu.Unlock()
	mode, orders := hyperliquidClientReads(cfg), hyperliquidClientOrders(cfg)
	cur := hlReadSelectionState.Load()
	if cur != nil && cur.Mode == mode && (cur.Orders == orders || cur.Orders == "" && orders == hlReadsPython) {
		return *cur
	}
	next := hlReadSelection{Mode: mode, Orders: orders, Generation: 1}
	if cur != nil {
		next.Generation = cur.Generation + 1
	}
	hlReadSelectionState.Store(&next)
	return next
}

type hlReadException struct {
	Code      string `json:"code"`
	Script    string `json:"script,omitempty"`
	FirstSeen string `json:"first_seen,omitempty"`
}

var hlReadExceptions = struct {
	sync.Mutex
	seen map[hlReadException]string
}{seen: map[hlReadException]string{}}

func noteHLReadException(code, script string) {
	key := hlReadException{Code: code, Script: script}
	hlReadExceptions.Lock()
	_, known := hlReadExceptions.seen[key]
	if !known {
		hlReadExceptions.seen[key] = time.Now().UTC().Format(time.RFC3339)
	}
	hlReadExceptions.Unlock()
	if !known {
		fmt.Fprintf(os.Stderr, "[hl-reads] exception=%s script=%s engine=python\n", code, script)
	}
}

func hlReadScriptCustom(script string) bool {
	return filepath.Clean(strings.TrimSpace(script)) != hyperliquidCheckScript
}

func selectHLRead(script string, account bool) (hlReadSelection, bool) {
	sel := currentHLReadSelection()
	if sel.Mode != hlReadsGo {
		return sel, false
	}
	script = strings.TrimSpace(script)
	if hlReadScriptCustom(script) {
		noteHLReadException(hlReadExceptionScript, script)
		return sel, false
	}
	return sel, !account || hlReadAccountReady(script)
}

func selectHLBuiltinRead(script string, account bool) (hlReadSelection, bool) {
	sel := currentHLReadSelection()
	if sel.Mode != hlReadsGo {
		return sel, false
	}
	return sel, !account || hlReadAccountReady(script)
}

func hlReadAccountReady(script string) bool {
	if hyperliquidAccountAddress() != "" {
		return true
	}
	noteHLReadException(hlReadExceptionAccount, script)
	return false
}

const hlReadRequestTimeout = 10 * time.Second

type hlReadOp struct {
	Selection hlReadSelection
	Endpoint  string
	Account   string
	Key       string
	Reason    string

	ctx     context.Context
	timeout time.Duration
	pauses  *feedRequestLedger
}

type hlReadTimeoutError struct {
	reason  string
	timeout time.Duration
}

func (e *hlReadTimeoutError) Error() string {
	return fmt.Sprintf("the Hyperliquid read %s did not finish within %s", e.reason, e.timeout)
}

func (e *hlReadTimeoutError) Unwrap() error { return context.DeadlineExceeded }

var errHLReadBudgetNotReady = errors.New("read budget not ready")

func beginHLReadOp(parent context.Context, sel hlReadSelection, reason string, account bool, timeout time.Duration) (hlReadOp, context.CancelFunc, error) {
	op := hlReadOp{Selection: sel, Endpoint: hlInfoEndpoint(), Reason: reason, timeout: timeout}
	if account {
		op.Account, op.Key = hyperliquidAccountAddress(), hyperliquidEntryAccountKey()
		if !hlStrictAccountPattern.MatchString(op.Account) {
			return op, func() {}, errors.New("HYPERLIQUID_ACCOUNT_ADDRESS is not a 0x-prefixed 40-hex-digit address")
		}
	}
	budget := hlReadBudgetState.Load()
	if budget == nil {
		return op, func() {}, errHLReadBudgetNotReady
	}
	op.pauses = budget.pauses
	ctx, cancel := context.WithTimeout(parent, timeout)
	op.ctx = withFeedInput(withFeedReason(withFeedLedger(ctx, budget.ledger), reason), reason)
	return op, cancel, nil
}

func (op hlReadOp) failure(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(op.ctx.Err(), context.DeadlineExceeded) {
		return &hlReadTimeoutError{reason: op.Reason, timeout: op.timeout}
	}
	return err
}

func hlReadStaticExceptions(strategies []StrategyConfig) []hlReadException {
	seen := map[hlReadException]bool{}
	hyperliquid := false
	for _, sc := range strategies {
		if sc.Platform != "hyperliquid" {
			continue
		}
		hyperliquid = true
		if script := strings.TrimSpace(sc.Script); script != "" && hlReadScriptCustom(script) {
			seen[hlReadException{Code: hlReadExceptionScript, Script: script}] = true
		}
	}
	if hyperliquid && hyperliquidAccountAddress() == "" {
		seen[hlReadException{Code: hlReadExceptionAccount}] = true
	}
	return sortedHLReadExceptions(seen)
}

func sortedHLReadExceptions(set map[hlReadException]bool) []hlReadException {
	out := make([]hlReadException, 0, len(set))
	for e := range set {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Code != out[j].Code {
			return out[i].Code < out[j].Code
		}
		return out[i].Script < out[j].Script
	})
	return out
}

func hlReadsEffective(mode string, exceptions []hlReadException) string {
	if mode == hlReadsGo && len(exceptions) > 0 {
		return hlReadsMixed
	}
	return mode
}

func hlOrdersMode(mode string) string {
	if mode == "" {
		return hlReadsPython
	}
	return mode
}

func hlOrdersEffective(mode string, exceptions []hlReadException) string {
	for _, e := range exceptions {
		if mode == hlReadsGo && e.Code == hlReadExceptionAccount {
			return hlReadsPython
		}
	}
	return hlReadsEffective(mode, exceptions)
}

type hlReadStatusView struct {
	Configured       string            `json:"configured"`
	Effective        string            `json:"effective"`
	OrdersConfigured string            `json:"orders_configured"`
	OrdersEffective  string            `json:"orders_effective"`
	Generation       int64             `json:"generation"`
	Exceptions       []hlReadException `json:"exceptions"`
	Budget           *hlReadBudgetView `json:"budget,omitempty"`
}

func hlReadsStatus(strategies []StrategyConfig) *hlReadStatusView {
	sel := currentHLReadSelection()
	view := &hlReadStatusView{Configured: sel.Mode, OrdersConfigured: hlOrdersMode(sel.Orders), Generation: sel.Generation, Exceptions: []hlReadException{}}
	if sel.Mode == hlReadsGo {
		merged := map[hlReadException]bool{}
		for _, e := range hlReadStaticExceptions(strategies) {
			merged[e] = true
		}
		hlReadExceptions.Lock()
		for e, at := range hlReadExceptions.seen {
			delete(merged, e)
			if e.Code == hlReadExceptionAccount {
				delete(merged, hlReadException{Code: e.Code})
			}
			e.FirstSeen = at
			merged[e] = true
		}
		hlReadExceptions.Unlock()
		view.Exceptions = sortedHLReadExceptions(merged)
	}
	view.Effective = hlReadsEffective(sel.Mode, view.Exceptions)
	view.OrdersEffective = hlOrdersEffective(view.OrdersConfigured, view.Exceptions)
	view.Budget = hlReadBudgetState.Load().view()
	return view
}

func formatHLReadsInspect(sc StrategyConfig, cfg *Config) string {
	if sc.Platform != "hyperliquid" {
		return ""
	}
	mode := hyperliquidClientReads(cfg)
	if mode != hlReadsGo {
		return mode
	}
	exceptions := hlReadStaticExceptions([]StrategyConfig{sc})
	line := fmt.Sprintf("%s; effective %s", mode, hlReadsEffective(mode, exceptions))
	for _, e := range exceptions {
		if e.Code == hlReadExceptionAccount {
			line += "; account_address_unset keeps account reads in python (checked in the environment of this inspect process)"
			continue
		}
		line += fmt.Sprintf("; custom_script %s keeps its reads in python", e.Script)
	}
	for _, w := range hlReadBudgetWarnings(cfg, hlProtectiveDemandOf(cfg, hlProtectiveLoad{})) {
		line += "; WARNING: " + w
	}
	return line
}

func hlReadsInspectJSON(sc StrategyConfig, cfg *Config, out map[string]interface{}) {
	if sc.Platform != "hyperliquid" {
		return
	}
	mode := hyperliquidClientReads(cfg)
	exceptions := []hlReadException{}
	if mode == hlReadsGo {
		exceptions = hlReadStaticExceptions([]StrategyConfig{sc})
	}
	out["hyperliquid_client_reads"] = mode
	out["hyperliquid_client_effective"] = hlReadsEffective(mode, exceptions)
	out["hyperliquid_client_exceptions"] = exceptions
	orders := hyperliquidClientOrders(cfg)
	out["hyperliquid_client_orders"] = orders
	out["hyperliquid_client_orders_effective"] = hlOrdersEffective(orders, exceptions)
}

func formatHLOrdersInspect(sc StrategyConfig, cfg *Config) string {
	if sc.Platform != "hyperliquid" {
		return ""
	}
	mode := hyperliquidClientOrders(cfg)
	if mode != hlReadsGo {
		return mode
	}
	exceptions := hlReadStaticExceptions([]StrategyConfig{sc})
	line := fmt.Sprintf("%s; effective %s", mode, hlOrdersEffective(mode, exceptions))
	for _, e := range exceptions {
		if e.Code == hlReadExceptionAccount {
			line += "; account_address_unset keeps every order in python (checked in the environment of this inspect process)"
			continue
		}
		line += fmt.Sprintf("; custom_script %s keeps its orders in python", e.Script)
	}
	return line
}

func startHLReadsForCommand(cfg *Config) {
	sel := publishHLReadSelection(cfg)
	installHLReadBudget(nil)
	if sel.Mode == hlReadsGo {
		fmt.Fprintf(os.Stderr, "[hl-reads] mode=go coverage=%q\n[hl-orders] mode=%s\n", hlReadBudgetState.Load().coverage, hlOrdersMode(sel.Orders))
	}
}
