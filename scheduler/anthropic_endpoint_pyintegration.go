//go:build pyintegration

package main

import (
	"errors"
	"net/netip"
	"net/url"
	"os"
)

const (
	anthropicTestURLEnv         = "GO_TRADER_TEST_ANTHROPIC_URL"
	anthropicTestUnreachableURL = "http://127.0.0.1:9/v1/messages"
)

var anthropicTestUseProductionURL bool

func loopbackTestURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" {
		return false
	}
	at, err := netip.ParseAddrPort(u.Host)
	return err == nil && at.Port() != 0 && at.Addr().IsLoopback() && at.Addr().Zone() == ""
}

func anthropicMessagesURL() (string, error) {
	if anthropicTestUseProductionURL {
		return anthropicProductionURL, nil
	}
	raw := os.Getenv(anthropicTestURLEnv)
	if raw == "" {
		return anthropicTestUnreachableURL, nil
	}
	if !loopbackTestURL(raw) {
		return "", errors.New(anthropicTestURLEnv + " must be an http URL with a loopback IP address and a port; nothing was sent")
	}
	return raw, nil
}
