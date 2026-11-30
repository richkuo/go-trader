package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

func runTuningActivation(args []string) int {
	return runTuningActivationTo(args, os.Stdout, os.Stderr)
}

func runTuningActivationTo(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("tuning-activation", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "scheduler/config.json", "Path to the config file")
	resolve := fs.String("resolve", "", "Operation id in manual_review to mark operator_resolved")
	confirm := fs.Bool("confirm-reviewed", false, "Confirm the strategy's fields and pause state were reviewed by hand")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "tuning-activation: unexpected arguments: %v\n", fs.Args())
		return 2
	}
	recordPath, err := tuningActivationRecordPath(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "tuning-activation: %v\n", err)
		return 1
	}
	if strings.TrimSpace(*resolve) == "" {
		doc, _, err := readTuningActivationFile(recordPath)
		if err != nil {
			fmt.Fprintf(stderr, "tuning-activation: %v\n", err)
			return 1
		}
		out, _ := json.MarshalIndent(doc, "", "  ")
		fmt.Fprintln(stdout, string(out))
		return 0
	}
	if !*confirm {
		fmt.Fprintln(stderr, "tuning-activation: --resolve needs --confirm-reviewed")
		return 2
	}
	raw, err := os.ReadFile(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "tuning-activation: %v\n", err)
		return 1
	}
	root, err := parseConfigRootStrict(raw)
	if err != nil {
		fmt.Fprintf(stderr, "tuning-activation: %v\n", err)
		return 1
	}
	if _, present := root[tuningActivationMarkerKey]; present {
		fmt.Fprintf(stderr, "tuning-activation: the config still carries the %s marker; restore the strategy's before-fields from the record, remove the marker, then resolve\n", tuningActivationMarkerKey)
		return 1
	}
	var resolved tuningActivationRecord
	err = updateTuningActivationRecord(recordPath, func(doc *tuningActivationFile) error {
		idx := doc.find(strings.TrimSpace(*resolve))
		if idx < 0 {
			return fmt.Errorf("no operation %q", *resolve)
		}
		rec := &doc.Operations[idx]
		if rec.State != tuningActManualReview {
			return fmt.Errorf("operation %s is %s; only manual_review can be resolved", rec.OperationID, rec.State)
		}
		now := time.Now().UTC()
		rec.State, rec.UpdatedAt = tuningActResolved, now
		rec.Detail = "an operator reviewed the config by hand and released the hold; the strategy stays paused until unpaused: " + rec.Detail
		resolved = *rec
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "tuning-activation: %v\n", err)
		return 1
	}
	out, _ := json.MarshalIndent(resolved, "", "  ")
	fmt.Fprintln(stdout, string(out))
	return 0
}
