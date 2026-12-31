package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	rhLoginErrorPrefix = "Robinhood login failed:"
	rhBootstrapCommand = "go-trader robinhood-login --config <config.json>"
	rhVerificationText = "Robinhood asks to verify this device, and go-trader never answers a verification prompt. Run once as the service user: " + rhBootstrapCommand + " (SKILL.md, Robinhood session)."
	rhUnreadableLatch  = "an unknown time (the latch file is unreadable)"

	rhSessionFileVersion = 1
	rhSessionFileMax     = 65536
	rhLatchFileMax       = 4096
	rhDeviceFileMax      = 256
	rhLockMargin         = 500 * time.Millisecond
	rhLockPollStart      = 50 * time.Millisecond
	rhLockPollMax        = 250 * time.Millisecond
)

var (
	rhDeviceToken   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	rhSessionValue  = regexp.MustCompile(`^[\x21-\x7e]+$`)
	rhLatchSince    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`)
	rhLatchIdentity = regexp.MustCompile(`^(absent|[0-9a-f]{64})$`)
)

type rhToken struct {
	Version int    `json:"version"`
	Type    string `json:"token_type"`
	Access  string `json:"access_token"`
	Device  string `json:"device_token"`
}

func (t rhToken) authorization() string { return t.Type + " " + t.Access }

type rhSessionFolder struct{ path, key string }

func (f rhSessionFolder) name(suffix string) string  { return "robinhood-" + f.key + suffix }
func (f rhSessionFolder) sessionPath() string        { return filepath.Join(f.path, f.name(".session.json")) }
func (f rhSessionFolder) refusal(check string) error { return rhFolderRefusal(f.path, check) }
func rhErrno(err error) string {
	var number syscall.Errno
	if errors.As(err, &number) {
		return fmt.Sprintf("[Errno %d] %s", int(number), number.Error())
	}
	return "file error"
}

func rhFolderRefusal(folder, check string) error {
	return fmt.Errorf("the Robinhood session folder %s='%s' %s", robinhoodSessionDirEnv, folder, check)
}

func openRHSessionFolder(username string) (rhSessionFolder, error) {
	folder := os.Getenv(robinhoodSessionDirEnv)
	refuse := func(check string) (rhSessionFolder, error) { return rhSessionFolder{}, rhFolderRefusal(folder, check) }
	if folder == "" {
		return rhSessionFolder{}, fmt.Errorf("%s is not set; go-trader sets it at startup to <config folder>/robinhood-session and never falls back to the home folder", robinhoodSessionDirEnv)
	}
	if !filepath.IsAbs(folder) {
		return refuse("is not an absolute path")
	}
	if filepath.Clean(folder) != folder || folder == "/" {
		return refuse("is not a normalized path")
	}
	parent, err := os.Stat(filepath.Dir(folder))
	if err != nil {
		return refuse(fmt.Sprintf("has no parent folder (%s)", rhErrno(err)))
	}
	if !parent.IsDir() {
		return refuse("has a parent that is not a folder")
	}
	created := false
	if err := os.Mkdir(folder, 0o700); err == nil {
		created = true
	} else if !errors.Is(err, os.ErrExist) {
		return refuse(fmt.Sprintf("cannot be created (%s)", rhErrno(err)))
	}
	fd, err := unix.Open(folder, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return refuse(fmt.Sprintf("is a symlink or not a folder (%s)", rhErrno(err)))
	}
	defer unix.Close(fd)
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return refuse(fmt.Sprintf("cannot be read (%s)", rhErrno(err)))
	}
	if int(info.Uid) != os.Geteuid() {
		return refuse(fmt.Sprintf("is owned by uid %d, not the running uid %d", info.Uid, os.Geteuid()))
	}
	if mode := info.Mode & 0o7777; created || mode&0o077 != 0 {
		if err := unix.Fchmod(fd, 0o700); err != nil {
			return refuse(fmt.Sprintf("mode cannot be set to 0700 (%s)", rhErrno(err)))
		}
		if !created {
			fmt.Fprintf(os.Stderr, "[robinhood] session folder %s had mode %04o; set it to 0700\n", folder, mode)
		}
	}
	if real, err := filepath.EvalSymlinks(folder); err != nil || real != folder {
		return refuse(fmt.Sprintf("is not canonical (it resolves to '%s')", real))
	}
	return rhSessionFolder{path: folder, key: strings.TrimPrefix(robinhoodAccountKeyFor(username), "robinhood:user-")}, nil
}

func (f rhSessionFolder) lock(ctx context.Context, until time.Time) (*os.File, error) {
	name := f.name(".lock")
	fd, err := unix.Open(filepath.Join(f.path, name), unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, f.refusal(fmt.Sprintf("is not writable: the session lock cannot be opened (%s)", rhErrno(err)))
	}
	file := os.NewFile(uintptr(fd), name)
	fail := func(err error) (*os.File, error) {
		file.Close()
		return nil, err
	}
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return fail(f.refusal(fmt.Sprintf("holds an unreadable session lock (%s)", rhErrno(err))))
	}
	if info.Mode&unix.S_IFMT != unix.S_IFREG {
		return fail(f.refusal(fmt.Sprintf("holds a session lock %s that is not a regular file", name)))
	}
	if int(info.Uid) != os.Geteuid() {
		return fail(f.refusal(fmt.Sprintf("holds a session lock %s owned by uid %d", name, info.Uid)))
	}
	if info.Mode&0o7777 != 0o600 {
		if err := unix.Fchmod(fd, 0o600); err != nil {
			return fail(f.refusal(fmt.Sprintf("holds a session lock %s whose mode cannot be set (%s)", name, rhErrno(err))))
		}
	}
	started := time.Now()
	for pause := rhLockPollStart; ; pause = min(pause*2, rhLockPollMax) {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return fail(f.refusal(fmt.Sprintf("holds a session lock %s that cannot be taken (%s)", name, rhErrno(err))))
		}
		left := time.Until(until)
		if left <= 0 || ctx.Err() != nil {
			return fail(fmt.Errorf("session lock busy: another Robinhood login held %s for %.1fs; this login sent no request", name, time.Since(started).Seconds()))
		}
		select {
		case <-ctx.Done():
		case <-time.After(min(pause, left)):
		}
	}
}

func (f rhSessionFolder) read(name string, limit int64) ([]byte, error) {
	fd, err := unix.Open(filepath.Join(f.path, name), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s is a symlink or cannot be opened (%s)", name, rhErrno(err))
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return nil, fmt.Errorf("%s cannot be read (%s)", name, rhErrno(err))
	}
	switch mode := info.Mode & 0o7777; {
	case info.Mode&unix.S_IFMT != unix.S_IFREG:
		return nil, fmt.Errorf("%s is not a regular file", name)
	case int(info.Uid) != os.Geteuid():
		return nil, fmt.Errorf("%s is owned by uid %d, not the running uid %d", name, info.Uid, os.Geteuid())
	case info.Nlink != 1:
		return nil, fmt.Errorf("%s has %d hard links, want 1", name, info.Nlink)
	case mode != 0o600:
		return nil, fmt.Errorf("%s has mode %04o, want 0600", name, mode)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read (%s)", name, rhErrno(err))
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is above the %d byte limit", name, limit)
	}
	return data, nil
}

func (f rhSessionFolder) write(name string, data []byte) error {
	failed := func(err error) error {
		return fmt.Errorf("a Robinhood session file operation failed (%s)", rhErrno(err))
	}
	suffix := make([]byte, 8)
	rand.Read(suffix)
	temporary := filepath.Join(f.path, "."+name+"."+hex.EncodeToString(suffix)+".tmp")
	fd, err := unix.Open(temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return failed(err)
	}
	file := os.NewFile(uintptr(fd), temporary)
	err = file.Chmod(0o600)
	if err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = os.Rename(temporary, filepath.Join(f.path, name))
	}
	if err != nil {
		os.Remove(temporary)
		return failed(err)
	}
	if err := f.sync(); err != nil {
		return failed(err)
	}
	return nil
}

func (f rhSessionFolder) sync() error {
	dir, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (f rhSessionFolder) remove(name string) error {
	err := os.Remove(filepath.Join(f.path, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = f.sync()
	}
	if err != nil {
		return fmt.Errorf("a Robinhood session file operation failed (%s)", rhErrno(err))
	}
	return nil
}

func rhBytesIdentity(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type rhStoredSession struct {
	token    *rhToken
	identity string
}

func (f rhSessionFolder) readSession() (rhStoredSession, error) {
	name := f.name(".session.json")
	data, err := f.read(name, rhSessionFileMax)
	if err != nil || data == nil {
		return rhStoredSession{identity: rhBytesIdentity(nil)}, err
	}
	stored := rhStoredSession{identity: rhBytesIdentity(data)}
	var token rhToken
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&token) != nil || d.Decode(&struct{}{}) != io.EOF {
		return stored, fmt.Errorf("%s is not a session record", name)
	}
	if token.Version != rhSessionFileVersion {
		return stored, fmt.Errorf("%s has version %d, want %d", name, token.Version, rhSessionFileVersion)
	}
	for _, field := range []struct{ name, value string }{{"access_token", token.Access}, {"device_token", token.Device}, {"token_type", token.Type}} {
		if !rhSessionValue.MatchString(field.value) {
			return stored, fmt.Errorf("%s field %s is not a non-empty printable string", name, field.name)
		}
	}
	if !rhDeviceToken.MatchString(token.Device) {
		return stored, fmt.Errorf("%s field device_token is not a device token", name)
	}
	stored.token = &token
	return stored, nil
}

func (f rhSessionFolder) readDevice() (string, error) {
	name := f.name(".device")
	data, err := f.read(name, rhDeviceFileMax)
	if err != nil || data == nil {
		return "", err
	}
	device := strings.TrimSpace(string(data))
	if !rhDeviceToken.MatchString(device) {
		return "", fmt.Errorf("%s does not hold a device token", name)
	}
	return device, nil
}

func newRHDeviceToken() string {
	raw := make([]byte, 16)
	rand.Read(raw)
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
}

type rhLatch struct {
	Identity string `json:"session_sha256"`
	Since    string `json:"since"`
}

func (f rhSessionFolder) readLatch() *rhLatch {
	data, err := f.read(f.name(".verification"), rhLatchFileMax)
	if err == nil && data == nil {
		return nil
	}
	var latch rhLatch
	if err != nil || json.Unmarshal(data, &latch) != nil || !rhLatchIdentity.MatchString(latch.Identity) {
		return &rhLatch{Since: rhUnreadableLatch}
	}
	if !rhLatchSince.MatchString(latch.Since) {
		latch.Since = "an unknown time"
	}
	return &latch
}

func (f rhSessionFolder) setLatch(identity string) error {
	return f.write(f.name(".verification"), fmt.Appendf(nil, "{\"session_sha256\": \"%s\", \"since\": \"%s\"}\n", identity, time.Now().UTC().Format("2006-01-02T15:04:05Z")))
}
