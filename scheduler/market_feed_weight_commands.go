package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/user"
	"slices"
	"strconv"
	"syscall"
	"time"
)

const feedWeightStatusCommand = "feed-weight-status"

func configureSubcommandHLWeight(name string, args []string) {
	switch name {
	case feedWeightInitCommand, feedWeightStatusCommand, "feed-weight-release", "supervise", "healthcheck", "egress-anchor", "notify-broker":
		return
	}
	if !slices.Contains(knownSubcommands, name) && name != "candle-archive" {
		return
	}
	kind := "command:" + name
	if name == hlRequestHelperCommand {
		kind = "tool"
	}
	hlWeight.configure(feedAuthorityRoleEmbedded, kind, subcommandConfigPath(args), false, nil)
}

func configureSchedulerHLWeight(configPath, summary string, leaderboard bool) {
	kind, service := feedMemberKindScheduler, true
	switch {
	case summary != "":
		kind, service = "report:summary", false
	case leaderboard:
		kind, service = "report:leaderboard", false
	}
	hlWeight.configure(feedAuthorityRoleEmbedded, kind, configPath, service, nil)
}

func finishSubcommand(code int) int {
	hlWeight.stop()
	return code
}

func exitReport(code int) {
	os.Exit(finishSubcommand(code))
}

func hlWeightStartupLine() string {
	a := hlWeight.sharing()
	if a == nil {
		return fmt.Sprintf("shared weight: state=none directory=%s (no shared record evidence; requests stay under this process's own limits until evidence appears)", feedAuthorityDir())
	}
	if !a.isMember() {
		return feedAuthorityStartupLine(a)
	}
	return fmt.Sprintf("shared weight: member=%s kind=%s directory=%s clock=%s capability=%s", a.label(), a.kind, a.dir, feedBootClockSource, feedAuthorityV3Capability)
}

func forecastHLWeightMembership(kind string) []string {
	dir := feedAuthorityDir()
	required, evidence := hlSharedWeightRequired(), feedAuthorityEvidence(dir)
	switch {
	case evidence:
		return []string{fmt.Sprintf("shared weight: state=shared kind=%s joins as a member directory=%s required=%t", kind, dir, required)}
	case required:
		return []string{fmt.Sprintf("shared weight: state=unavailable kind=%s directory=%s required=true: no shared record exists, so ordinary Hyperliquid requests are refused until go-trader %s runs once as the service account", kind, dir, feedWeightInitCommand)}
	}
	return []string{fmt.Sprintf("shared weight: state=none kind=%s directory=%s required=false", kind, dir)}
}

func reportHLWeightMembership(notifier *MultiNotifier) {
	a := hlWeight.sharing()
	if a == nil || !a.isMember() {
		return
	}
	for _, ev := range a.sharedReport() {
		msg := formatFeedSharedAlert(ev, "shared weight member", a.kind, a.label())
		fmt.Printf("[feed-weight-shared] %s\n[feed-weight-shared] %s\n", ev.logLine(), msg)
		if notifier != nil && notifier.HasOwner() {
			notifier.SendOwnerDM(msg)
		}
	}
}

func runFeedWeightInit(args []string) int {
	fs := flag.NewFlagSet(feedWeightInitCommand, flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "usage: go-trader %s\n", feedWeightInitCommand)
		return 2
	}
	a := newFeedWeightReleaser(func(format string, v ...any) { fmt.Fprintf(os.Stderr, format+"\n", v...) })
	a.mayCreate = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*feedAuthorityLockWait+feedAuthorityStopBound)
	defer cancel()
	if err := a.tx(ctx, "init", func(t *feedAuthTx) error {
		t.dirty = true
		return nil
	}); err != nil {
		fmt.Fprintf(os.Stderr, "%s: refused: %v\n", feedWeightInitCommand, err)
		return 1
	}
	fmt.Printf("%s: the shared weight record %s is ready\n", feedWeightInitCommand, a.recordPath())
	return 0
}

type feedWeightStatusReport struct {
	State         string            `json:"state"`
	Required      bool              `json:"required"`
	Directory     string            `json:"directory"`
	RecordVersion int               `json:"record_version,omitempty"`
	RecordAgeS    int64             `json:"record_age_s,omitempty"`
	Error         string            `json:"error,omitempty"`
	Shared        *feedSharedStatus `json:"shared,omitempty"`
}

func feedWeightAccountNote(dir string) string {
	fi, err := os.Lstat(dir)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) == os.Geteuid() {
		return ""
	}
	name := strconv.Itoa(int(st.Uid))
	if u, err := user.LookupId(name); err == nil {
		name = u.Username
	}
	return fmt.Sprintf("; the directory belongs to account %s and this command runs as uid %d, so run it as that account", name, os.Geteuid())
}

func readFeedWeightStatus() feedWeightStatusReport {
	a := newFeedWeightReleaser(func(string, ...any) {})
	out := feedWeightStatusReport{State: "none", Required: hlSharedWeightRequired(), Directory: a.dir}
	if !feedAuthorityEvidence(a.dir) {
		if out.Required {
			out.State, out.Error = "unavailable", fmt.Sprintf("no shared weight record exists and %s=required forbids a new one; run go-trader %s once as the service account", hlSharedWeightEnv, feedWeightInitCommand)
		}
		return out
	}
	out.State = "unavailable"
	rec, load, detail, refusal := loadFeedAuthRecord(a.recordPath(), true)
	switch {
	case refusal != nil:
		out.Error = refusal.Detail + feedWeightAccountNote(a.dir)
		return out
	case load == feedAuthLoadAbsent:
		out.Error = "the record is missing and other evidence exists; the next participant rebuilds it"
		return out
	case load == feedAuthLoadPrevious || load == feedAuthLoadLegacy:
		out.RecordVersion = rec.Version
		out.Error = fmt.Sprintf("the record has version %d; the next participant migrates it to version %d", rec.Version, feedAuthorityVersion)
		return out
	case load != feedAuthLoadOK:
		out.Error = "the record is corrupt: " + detail
		return out
	}
	now, err := readFeedBoot(a.clock)
	if err != nil {
		out.Error = fmt.Sprintf("the boot clock is unavailable: %v", err)
		return out
	}
	out.RecordVersion = rec.Version
	if rec.BootID != now.Boot {
		out.Error = "the record is from an earlier boot; the next participant rebases it"
		return out
	}
	a.heapClock = newFeedAnchoredClock(a.clock)
	a.refreshView(rec, now)
	view := a.statusView()
	view.Registry, view.OwnerKey, view.Role, view.ConfigPath, view.Incarnation = "ok", "", "", "", ""
	if len(view.UnprovenOwners) > 0 {
		view.Registry = "reserve_unproven"
	}
	out.State, out.Shared, out.RecordAgeS = "shared", &view, max(now.Ns-rec.LastBootNs, 0)/int64(time.Second)
	return out
}

func runFeedWeightStatus(args []string) int {
	fs := flag.NewFlagSet(feedWeightStatusCommand, flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "usage: go-trader %s\n", feedWeightStatusCommand)
		return 2
	}
	report := readFeedWeightStatus()
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", feedWeightStatusCommand, err)
		return 1
	}
	fmt.Println(string(data))
	if report.Error != "" {
		return 1
	}
	return 0
}
