package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	rhLoginClientID     = "c82SH0WZOsabOXGP2sxqcj34FxkvfnWRZBKlBjFS"
	rhLoginExpiresIn    = "86400"
	rhBootstrapLimit    = 600 * time.Second
	rhVerificationLimit = 120 * time.Second
	rhWorkflowRetries   = 5
	rhWorkflowApproved  = "workflow_status_approved"
	rhWorkflowPending   = "workflow_status_internal_pending"
	rhLoginAgain        = "run the command again, because the device can now be verified and the next run uses a new code"
)

var (
	rhVerificationPause = 5 * time.Second

	errRHVerification = errors.New(rhVerificationText)
)

type rhCredentials struct{ username, password, totp string }

func robinhoodCredentials() rhCredentials {
	return rhCredentials{username: os.Getenv("ROBINHOOD_USERNAME"), password: os.Getenv("ROBINHOOD_PASSWORD"), totp: os.Getenv("ROBINHOOD_TOTP_SECRET")}
}

func (c rhCredentials) complete() bool {
	return strings.TrimSpace(c.username) != "" && strings.TrimSpace(c.password) != "" && strings.TrimSpace(c.totp) != ""
}

func (c rhCredentials) code(at time.Time) (string, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimRight(strings.ToUpper(c.totp), "="))
	if err != nil || len(key) == 0 {
		return "", errors.New("could not make a TOTP code from ROBINHOOD_TOTP_SECRET")
	}
	mac := hmac.New(sha1.New, key)
	binary.Write(mac, binary.BigEndian, uint64(at.Unix()/30))
	sum := mac.Sum(nil)
	start := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[start:start+4])&0x7fffffff%1_000_000), nil
}

func rhLoginForm(c rhCredentials, device, code string) []byte {
	var form strings.Builder
	for _, field := range [][2]string{
		{"client_id", rhLoginClientID}, {"expires_in", rhLoginExpiresIn}, {"grant_type", "password"}, {"password", c.password},
		{"scope", "internal"}, {"username", c.username}, {"device_token", device}, {"try_passkeys", "False"},
		{"token_request_path", "/login"}, {"create_read_only_secondary_token", "True"}, {"mfa_code", code},
	} {
		if form.Len() > 0 {
			form.WriteByte('&')
		}
		form.WriteString(field[0] + "=" + url.QueryEscape(field[1]))
	}
	return []byte(form.String())
}

type rhTokenRequest struct {
	client *rhClient
	form   []byte
	device string
}

func (r rhTokenRequest) send(ctx context.Context) (token *rhToken, workflow string, err error) {
	reply, failed := r.client.roundTrip(ctx, rhCall{method: "POST", url: r.client.api.base + "/oauth2/token/", contentType: rhFormContent, body: r.form})
	if failed != nil {
		return nil, "", fmt.Errorf("the token request failed (%s)", failed.class)
	}
	body := reply.object()
	if _, asked := body["verification_workflow"]; asked && (reply.status < 300 || reply.status >= 400) {
		flow, _ := body["verification_workflow"].(map[string]any)
		return nil, rhText(flow, "id"), errRHVerification
	}
	if reply.status < 200 || reply.status > 299 {
		return nil, "", fmt.Errorf("Robinhood refused the login with HTTP status %d (credentials, MFA code or device)", reply.status)
	}
	token = &rhToken{Version: rhSessionFileVersion, Type: rhText(body, "token_type"), Access: rhText(body, "access_token"), Device: r.device}
	for _, field := range []struct{ value, name string }{{token.Access, "access token"}, {token.Type, "token type"}, {rhText(body, "refresh_token"), "refresh token"}} {
		if !rhSessionValue.MatchString(field.value) {
			return nil, "", fmt.Errorf("the login reply has no usable %s", field.name)
		}
	}
	return token, "", nil
}

type rhLoginResult struct {
	token  *rhToken
	reused bool
	path   string
}

