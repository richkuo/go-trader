package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	regimeOverrideRoute       = "/api/regime/override"
	regimeOverrideCommandName = "regime-override"
	regimeOverrideMaxBody     = 64 << 10
)

func regimeOverrideRequestMAC(secret, challenge, method, target string, body []byte) string {
	return manualRegimeMAC(secret, []byte("go-trader regime override request v1"), []byte(challenge), []byte(method), []byte(target), body)
}

func regimeOverrideReplyMAC(secret, challenge string, status int, body []byte) string {
	return manualRegimeMAC(secret, []byte("go-trader regime override reply v1"), []byte(challenge), []byte(strconv.Itoa(status)), body)
}

type regimeOverrideReply struct {
	Error  string                `json:"error,omitempty"`
	Result *regimeOverrideResult `json:"result,omitempty"`
	Show   *regimeOverrideShow   `json:"show,omitempty"`
}

func writeRegimeOverrideReply(w http.ResponseWriter, status int, reply regimeOverrideReply, sign func(int, []byte) string) {
	blob, err := json.Marshal(reply)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if sign != nil {
		w.Header().Set(manualRegimeProofHeader, sign(status, blob))
	}
	w.WriteHeader(status)
	w.Write(blob)
}

func (ss *StatusServer) regimeOverrideStrategy(id string) (*Config, StrategyConfig, bool) {
	ss.strategiesMu.RLock()
	cfg := ss.uiCfg
	ss.strategiesMu.RUnlock()
	sc, ok := findStrategyConfig(cfg, id)
	return cfg, sc, ok
}

func (ss *StatusServer) regimeOverrideLabels(id string) (measured, effective map[string]string) {
	if ss.mu == nil || ss.state == nil {
		return nil, nil
	}
	ss.mu.RLock()
	defer ss.mu.RUnlock()
	if st := ss.state.Strategies[id]; st != nil {
		return cloneStringMap(st.RegimeMeasuredWindows), cloneStringMap(st.RegimeWindows)
	}
	return nil, nil
}

func (ss *StatusServer) buildRegimeOverrideShowFor(id string) (regimeOverrideShow, bool) {
	cfg, sc, ok := ss.regimeOverrideStrategy(id)
	if !ok {
		return regimeOverrideShow{}, false
	}
	measured, effective := ss.regimeOverrideLabels(id)
	return buildRegimeOverrideShow(cfg, ss.stateDB, sc, measured, effective), true
}

func (ss *StatusServer) handleAPIRegimeOverride(w http.ResponseWriter, r *http.Request) {
	owner, active := globalManualRegimeOwner.identity()
	challenge := r.Header.Get(manualRegimeChallengeHeader)
	body, err := io.ReadAll(io.LimitReader(r.Body, regimeOverrideMaxBody+1))
	if err != nil || len(body) > regimeOverrideMaxBody {
		writeRegimeOverrideReply(w, http.StatusBadRequest, regimeOverrideReply{Error: "request body unreadable or too large"}, nil)
		return
	}
	var sign func(int, []byte) string
	if active && validManualRegimeNonce(challenge) &&
		manualRegimeMACEqual(r.Header.Get(manualRegimeAuthHeader), regimeOverrideRequestMAC(owner.Secret, challenge, r.Method, r.URL.RequestURI(), body)) {
		secret := owner.Secret
		sign = func(status int, blob []byte) string { return regimeOverrideReplyMAC(secret, challenge, status, blob) }
	}
	if sign == nil {
		writeRegimeOverrideReply(w, http.StatusUnauthorized, regimeOverrideReply{Error: "unauthorized: the request carries no valid owner proof"}, nil)
		return
	}
	if isDraining() {
		writeRegimeOverrideReply(w, http.StatusServiceUnavailable, regimeOverrideReply{Error: "the scheduler is draining"}, sign)
		return
	}
	switch r.Method {
	case http.MethodGet:
		id := strings.TrimSpace(r.URL.Query().Get("strategy"))
		show, ok := ss.buildRegimeOverrideShowFor(id)
		if !ok {
			writeRegimeOverrideReply(w, http.StatusNotFound, regimeOverrideReply{Error: fmt.Sprintf("strategy %q is not configured in the running scheduler", id)}, sign)
			return
		}
		writeRegimeOverrideReply(w, http.StatusOK, regimeOverrideReply{Show: &show}, sign)
	case http.MethodPost:
		var req regimeOverrideRequest
		if err := decodeManualRegimeStrict(body, &req); err != nil {
			writeRegimeOverrideReply(w, http.StatusBadRequest, regimeOverrideReply{Error: "malformed request: " + err.Error()}, sign)
			return
		}
		req.Actor = "cli:" + strings.TrimPrefix(strings.TrimSpace(req.Actor), "cli:")
		if globalRegimeOverrideOperator == nil {
			writeRegimeOverrideReply(w, http.StatusServiceUnavailable, regimeOverrideReply{Error: "the regime override operator is not running in this scheduler"}, sign)
			return
		}
		job, err := globalRegimeOverrideOperator.submit(req)
		if err != nil {
			writeRegimeOverrideReply(w, http.StatusBadRequest, regimeOverrideReply{Error: err.Error()}, sign)
			return
		}
		res := globalRegimeOverrideOperator.wait(job, regimeOverrideHandlerWait)
		writeRegimeOverrideReply(w, http.StatusOK, regimeOverrideReply{Result: &res}, sign)
	default:
		writeRegimeOverrideReply(w, http.StatusMethodNotAllowed, regimeOverrideReply{Error: "use GET to show or POST to set or clear"}, sign)
	}
}

