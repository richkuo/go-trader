package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

const settingsJournalAccountRule = "as root or as the account that owns the state file"

type settingsJournalAccount struct{ uid, gid int }

func (a settingsJournalAccount) String() string {
	id := strconv.Itoa(a.uid)
	if u, err := user.LookupId(id); err == nil {
		return u.Username + " (uid " + id + ")"
	}
	return "uid " + id
}

func settingsJournalAccountOf(info fs.FileInfo) (settingsJournalAccount, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return settingsJournalAccount{}, fmt.Errorf("the owner of %s is unknown", info.Name())
	}
	return settingsJournalAccount{uid: int(st.Uid), gid: int(st.Gid)}, nil
}

func settingsJournalStateAccount(path string) (settingsJournalAccount, error) {
	info, err := os.Stat(path)
	if err != nil {
		return settingsJournalAccount{}, err
	}
	return settingsJournalAccountOf(info)
}

func (c *settingsJournalCommand) prepareLockFiles(spec settingsJournalFileSpec) error {
	main, err := settingsJournalStateAccount(spec.StatePath)
	if err != nil {
		return err
	}
	type lockFile struct {
		path  string
		owner settingsJournalAccount
	}
	var locks []lockFile
	for _, s := range c.specs {
		owner, err := settingsJournalStateAccount(s.StatePath)
		if errors.Is(err, fs.ErrNotExist) {
			owner, err = main, nil
		}
		if err != nil {
			return err
		}
		if euid := os.Geteuid(); euid == owner.uid {
			continue
		} else if euid != 0 {
			return fmt.Errorf("%s belongs to %s, and a file that this account creates would lock the scheduler out; run the command %s; nothing was changed", s.StatePath, owner, settingsJournalAccountRule)
		}
		locks = append(locks, lockFile{stateDBLockPath(s.StatePath), owner})
		if info, err := os.Lstat(s.Path); err != nil || info.Mode().IsRegular() {
			locks = append(locks, lockFile{stateDBLockPath(s.Path), owner})
		}
	}
	for _, l := range locks {
		info, err := os.Lstat(l.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("the lock file %s is not a regular file (%s); nothing was changed", l.path, info.Mode().Type())
		}
		if has, err := settingsJournalAccountOf(info); err != nil {
			return err
		} else if has.uid != l.owner.uid {
			return fmt.Errorf("the lock file %s belongs to %s, and the scheduler account %s cannot open it; run chown %d:%d on it first; nothing was changed", l.path, has, l.owner, l.owner.uid, l.owner.gid)
		}
	}
	for _, l := range locks {
		if err := createOwnedLockFile(l.path, l.owner); err != nil {
			return fmt.Errorf("give the lock file %s to %s: %w; no state or journal file was changed", l.path, l.owner, err)
		}
	}
	return nil
}

func createOwnedLockFile(path string, owner settingsJournalAccount) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(0o644); err != nil {
		return err
	}
	if err := f.Chown(owner.uid, owner.gid); err != nil {
		return err
	}
	if err := os.Link(f.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}