func (s *rhSession) login(ctx context.Context, refused string, terminal *rhTerminal) (rhLoginResult, error) {
	credentials := robinhoodCredentials()
	if !credentials.complete() {
		return rhLoginResult{}, errors.New("credentials are missing; ROBINHOOD_USERNAME, ROBINHOOD_PASSWORD and ROBINHOOD_TOTP_SECRET must be set")
	}
	folder, err := openRHSessionFolder(credentials.username)
	if err != nil {
		return rhLoginResult{}, err
	}
	deadline, _ := ctx.Deadline()
	lock, err := folder.lock(ctx, deadline.Add(-rhLockMargin))
	if err != nil {
		return rhLoginResult{}, err
	}
	defer lock.Close()
	bootstrap := "run the bootstrap (" + rhBootstrapCommand + ") after fixing or removing it"
	stored, err := folder.readSession()
	if err != nil {
		if terminal == nil {
			return rhLoginResult{}, fmt.Errorf("the stored Robinhood session in %s is refused: %w; %s", folder.path, err, bootstrap)
		}
		terminal.say("ignoring the stored session: %v; a successful login replaces it", err)
		stored.token = nil
	}
	if latch := folder.readLatch(); terminal == nil && latch != nil {
		if stored.token == nil || latch.Identity == "" || latch.Identity == stored.identity {
			return rhLoginResult{}, fmt.Errorf("%w No login request was sent; verification is pending since %s.", errRHVerification, latch.Since)
		}
		if err := folder.remove(folder.name(".verification")); err != nil {
			return rhLoginResult{}, err
		}
	}
	device, err := folder.readDevice()
	if err != nil {
		if terminal == nil {
			return rhLoginResult{}, fmt.Errorf("the Robinhood device file in %s is refused: %w; %s", folder.path, err, bootstrap)
		}
		terminal.say("ignoring the device file: %v; a successful login replaces it", err)
	}
	written := device
	if stored.token != nil {
		device = stored.token.Device
	}
	if device == "" {
		device = newRHDeviceToken()
	}
	if device != written {
		if err := folder.write(folder.name(".device"), []byte(device+"\n")); err != nil {
			return rhLoginResult{}, err
		}
	}
	path := folder.sessionPath()
	if stored.token != nil && stored.token.Access != refused {
		reply, failed := s.client.roundTrip(ctx, rhCall{method: "GET", url: s.client.api.base + "/positions/?nonzero=true", contentType: rhFormContent, authorization: stored.token.authorization()})
		if failed == nil && reply.status == 200 {
			if err := folder.remove(folder.name(".verification")); err != nil {
				return rhLoginResult{}, err
			}
			return rhLoginResult{token: stored.token, reused: true, path: path}, nil
		}
	}
	code, err := credentials.code(time.Now())
	if err != nil {
		return rhLoginResult{}, err
	}
	request := rhTokenRequest{client: s.client, device: device, form: rhLoginForm(credentials, device, code)}
	token, workflow, err := request.send(ctx)
	if errors.Is(err, errRHVerification) {
		if terminal == nil {
			if latchErr := folder.setLatch(stored.identity); latchErr != nil {
				return rhLoginResult{}, fmt.Errorf("%w The verification latch was not saved: %v", err, latchErr)
			}
			return rhLoginResult{}, err
		}
		if err := terminal.verify(ctx, s.client, device, workflow); err != nil {
			return rhLoginResult{}, fmt.Errorf("the device verification did not finish: %w", err)
		}
		if token, _, err = request.send(ctx); errors.Is(err, errRHVerification) {
			err = errors.New("Robinhood asks for a device verification again")
		}
		if err != nil {
			err = fmt.Errorf("%w; %s", err, rhLoginAgain)
		}
	}
	if err != nil {
		return rhLoginResult{}, err
	}
	data, err := json.Marshal(token)
	if err == nil {
		err = folder.write(folder.name(".session.json"), append(data, '\n'))
	}
	if err == nil {
		err = folder.remove(folder.name(".verification"))
	}
	if err != nil {
		return rhLoginResult{}, fmt.Errorf("Robinhood accepted the login, but the session was not stored: %w", err)
	}
	return rhLoginResult{token: token, path: path}, nil
}

type rhTerminal struct {
	in    *os.File
	lines *bufio.Reader
	saved *unix.Termios
}

func openRHTerminal(in *os.File) *rhTerminal {
	saved, err := unix.IoctlGetTermios(int(in.Fd()), rhTerminalGet)
	if err != nil {
		return nil
	}
	return &rhTerminal{in: in, lines: bufio.NewReader(in), saved: saved}
}

func (t *rhTerminal) say(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[robinhood] "+format+"\n", args...)
}

func (t *rhTerminal) restore() { unix.IoctlSetTermios(int(t.in.Fd()), rhTerminalSet, t.saved) }

func (t *rhTerminal) secret(ctx context.Context, prompt string) (string, error) {
	hidden := *t.saved
	hidden.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(int(t.in.Fd()), rhTerminalSet, &hidden); err != nil {
		return "", errors.New("the terminal echo cannot be turned off")
	}
	defer t.restore()
	fmt.Fprint(os.Stderr, prompt)
	type answer struct {
		line string
		err  error
	}
	read := make(chan answer, 1)
	go func() {
		line, err := t.lines.ReadString('\n')
		read <- answer{line, err}
	}()
	select {
	case got := <-read:
		fmt.Fprintln(os.Stderr)
		if got.err != nil {
			return "", errors.New("the code could not be read from the terminal")
		}
		return strings.TrimSpace(got.line), nil
	case <-ctx.Done():
		return "", errors.New("no code was typed")
	}
}

func rhWait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return errors.New("the time limit of the login ended")
	case <-time.After(d):
		return nil
	}
}