type regimeOverrideClient struct {
	ep     manualRegimeEndpoint
	secret string
}

func (c regimeOverrideClient) do(method string, query url.Values, payload any) (regimeOverrideReply, int, error) {
	var body []byte
	if payload != nil {
		blob, err := json.Marshal(payload)
		if err != nil {
			return regimeOverrideReply{}, 0, err
		}
		body = blob
	}
	target := regimeOverrideRoute
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	challenge, err := newManualRegimeRandomHex()
	if err != nil {
		return regimeOverrideReply{}, 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), regimeOverrideHandlerWait+5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.ep.origin+target, bytes.NewReader(body))
	if err != nil {
		return regimeOverrideReply{}, 0, err
	}
	req.Host = c.ep.host
	req.Header.Set(manualRegimeChallengeHeader, challenge)
	req.Header.Set(manualRegimeAuthHeader, regimeOverrideRequestMAC(c.secret, challenge, method, target, body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	httpClient := c.ep.client()
	httpClient.Timeout = regimeOverrideHandlerWait + 5*time.Second
	if tr, ok := httpClient.Transport.(*http.Transport); ok {
		tr.ResponseHeaderTimeout = regimeOverrideHandlerWait + 5*time.Second
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return regimeOverrideReply{}, 0, fmt.Errorf("the scheduler at %s did not answer: %v", c.ep.origin, err)
	}
	defer resp.Body.Close()
	blob, err := io.ReadAll(io.LimitReader(resp.Body, manualRegimeMaxBodyBytes+1))
	if err != nil || len(blob) > manualRegimeMaxBodyBytes {
		return regimeOverrideReply{}, resp.StatusCode, fmt.Errorf("the reply could not be read completely; the outcome is unknown, so run show before you retry")
	}
	if !manualRegimeMACEqual(resp.Header.Get(manualRegimeProofHeader), regimeOverrideReplyMAC(c.secret, challenge, resp.StatusCode, blob)) {
		return regimeOverrideReply{}, resp.StatusCode, fmt.Errorf("the reply from %s carries no valid owner proof (HTTP %d); it is not the scheduler that owns the configured state files", c.ep.origin, resp.StatusCode)
	}
	var reply regimeOverrideReply
	if err := json.Unmarshal(blob, &reply); err != nil {
		return regimeOverrideReply{}, resp.StatusCode, fmt.Errorf("malformed reply: %v", err)
	}
	return reply, resp.StatusCode, nil
}

func regimeOverrideCLIActor() string {
	if u, err := user.Current(); err == nil && strings.TrimSpace(u.Username) != "" {
		return "cli:" + u.Username
	}
	return "cli:unknown"
}

func runRegimeOverride(args []string) int {
	usage := "Usage: go-trader regime-override set|clear|show <strategy-id> [--label L] [--reason R] [--ttl 4h] [--expected-revision N] [--request-id ID] [--config path] [--json]"
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	action := args[0]
	fs := flag.NewFlagSet("regime-override", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file")
	label := fs.String("label", "", "Regime label for set")
	reason := fs.String("reason", "", "Reason recorded in the audit event (required for set and clear)")
	ttl := fs.Duration("ttl", 0, "Expiry for set (1m to 720h); 0 keeps the override until clear")
	expected := fs.Int64("expected-revision", -1, "Refuse unless the durable revision equals this value (default: the revision read just before the request)")
	requestID := fs.String("request-id", "", "Idempotency id; reuse it to retry the same request safely")
	asJSON := fs.Bool("json", false, "Print JSON")
	rest := reorderArgsForPositional(args[1:], collectBoolFlagNames(fs))
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	strategyID := fs.Arg(0)
	cfg, err := LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		return 1
	}
	sc, ok := findStrategyConfig(cfg, strategyID)
	if !ok {
		fmt.Fprintf(os.Stderr, "error: strategy %q is not in %s\n", strategyID, *configPath)
		return 1
	}
	switch action {
	case "show", regimeOverrideActionSet, regimeOverrideActionClear:
	default:
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	client, clientErr := regimeOverrideClientFor(cfg)
	if action == "show" {
		return regimeOverrideCLIShow(cfg, sc, client, clientErr, *asJSON)
	}
	if clientErr != nil {
		fmt.Fprintf(os.Stderr, "regime-override %s refused: %v. The override is written only by the running scheduler that owns the state files; nothing was written.\n", action, clientErr)
		return 1
	}
	req := regimeOverrideRequest{RequestID: strings.TrimSpace(*requestID), StrategyID: sc.ID, Action: action, Label: strings.TrimSpace(*label),
		Reason: strings.TrimSpace(*reason), Actor: regimeOverrideCLIActor(), TTLSeconds: int64(ttl.Seconds()), ConfigDigest: regimeOverrideConfigDigest(sc, cfg.Regime)}
	if req.RequestID == "" {
		req.RequestID = newRegimeOverrideRequestID()
	}
	if action == regimeOverrideActionSet {
		if !sc.RegimeOverrideAllowed {
			fmt.Fprintf(os.Stderr, "regime-override set refused: %s does not opt in with regime_override_allowed; nothing was written.\n", sc.ID)
			return 1
		}
		if errs := regimeOverrideLabelErrors(sc, cfg.Regime, req.Label); len(errs) > 0 {
			fmt.Fprintf(os.Stderr, "regime-override set refused: label %q is not valid for %s: %s; nothing was written.\n", req.Label, sc.ID, strings.Join(errs, "; "))
			return 1
		}
	}
	if errs := req.formatErrors(); len(errs) > 0 {
		fmt.Fprintf(os.Stderr, "regime-override %s refused: %s; nothing was written.\n", action, strings.Join(errs, "; "))
		return 1
	}
	rev := *expected
	if rev < 0 {
		reply, status, err := client.do(http.MethodGet, url.Values{"strategy": {sc.ID}}, nil)
		if err != nil || status != http.StatusOK || reply.Show == nil {
			fmt.Fprintf(os.Stderr, "regime-override %s refused: the current revision could not be read (%v %s); nothing was written.\n", action, err, reply.Error)
			return 1
		}
		rev = 0
		if reply.Show.Durable != nil {
			rev = reply.Show.Durable.Revision
		}
	}
	req.ExpectedRevision = &rev
	reply, status, err := client.do(http.MethodPost, nil, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "regime-override %s: %v (request id %s)\n", action, err, req.RequestID)
		return 1
	}
	if status != http.StatusOK || reply.Result == nil {
		fmt.Fprintf(os.Stderr, "regime-override %s refused (HTTP %d): %s; nothing was written.\n", action, status, reply.Error)
		return 1
	}
	res := *reply.Result
	if *asJSON {
		blob, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(blob))
	} else {
		fmt.Printf("regime-override %s %s: %s: %s (request id %s)\n", action, sc.ID, res.State, res.Detail, res.RequestID)
	}
	switch res.State {
	case regimeOverrideResultCommit, regimeOverrideResultReplayed:
		return 0
	case regimeOverrideResultQueued:
		fmt.Fprintf(os.Stderr, "The request is queued and not committed yet. Run show, or send the same command with --request-id %s to wait for its result.\n", res.RequestID)
		return 3
	}
	return 1
}

