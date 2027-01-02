package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

var egressPythonFamilies = []string{"advisory", "ccxt", "deribit", "hyperliquid", "requests", "robinhood", "topstep", "yfinance"}

const (
	egressPythonRefusalHold = 60 * time.Second
	egressPythonWholePolicy = "(all families)"
)

type egressPythonPolicyError struct {
	egressStartupError
	family string
}

func (e *egressPythonPolicyError) Unwrap() error { return &e.egressStartupError }

func egressPythonPolicyCheck(ctx context.Context, families []string) error {
	if !processEgress.isActive() || len(families) == 0 {
		return nil
	}
	stdout, stderr, err := spawnPythonProcessRaw(ctx, pythonInterpreterPath, append([]string{egressBootstrapScript, "--check-policy"}, families...), nil, egressStartupTimeout, egressChildEnvironment(nil))
	if err == nil {
		fmt.Printf("[egress] python client policy check passed: %s\n", strings.Join(families, ", "))
		return nil
	}
	var reply struct {
		Family string `json:"family"`
	}
	_ = json.Unmarshal(stdout, &reply)
	detail := firstNonEmpty(strings.TrimSpace(string(stdout)), strings.TrimSpace(string(stderr)), err.Error())
	check := fmt.Sprintf("python client policy check (%s)", strings.Join(families, ", "))
	return &egressPythonPolicyError{egressStartupError: egressStartupError{msg: check + ": " + processEgress.redact(detail), reason: check + " failed"}, family: reply.Family}
}

type pythonFamilyRefusal struct {
	err error
	at  time.Time
}

type pythonFamilyApprovals struct {
	checking sync.Mutex

	mu       sync.Mutex
	approved map[string]bool
	refused  map[string]pythonFamilyRefusal
	reported map[string]bool
}

var pythonFamilies = &pythonFamilyApprovals{approved: map[string]bool{}, refused: map[string]pythonFamilyRefusal{}, reported: map[string]bool{}}

type pythonFamilyFailures map[string]error

func (f pythonFamilyFailures) of(families []string) error {
	if families == nil {
		families = egressPythonFamilies
	}
	for _, name := range families {
		if err := f[name]; err != nil {
			return err
		}
	}
	return nil
}

func (a *pythonFamilyApprovals) missing(families []string, held bool) ([]string, error) {
	if families == nil {
		families = egressPythonFamilies
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, name := range families {
		if a.approved[name] {
			continue
		}
		if r, ok := a.refused[name]; held && ok && time.Since(r.at) < egressPythonRefusalHold {
			return nil, r.err
		}
		out = append(out, name)
	}
	return out, nil
}

func (a *pythonFamilyApprovals) check(ctx context.Context, families []string, held bool) error {
	if !processEgress.isActive() {
		return nil
	}
	if missing, err := a.missing(families, held); err != nil || len(missing) == 0 {
		return err
	}
	a.checking.Lock()
	defer a.checking.Unlock()
	missing, err := a.missing(families, held)
	if err != nil || len(missing) == 0 {
		return err
	}
	err = egressPythonPolicyCheck(ctx, missing)
	if err != nil && ctx.Err() != nil {
		return err
	}
	failed := missing
	var refused *egressPythonPolicyError
	if i := -1; errors.As(err, &refused) {
		if i = slices.Index(missing, refused.family); i >= 0 {
			failed = missing[i : i+1]
			missing = missing[:i]
		} else {
			missing = nil
		}
	} else if err == nil {
		failed = nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, name := range missing {
		a.approved[name] = true
		delete(a.refused, name)
		for _, seen := range []string{name, egressPythonWholePolicy} {
			if a.reported[seen] {
				delete(a.reported, seen)
				fmt.Printf("[egress] the proxy check of the Python client family %s passes again\n", seen)
			}
		}
	}
	for _, name := range failed {
		a.refused[name] = pythonFamilyRefusal{err: err, at: time.Now()}
	}
	return err
}

func (a *pythonFamilyApprovals) approve(ctx context.Context, families []string) error {
	return a.check(ctx, families, false)
}

func (a *pythonFamilyApprovals) approveEach(ctx context.Context, families []string) pythonFamilyFailures {
	failures := pythonFamilyFailures{}
	left := slices.Clone(families)
	if families == nil {
		left = slices.Clone(egressPythonFamilies)
	}
	for len(left) > 0 && ctx.Err() == nil {
		err := a.approve(ctx, left)
		if err == nil {
			break
		}
		var refused *egressPythonPolicyError
		if !errors.As(err, &refused) || !slices.Contains(left, refused.family) {
			for _, name := range left {
				failures[name] = err
			}
			break
		}
		failures[refused.family] = err
		left = slices.DeleteFunc(left, func(name string) bool { return name == refused.family })
	}
	return failures
}

func (a *pythonFamilyApprovals) approveLaunch(ctx context.Context, key pythonContractKey, families []string) error {
	err := a.check(ctx, families, true)
	if err == nil || ctx.Err() != nil {
		return err
	}
	name := egressPythonWholePolicy
	var refused *egressPythonPolicyError
	if errors.As(err, &refused) && refused.family != "" {
		name = refused.family
	}
	a.mu.Lock()
	seen := a.reported[name]
	a.reported[name] = true
	a.mu.Unlock()
	if seen {
		return err
	}
	msg := fmt.Sprintf("The proxy check of the Python client family %s failed, so %s was not started: %s. Nothing was sent and nothing connects directly. go-trader checks the family again after %s, when its normal logic needs it.",
		name, key, cleanPythonDetail(err.Error()), egressPythonRefusalHold)
	fmt.Printf("[egress] CRITICAL: %s\n", msg)
	pythonContracts.send("**Python proxy check failed** " + msg)
	return err
}
