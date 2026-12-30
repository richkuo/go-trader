package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"trading-scheduler/internal/hlsign"
)

func goHLWalletCheck(sel hlReadSelection, timeout time.Duration) hlAgentReport {
	r := hlAgentReport{Network: "mainnet"}
	if os.Getenv("HYPERLIQUID_TESTNET") == "1" {
		r.Network = "testnet"
	}
	if err := r.fill(sel, timeout); err != nil {
		r.Error = redactHLKeyLike(err.Error())
	}
	return r
}

func (r *hlAgentReport) fill(sel hlReadSelection, timeout time.Duration) error {
	secret := strings.TrimSpace(os.Getenv("HYPERLIQUID_SECRET_KEY"))
	if secret == "" {
		return errors.New("HYPERLIQUID_SECRET_KEY is not set")
	}
	configured := hyperliquidAccountAddress()
	if configured != "" && !hlAgentAddressRE.MatchString(configured) {
		return errors.New("HYPERLIQUID_ACCOUNT_ADDRESS is not 0x followed by 40 hex characters")
	}
	key, err := hlsign.ParseKey(secret)
	if err != nil {
		return errors.New("HYPERLIQUID_SECRET_KEY is not a valid private key")
	}
	r.SignerAddress, r.MasterAddress = key.Address(), configured
	key.Clear()
	if configured == "" {
		r.MasterAddress = r.SignerAddress
	}
	op, cancel, err := beginHLReadOp(shutdownReadOnlyCtx, sel, string(feedRestHLWalletCheck), false, timeout)
	defer cancel()
	if err != nil {
		return fmt.Errorf("info client unavailable: %w", err)
	}
	reply, err := op.walletRead("userRole", r.SignerAddress)
	if err != nil {
		return err
	}
	role, ok := reply.(map[string]any)
	if !ok {
		return fmt.Errorf("userRole reply is not an object: %s", hlReplyText(reply))
	}
	if r.Role, _ = role["role"].(string); r.Role == "" {
		return errors.New("userRole reply has no role")
	}
	if r.Role != "agent" {
		return nil
	}
	data, _ := role["data"].(map[string]any)
	user, _ := data["user"].(string)
	if !hlAgentAddressRE.MatchString(user) {
		return errors.New("userRole agent reply has no master address")
	}
	r.RoleUser = user
	reply, err = op.walletRead("extraAgents", user)
	if err != nil {
		return err
	}
	agents, ok := reply.([]any)
	if !ok {
		return fmt.Errorf("extraAgents reply is not a list: %s", hlReplyText(reply))
	}
	for _, raw := range agents {
		entry, _ := raw.(map[string]any)
		address, _ := entry["address"].(string)
		if !strings.EqualFold(address, r.SignerAddress) {
			continue
		}
		r.ListedInExtraAgents = true
		if r.ValidUntilMs, ok = hlWalletExpiry(entry["validUntil"]); !ok {
			return errors.New("extraAgents entry has no positive validUntil")
		}
		r.AgentName, _ = entry["name"].(string)
		return nil
	}
	return nil
}

func (op hlReadOp) walletRead(reqType, user string) (any, error) {
	ctx, cancel := context.WithTimeout(op.ctx, time.Duration(hlAgentHTTPTimeoutSeconds*float64(time.Second)))
	defer cancel()
	op.ctx = ctx
	var out any
	err := op.post(reqType, map[string]any{"user": user}, 0, func(reply any) (int, error) {
		if doc, ok := reply.(map[string]any); ok {
			if text, ok := doc["error"].(string); ok && text != "" {
				return 0, fmt.Errorf("%s reply error: %s", reqType, text)
			}
		}
		out = reply
		return 0, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s request failed: %w", reqType, err)
	}
	return out, nil
}

func hlWalletExpiry(raw any) (int64, bool) {
	text := fmt.Sprint(raw)
	if _, isBool := raw.(bool); raw == nil || isBool || strings.ContainsAny(text, "+-") {
		return 0, false
	}
	ms, err := strconv.ParseInt(text, 10, 64)
	return ms, err == nil && ms > 0
}