func (t *rhTerminal) verify(ctx context.Context, client *rhClient, device, workflow string) error {
	ask := func(method, path, contentType string, payload []byte) map[string]any {
		reply, failed := client.roundTrip(ctx, rhCall{method: method, url: client.api.base + path, contentType: contentType, body: payload})
		if failed != nil || reply.status >= 300 && reply.status < 400 {
			return nil
		}
		return reply.object()
	}
	object := func(m map[string]any, key string) map[string]any {
		out, _ := m[key].(map[string]any)
		return out
	}
	if workflow == "" {
		return errors.New("the reply names no verification workflow")
	}
	t.say("Robinhood asks to verify this device")
	payload, err := json.Marshal(map[string]any{"device_id": device, "flow": "suv", "input": map[string]any{"workflow_id": workflow}})
	if err != nil {
		return err
	}
	machine := rhText(ask("POST", "/pathfinder/user_machine/", rhJSONContent, payload), "id")
	if machine == "" {
		return errors.New("Robinhood returned no verification id")
	}
	view := "/pathfinder/inquiries/" + url.PathEscape(machine) + "/user_view/"
	end := time.Now().Add(rhVerificationLimit)
	for validated := false; !validated; {
		if !time.Now().Before(end) {
			return errors.New("the verification was not approved in time")
		}
		if err := rhWait(ctx, rhVerificationPause); err != nil {
			return err
		}
		challenge := object(object(ask("GET", view, rhFormContent, nil), "context"), "sheriff_challenge")
		kind, status, id := rhText(challenge, "type"), rhText(challenge, "status"), url.PathEscape(rhText(challenge, "id"))
		switch {
		case kind == "prompt":
			t.say("Open the Robinhood app and approve this login")
			for !validated {
				if err := rhWait(ctx, rhVerificationPause); err != nil {
					return err
				}
				validated = rhText(ask("GET", "/push/"+id+"/get_prompts_status/", rhFormContent, nil), "challenge_status") == "validated"
			}
		case status == "validated":
			validated = true
		case (kind == "sms" || kind == "email") && status == "issued":
			code, err := t.secret(ctx, fmt.Sprintf("Enter the %s verification code sent to your device: ", kind))
			if err != nil {
				return err
			}
			reply := ask("POST", "/challenge/"+id+"/respond/", rhFormContent, []byte("response="+url.QueryEscape(code)))
			if validated = rhText(reply, "status") == "validated"; !validated {
				t.say("Robinhood did not accept the code")
			}
		}
	}
	for retries := rhWorkflowRetries; ; {
		reply := ask("POST", view, rhJSONContent, []byte(`{"sequence": 0, "user_input": {"status": "continue"}}`))
		status := rhText(object(reply, "verification_workflow"), "workflow_status")
		if status == rhWorkflowApproved || rhText(object(reply, "type_context"), "result") == rhWorkflowApproved {
			t.say("Robinhood approved the device")
			return nil
		}
		if status != rhWorkflowPending {
			retries--
		}
		if retries == 0 || !time.Now().Before(end) {
			return errors.New("Robinhood did not confirm the approval")
		}
		if err := rhWait(ctx, rhVerificationPause); err != nil {
			return err
		}
	}
}

func runRobinhoodLogin(args []string) int {
	fs := flag.NewFlagSet("robinhood-login", flag.ContinueOnError)
	configPath := fs.String("config", "scheduler/config.json", "Path to config file; the session folder is <its folder>/robinhood-session")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "robinhood-login: unexpected arguments: %v\n", fs.Args())
		return 2
	}
	dir, err := robinhoodSessionDirForConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "robinhood-login: %v\n", err)
		return 1
	}
	terminal := openRHTerminal(os.Stdin)
	if terminal == nil {
		fmt.Fprintln(os.Stderr, "robinhood-login needs an interactive terminal (docker compose run gives one; with systemd-run use --pty)")
		return 2
	}
	if !robinhoodCredentials().complete() {
		fmt.Fprintln(os.Stderr, "ROBINHOOD_USERNAME, ROBINHOOD_PASSWORD and ROBINHOOD_TOTP_SECRET must be set (for example from /opt/go-trader/.env)")
		return 1
	}
	if err := os.Setenv(robinhoodSessionDirEnv, dir); err != nil {
		fmt.Fprintf(os.Stderr, "robinhood-login: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "robinhood-login: session folder %s\n", dir)
	interrupted, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ctx, cancel := context.WithTimeout(interrupted, rhBootstrapLimit)
	defer cancel()
	session := robinhoodSession
	result, err := session.login(ctx, "", terminal)
	terminal.restore()
	if err != nil {
		if interrupted.Err() != nil {
			fmt.Fprintln(os.Stderr, "robinhood-login interrupted; the stored session is unchanged")
			return 130
		}
		fmt.Fprintln(os.Stderr, session.redact(rhLoginErrorPrefix+" "+err.Error()))
		return 1
	}
	session.adopt(result.token)
	verb := "stored"
	if result.reused {
		verb = "reused"
	}
	fmt.Fprintf(os.Stderr, "Robinhood session %s: %s (mode 0600)\n", verb, result.path)
	reader := &rhReader{session: session, client: session.client, token: *result.token, renewed: true}
	if _, err = reader.accountID(ctx, ""); err == nil {
		_, err = reader.holdings(ctx)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, session.redact("The session is stored, but the account read failed: "+err.Error()))
		return 1
	}
	fmt.Fprintln(os.Stderr, "Account and holdings read: ok")
	return 0
}