func regimeOverrideClientFor(cfg *Config) (regimeOverrideClient, error) {
	layout, err := resolveStorageLayout(cfg)
	if err != nil {
		return regimeOverrideClient{}, err
	}
	pin, terr := verifyManualRegimeOwnerPin(layout)
	if terr != nil {
		return regimeOverrideClient{}, fmt.Errorf("no verified scheduler owns the configured state files (%s)", terr.reason)
	}
	raw := os.Getenv(manualSchedulerURLEnv)
	if strings.TrimSpace(raw) == "" {
		raw = manualRegimeDefaultEndpoint(cfg)
	}
	ep, err := parseManualRegimeEndpoint(raw)
	if err != nil {
		return regimeOverrideClient{}, err
	}
	return regimeOverrideClient{ep: ep, secret: pin.owner.Secret}, nil
}

func regimeOverrideCLIShow(cfg *Config, sc StrategyConfig, client regimeOverrideClient, clientErr error, asJSON bool) int {
	var show regimeOverrideShow
	source := "running scheduler"
	if clientErr == nil {
		reply, status, err := client.do(http.MethodGet, url.Values{"strategy": {sc.ID}}, nil)
		if err != nil || status != http.StatusOK || reply.Show == nil {
			clientErr = fmt.Errorf("%v %s", err, reply.Error)
		} else {
			show = *reply.Show
		}
	}
	if clientErr != nil {
		store, err := openToolStateStoreReadOnly(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "regime-override show: no running scheduler answered (%v) and the state files could not be read: %v\n", clientErr, err)
			return 1
		}
		defer store.Close()
		show = buildRegimeOverrideShow(cfg, store, sc, nil, nil)
		show.Unavailable = fmt.Sprintf("no running scheduler answered (%v); this shows only the durable record, so no effective labels are known", clientErr)
		source = "state file (read-only)"
	}
	if asJSON {
		blob, _ := json.MarshalIndent(show, "", "  ")
		fmt.Println(string(blob))
		return 0
	}
	fmt.Print(formatRegimeOverrideShow(show, source, time.Now().UTC()))
	return 0
}

