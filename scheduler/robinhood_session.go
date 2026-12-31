package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	robinhoodSessionDirEnv  = "GO_TRADER_ROBINHOOD_SESSION_DIR"
	robinhoodSessionDirName = "robinhood-session"
)

func robinhoodSessionDirForConfig(configPath string) (string, error) {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return "", fmt.Errorf("resolve config path %q: %w", configPath, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve config path %q: %w", configPath, err)
	}
	return filepath.Join(filepath.Dir(resolved), robinhoodSessionDirName), nil
}

func robinhoodLoginSecret(item string) bool {
	return strings.HasPrefix(item, "ROBINHOOD_PASSWORD=") || strings.HasPrefix(item, "ROBINHOOD_TOTP_SECRET=")
}

func configUsesRobinhood(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	for _, sc := range cfg.Strategies {
		if sc.Platform == "robinhood" {
			return true
		}
	}
	return false
}

func exportRobinhoodSessionDir(configPath string, cfg *Config) {
	dir, err := robinhoodSessionDirForConfig(configPath)
	if err == nil {
		err = os.Setenv(robinhoodSessionDirEnv, dir)
	}
	if err != nil {
		os.Unsetenv(robinhoodSessionDirEnv)
		fmt.Fprintf(os.Stderr, "[robinhood] WARNING: cannot set %s (%v); Robinhood logins will refuse\n", robinhoodSessionDirEnv, err)
		return
	}
	if configUsesRobinhood(cfg) {
		fmt.Printf("[robinhood] session folder: %s\n", dir)
	}
}

const rhLoginLimit = 15 * time.Second

type rhLoginFlight struct {
	done  chan struct{}
	token *rhToken
	err   error
}

type rhSession struct {
	client  *rhClient
	mu      sync.Mutex
	token   *rhToken
	refused string
	flight  *rhLoginFlight
}

func newRHSession(client *rhClient) *rhSession { return &rhSession{client: client} }

var robinhoodSession = newRHSession(newRHClient("https://"+robinhoodAPIHost, "https://"+robinhoodNummusHost))

func (s *rhSession) current() *rhToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

func (s *rhSession) adopt(token *rhToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
}

func (s *rhSession) refuse(token rhToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != nil && s.token.Access == token.Access {
		s.token, s.refused = nil, token.Access
	}
}

func (s *rhSession) acquire(ctx context.Context) (rhToken, error) {
	if err := ctx.Err(); err != nil {
		return rhToken{}, fmt.Errorf("%s no time is left or the scheduler stops; no login request was sent", rhLoginErrorPrefix)
	}
	s.mu.Lock()
	if s.token != nil {
		defer s.mu.Unlock()
		return *s.token, nil
	}
	flight := s.flight
	if flight == nil {
		flight = &rhLoginFlight{done: make(chan struct{})}
		s.flight = flight
		refused := s.refused
		sideEffectWG.Add(1)
		go s.fly(flight, refused)
	}
	s.mu.Unlock()
	select {
	case <-flight.done:
		if flight.err != nil {
			return rhToken{}, flight.err
		}
		return *flight.token, nil
	case <-ctx.Done():
		return rhToken{}, fmt.Errorf("%s the login did not end in the time of this request", rhLoginErrorPrefix)
	}
}

func (s *rhSession) fly(flight *rhLoginFlight, refused string) {
	defer sideEffectWG.Done()
	ctx, cancel := context.WithTimeout(shutdownSideEffectCtx, rhLoginLimit)
	defer cancel()
	result, err := s.login(ctx, refused, nil)
	s.mu.Lock()
	if err != nil {
		flight.err = errors.New(s.redactLocked(rhLoginErrorPrefix + " " + err.Error()))
		fmt.Fprintf(os.Stderr, "[robinhood] %v\n", flight.err)
	} else {
		flight.token, s.token = result.token, result.token
	}
	s.flight = nil
	s.mu.Unlock()
	close(flight.done)
}

func (s *rhSession) redact(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.redactLocked(text)
}

func (s *rhSession) redactLocked(text string) string {
	secrets := []string{s.refused}
	if s.token != nil {
		secrets = append(secrets, s.token.Access, s.token.Device)
	}
	return rhRedact(text, secrets...)
}
