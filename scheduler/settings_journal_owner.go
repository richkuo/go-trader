package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	settingsJournalAccountRule = "as root or as the account that owns the state file"
	settingsJournalGiveFiles   = "stop the scheduler and give each state file, and the files beside it that start with its name, to the account of the scheduler (chown -h)"
	settingsJournalMoveUnit    = "if the scheduler runs as root, start it again, move its unit to the standard layout with scripts/migrate-service-layout.py (plan, then apply), and run the command in the new directory with the new config; if it runs as another account, " + settingsJournalGiveFiles + "; go-trader storage-inspect shows the journal state without this check"
	settingsJournalMaxLinks    = 40
)

type settingsJournalAccount struct{ uid, gid int }

func (a settingsJournalAccount) String() string {
	id := strconv.Itoa(a.uid)
	if u, err := user.LookupId(id); err == nil {
		return u.Username + " (uid " + id + ")"
	}
	return "uid " + id
}

func (a settingsJournalAccount) remedy() string {
	if a.uid == 0 {
		return settingsJournalMoveUnit
	}
	return "run the command as " + a.String()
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

type settingsJournalPathStep struct {
	dir, entry string
	dirInfo    fs.FileInfo
	entryInfo  fs.FileInfo
}

func settingsJournalPathSteps(path string) ([]settingsJournalPathStep, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	var steps []settingsJournalPathStep
	dir, rest, links := "/", strings.Split(abs, "/"), 0
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		s := settingsJournalPathStep{dir: dir, entry: filepath.Join(dir, name)}
		if s.dirInfo, err = os.Lstat(dir); err != nil {
			return nil, err
		}
		s.entryInfo, err = os.Lstat(s.entry)
		if errors.Is(err, fs.ErrNotExist) && len(rest) == 0 {
			return append(steps, s), nil
		}
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
		if s.entryInfo.Mode()&fs.ModeSymlink == 0 {
			dir = s.entry
			continue
		}
		if links++; links > settingsJournalMaxLinks {
			return nil, fmt.Errorf("%s has too many symbolic links", path)
		}
		target, err := os.Readlink(s.entry)
		if err != nil {
			return nil, err
		}
		if filepath.IsAbs(target) {
			dir = "/"
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	if len(steps) == 0 {
		return nil, fmt.Errorf("%s names no file", path)
	}
	return steps, nil
}

func (s settingsJournalPathStep) controlledBy(uid int, last bool) error {
	dir, err := settingsJournalAccountOf(s.dirInfo)
	if err != nil {
		return err
	}
	if dir.uid != 0 && dir.uid != uid {
		return fmt.Errorf("the directory %s belongs to %s", s.dir, dir)
	}
	if s.entryInfo != nil {
		entry, err := settingsJournalAccountOf(s.entryInfo)
		if err != nil {
			return err
		}
		if entry.uid != 0 && entry.uid != uid {
			return fmt.Errorf("%s belongs to %s", s.entry, entry)
		}
	}
	perm := s.dirInfo.Mode().Perm()
	if uid != 0 || (perm&0o002 == 0 && (perm&0o020 == 0 || dir.gid == 0)) || (!last && s.dirInfo.Mode()&fs.ModeSticky != 0) {
		return nil
	}
	return fmt.Errorf("other accounts can write in the directory %s (chmod go-w on it is enough when only the scheduler uses it)", s.dir)
}

func (c *settingsJournalCommand) stateAccount() (settingsJournalAccount, error) {
	var chosen settingsJournalAccount
	var from string
	var paths [][]settingsJournalPathStep
	for _, f := range c.layout.Files {
		if f.InMemory || (c.action == "inspect" && c.role != "" && c.role != f.Role) {
			continue
		}
		for _, p := range []string{f.Path, canonicalDBPath(f.Path)} {
			steps, err := settingsJournalPathSteps(p)
			if err != nil {
				return chosen, err
			}
			paths = append(paths, steps)
			last := steps[len(steps)-1]
			if last.entryInfo == nil {
				continue
			}
			owner, err := settingsJournalAccountOf(last.entryInfo)
			if err != nil {
				return chosen, err
			}
			if from != "" && owner.uid != chosen.uid {
				return chosen, fmt.Errorf("%s belongs to %s and %s to %s; one account must own every state file; %s", from, chosen, p, owner, settingsJournalGiveFiles)
			}
			chosen, from = owner, p
		}
	}
	if from == "" {
		return chosen, fmt.Errorf("no state file exists")
	}
	for _, steps := range paths {
		for i, s := range steps {
			if err := s.controlledBy(chosen.uid, i == len(steps)-1); err != nil {
				return chosen, fmt.Errorf("%s belongs to %s, but %w; %s", from, chosen, err, chosen.remedy())
			}
		}
	}
	return chosen, nil
}

func (c *settingsJournalCommand) takeAccount() error {
	euid := os.Geteuid()
	if euid != 0 {
		if c.action == "inspect" {
			return nil
		}
		for _, s := range c.specs {
			owner, err := settingsJournalStateAccount(s.StatePath)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if owner.uid != euid {
				return fmt.Errorf("%s belongs to %s, and a file that this account creates would lock the scheduler out; run the command %s", s.StatePath, owner, settingsJournalAccountRule)
			}
		}
		return nil
	}
	owner, err := c.stateAccount()
	if err != nil {
		return err
	}
	if err := settingsJournalFault("account", c.role); err != nil {
		return err
	}
	if owner.uid == 0 {
		return nil
	}
	if err := dropToSettingsJournalAccount(owner); err != nil {
		return fmt.Errorf("%w; %s", err, owner.remedy())
	}
	return nil
}

func dropToSettingsJournalAccount(a settingsJournalAccount) error {
	gid, groups := a.gid, []int(nil)
	if u, err := user.LookupId(strconv.Itoa(a.uid)); err == nil {
		if n, err := strconv.Atoi(u.Gid); err == nil {
			gid = n
		}
		ids, _ := u.GroupIds()
		for _, id := range ids {
			if n, err := strconv.Atoi(id); err == nil && n != 0 {
				groups = append(groups, n)
			}
		}
	}
	if gid == 0 {
		gid = a.uid
	}
	if syscall.Setgroups(groups) != nil || len(groups) == 0 {
		groups = []int{gid}
		if err := syscall.Setgroups(groups); err != nil {
			return fmt.Errorf("take the groups of %s: %w", a, err)
		}
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("take the group of %s: %w", a, err)
	}
	if err := syscall.Setuid(a.uid); err != nil {
		return fmt.Errorf("take the account %s: %w", a, err)
	}
	now, err := syscall.Getgroups()
	if err != nil || slices.Contains(now, 0) || os.Getuid() != a.uid || os.Geteuid() != a.uid || os.Getgid() != gid || os.Getegid() != gid || syscall.Setuid(0) == nil || syscall.Setgid(0) == nil {
		return fmt.Errorf("the root rights did not end (uid %d and %d, group %d and %d, groups %v, %v)", os.Getuid(), os.Geteuid(), os.Getgid(), os.Getegid(), now, err)
	}
	return nil
}