func formatRegimeOverrideShow(show regimeOverrideShow, source string, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Regime override for %s [%s] (source: %s)\n", show.StrategyID, show.Partition, source)
	fmt.Fprintf(&b, "  regime_override_allowed: %t\n", show.Allowed)
	if len(show.Windows) > 0 {
		fmt.Fprintf(&b, "  decision windows: %s\n", strings.Join(show.Windows, ", "))
	}
	if len(show.Vocabulary) > 0 {
		fmt.Fprintf(&b, "  valid labels: %s\n", strings.Join(show.Vocabulary, ", "))
	}
	for _, e := range show.EligibilityErr {
		fmt.Fprintf(&b, "  NOT ELIGIBLE: %s\n", e)
	}
	if d := show.Durable; d != nil {
		fmt.Fprintf(&b, "  durable: %s revision %d", d.State, d.Revision)
		if d.Label != "" {
			fmt.Fprintf(&b, " label %s", d.Label)
		}
		if d.ExpiresAt != nil {
			fmt.Fprintf(&b, " expires %s", d.ExpiresAt.UTC().Format(time.RFC3339))
		}
		fmt.Fprintf(&b, " (actor %s, reason %q)\n", d.Actor, d.Reason)
	} else {
		b.WriteString("  durable: no override record\n")
	}
	if v := show.View; v != nil {
		fmt.Fprintf(&b, "  effective view: %s\n", regimeOverrideStatusText(*v, now))
	} else if show.PublishedAt != nil {
		b.WriteString("  effective view: measured labels (no override in force)\n")
	}
	for _, p := range show.Pending {
		fmt.Fprintf(&b, "  pending: %s %s (request %s)\n", p.Action, p.State, p.RequestID)
	}
	if len(show.Measured) > 0 || len(show.Effective) > 0 {
		keys := map[string]bool{}
		for k := range show.Measured {
			keys[k] = true
		}
		for k := range show.Effective {
			keys[k] = true
		}
		names := make([]string, 0, len(keys))
		for k := range keys {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			fmt.Fprintf(&b, "  window %s (last cycle): measured=%s effective=%s\n", k, orDash(show.Measured[k]), orDash(show.Effective[k]))
		}
	}
	for _, e := range show.Events {
		fmt.Fprintf(&b, "  event %d: %s revision %d %s by %s at %s (alert %s)\n", e.EventID, e.Action, e.Revision, orDash(e.Label), e.Actor, e.At.UTC().Format(time.RFC3339), orDash(e.AlertState))
	}
	if show.Unavailable != "" {
		fmt.Fprintf(&b, "  note: %s\n", show.Unavailable)
	}
	return b.String()
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func regimeOverrideSlashCommand() *discordgo.ApplicationCommand {
	return &discordgo.ApplicationCommand{Name: commandPrefix + regimeOverrideCommandName, Description: "Set, clear or show a temporary regime label override (owner DM only)", Contexts: dmContext(), Options: []*discordgo.ApplicationCommandOption{
		{Type: discordgo.ApplicationCommandOptionString, Name: "action", Description: "set, clear or show", Required: true, Choices: []*discordgo.ApplicationCommandOptionChoice{
			{Name: "show", Value: "show"},
			{Name: "set", Value: regimeOverrideActionSet},
			{Name: "clear", Value: regimeOverrideActionClear},
		}},
		{Type: discordgo.ApplicationCommandOptionString, Name: "strategy", Description: "Strategy ID with regime_override_allowed", Required: true},
		{Type: discordgo.ApplicationCommandOptionString, Name: "label", Description: "Regime label for set"},
		{Type: discordgo.ApplicationCommandOptionString, Name: "reason", Description: "Reason for the audit record (required for set and clear)"},
		{Type: discordgo.ApplicationCommandOptionString, Name: "ttl", Description: "Expiry for set, such as 30m or 4h (empty keeps it until clear)"},
	}}
}

func (d *DiscordNotifier) handleRegimeOverride(s discordTransport, i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) {
	deferAck(s, i)
	followupText(s, i, d.regimeOverrideCommand(interactionUserID(i), i.GuildID, opts))
}

func (d *DiscordNotifier) regimeOverrideCommand(invokerID, guildID string, opts []*discordgo.ApplicationCommandInteractionDataOption) string {
	if ok, reason := authorizeCommand(regimeOverrideCommandName, invokerID, guildID, d.ownerID); !ok {
		return reason
	}
	if d.ss == nil || d.ss.stateDB == nil {
		return "status server not ready"
	}
	action := optionString(opts, "action", "")
	id := optionString(opts, "strategy", "")
	cfg, sc, ok := d.ss.regimeOverrideStrategy(id)
	if !ok {
		return fmt.Sprintf("refused: strategy %q is not configured in the running scheduler", id)
	}
	show, _ := d.ss.buildRegimeOverrideShowFor(sc.ID)
	if action == "show" {
		return "```\n" + formatRegimeOverrideShow(show, "running scheduler", time.Now().UTC()) + "```"
	}
	if globalRegimeOverrideOperator == nil {
		return "refused: the regime override operator is not running in this scheduler; nothing was written"
	}
	req := regimeOverrideRequest{RequestID: newRegimeOverrideRequestID(), StrategyID: sc.ID, Action: action, Label: optionString(opts, "label", ""),
		Reason: optionString(opts, "reason", ""), Actor: "discord:" + invokerID, ConfigDigest: regimeOverrideConfigDigest(sc, cfg.Regime)}
	if raw := optionString(opts, "ttl", ""); raw != "" {
		dur, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Sprintf("refused: ttl %q is not a duration such as 30m or 4h; nothing was written", raw)
		}
		req.TTLSeconds = int64(dur.Seconds())
	}
	if action == regimeOverrideActionSet {
		if !sc.RegimeOverrideAllowed {
			return fmt.Sprintf("refused: %s does not opt in with regime_override_allowed; nothing was written", sc.ID)
		}
		if errs := regimeOverrideLabelErrors(sc, cfg.Regime, req.Label); len(errs) > 0 {
			return fmt.Sprintf("refused: label %q is not valid for %s: %s; nothing was written", req.Label, sc.ID, strings.Join(errs, "; "))
		}
	}
	if errs := req.formatErrors(); len(errs) > 0 {
		return "refused: " + strings.Join(errs, "; ") + "; nothing was written"
	}
	if show.Durable == nil && show.Unavailable != "" && show.PublishedAt != nil {
		return "refused: " + show.Unavailable + "; nothing was written"
	}
	rev := int64(0)
	if show.Durable != nil {
		rev = show.Durable.Revision
	}
	req.ExpectedRevision = &rev
	prompt := fmt.Sprintf("%s regime override for `%s` [%s] at revision %d", strings.ToUpper(action), sc.ID, partitionFor(sc), rev)
	if action == regimeOverrideActionSet {
		prompt += fmt.Sprintf(": label `%s` on windows %s", req.Label, strings.Join(regimeOverrideWindows(sc, cfg.Regime), ", "))
		if req.TTLSeconds > 0 {
			prompt += fmt.Sprintf(", expires after %s", time.Duration(req.TTLSeconds)*time.Second)
		} else {
			prompt += ", no expiry"
		}
	}
	prompt += fmt.Sprintf(". Reason: %q. The scheduler commits it at its next cycle boundary and refuses it if the revision or the running configuration changes first.", req.Reason)
	if !d.confirmDestructive(invokerID, prompt) {
		return "Cancelled: no confirmation received. Nothing was written."
	}
	job, err := globalRegimeOverrideOperator.submit(req)
	if err != nil {
		return "refused: " + err.Error() + "; nothing was written"
	}
	res := globalRegimeOverrideOperator.wait(job, regimeOverrideHandlerWait)
	return fmt.Sprintf("regime-override %s %s: %s: %s (request %s)", action, sc.ID, res.State, res.Detail, res.RequestID)
}
