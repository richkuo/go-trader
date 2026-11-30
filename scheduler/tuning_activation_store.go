package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	tuningActivationRecordSuffix = ".tuning_activation.json"
	tuningActivationRecordSchema = "tuning_activations/v1"
	tuningActivationMarkerKey    = "tuning_activation"
	tuningActivationMarkerSchema = "tuning_activation_marker/v1"
	tuningActivationLockSuffix   = ".lock"
	tuningActivationLockWait     = 8 * time.Second

	tuningActPendingWrite = "pending_write"
	tuningActWritten      = "written"
	tuningActActivated    = "activated"
	tuningActApplied      = "applied"
	tuningActRefused      = "refused"
	tuningActManualReview = "manual_review"
	tuningActResolved     = "operator_resolved"
)

type tuningFieldState struct {
	Present bool            `json:"present"`
	Value   json.RawMessage `json:"value,omitempty"`
}

type tuningOperationKey struct {
	RunID         string `json:"run_id"`
	StrategyID    string `json:"strategy_id"`
	SuggestionKey string `json:"suggestion_key"`
}

func (k tuningOperationKey) id() string {
	sum := sha256.Sum256([]byte(tuningPromotionKey(k.RunID, k.StrategyID, k.SuggestionKey)))
	return hex.EncodeToString(sum[:16])
}

type tuningActivationStorage struct {
	Role      string `json:"role"`
	DBPath    string `json:"db_path"`
	Partition string `json:"partition"`
	StorageID string `json:"storage_id"`
}

type tuningTypedPatch struct {
	Dimension string                     `json:"dimension"`
	Set       map[string]json.RawMessage `json:"set"`
	Remove    []string                   `json:"remove,omitempty"`
}

func (p tuningTypedPatch) touchedFields() []string {
	seen := map[string]bool{}
	var out []string
	for k := range p.Set {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, k := range p.Remove {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

type tuningActivationRecord struct {
	OperationID        string                      `json:"operation_id"`
	Operation          tuningOperationKey          `json:"operation"`
	Dimension          string                      `json:"dimension"`
	ConfigPath         string                      `json:"config_path"`
	Storage            tuningActivationStorage     `json:"storage"`
	EvidenceDigest     string                      `json:"evidence_digest"`
	ExpectedPostDigest string                      `json:"expected_post_digest"`
	Patch              tuningTypedPatch            `json:"patch"`
	Before             map[string]tuningFieldState `json:"before"`
	After              map[string]tuningFieldState `json:"after"`
	IncumbentDigest    string                      `json:"incumbent_digest"`
	Generation         string                      `json:"generation"`
	State              string                      `json:"state"`
	Reason             string                      `json:"reason,omitempty"`
	Detail             string                      `json:"detail,omitempty"`
	CreatedAt          time.Time                   `json:"created_at"`
	UpdatedAt          time.Time                   `json:"updated_at"`
	WrittenAt          *time.Time                  `json:"written_at,omitempty"`
	ActivatedAt        *time.Time                  `json:"activated_at,omitempty"`
	AppliedAt          *time.Time                  `json:"applied_at,omitempty"`
}

func (r tuningActivationRecord) holds() bool {
	switch r.State {
	case tuningActPendingWrite, tuningActWritten, tuningActActivated, tuningActManualReview:
		return true
	}
	return false
}

func (r tuningActivationRecord) inFlight() bool {
	switch r.State {
	case tuningActPendingWrite, tuningActWritten, tuningActActivated:
		return true
	}
	return false
}

type tuningActivationFile struct {
	Schema     string                   `json:"schema"`
	Operations []tuningActivationRecord `json:"operations"`
}

type tuningActivationMarker struct {
	Schema          string                      `json:"schema"`
	OperationID     string                      `json:"operation_id"`
	Operation       tuningOperationKey          `json:"operation"`
	Dimension       string                      `json:"dimension"`
	Generation      string                      `json:"generation"`
	IncumbentDigest string                      `json:"incumbent_digest"`
	Before          map[string]tuningFieldState `json:"before"`
	After           map[string]tuningFieldState `json:"after"`
}

func tuningActivationRecordPath(configPath string) (string, error) {
	if strings.TrimSpace(configPath) == "" {
		return "", errors.New("config path is not configured")
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve config symlink %s: %w", abs, err)
	}
	return filepath.Join(filepath.Dir(resolved), filepath.Base(resolved)+tuningActivationRecordSuffix), nil
}

func resolvedTuningConfigPath(configPath string) (string, error) {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func lockTuningActivationRecord(recordPath string) (func(), error) {
	f, err := os.OpenFile(recordPath+tuningActivationLockSuffix, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open tuning activation lock: %w", err)
	}
	deadline := time.Now().Add(tuningActivationLockWait)
	for {
		ferr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if ferr == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(ferr, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("lock tuning activation record: %w", ferr)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("the tuning activation record is locked by another process; retry in a moment")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

var errTuningActivationRecordUnreadable = errors.New("tuning activation record is unreadable")

func readTuningActivationFile(recordPath string) (tuningActivationFile, bool, error) {
	if tuningActivationReadHook != nil {
		if err := tuningActivationReadHook(recordPath); err != nil {
			return tuningActivationFile{}, false, fmt.Errorf("%w: %v", errTuningActivationRecordUnreadable, err)
		}
	}
	raw, err := os.ReadFile(recordPath)
	if errors.Is(err, os.ErrNotExist) {
		return tuningActivationFile{Schema: tuningActivationRecordSchema}, false, nil
	}
	if err != nil {
		return tuningActivationFile{}, false, fmt.Errorf("%w: %v", errTuningActivationRecordUnreadable, err)
	}
	var doc tuningActivationFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return tuningActivationFile{}, true, fmt.Errorf("%w: %v", errTuningActivationRecordUnreadable, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return tuningActivationFile{}, true, fmt.Errorf("%w: trailing data", errTuningActivationRecordUnreadable)
	}
	if doc.Schema != tuningActivationRecordSchema {
		return tuningActivationFile{}, true, fmt.Errorf("%w: schema %q", errTuningActivationRecordUnreadable, doc.Schema)
	}
	seen := map[string]bool{}
	for _, rec := range doc.Operations {
		if rec.OperationID == "" || rec.OperationID != rec.Operation.id() || seen[rec.OperationID] {
			return tuningActivationFile{}, true, fmt.Errorf("%w: operation id %q does not bind its operation key", errTuningActivationRecordUnreadable, rec.OperationID)
		}
		seen[rec.OperationID] = true
	}
	return doc, true, nil
}

var tuningActivationReadHook func(path string) error

var tuningActivationWriteHook func(stage string) error

func writeTuningActivationFile(recordPath string, doc tuningActivationFile) error {
	if tuningActivationWriteHook != nil {
		if err := tuningActivationWriteHook("record"); err != nil {
			return err
		}
	}
	doc.Schema = tuningActivationRecordSchema
	if doc.Operations == nil {
		doc.Operations = []tuningActivationRecord{}
	}
	return writeTuningJSON(recordPath, doc)
}

func (doc *tuningActivationFile) find(opID string) int {
	for i := range doc.Operations {
		if doc.Operations[i].OperationID == opID {
			return i
		}
	}
	return -1
}

func updateTuningActivationRecord(recordPath string, fn func(doc *tuningActivationFile) error) error {
	release, err := lockTuningActivationRecord(recordPath)
	if err != nil {
		return err
	}
	defer release()
	doc, _, err := readTuningActivationFile(recordPath)
	if err != nil {
		return err
	}
	if err := fn(&doc); err != nil {
		return err
	}
	return writeTuningActivationFile(recordPath, doc)
}

func upsertTuningActivationRecord(recordPath string, rec tuningActivationRecord) error {
	return updateTuningActivationRecord(recordPath, func(doc *tuningActivationFile) error {
		if idx := doc.find(rec.OperationID); idx >= 0 {
			doc.Operations[idx] = rec
		} else {
			doc.Operations = append(doc.Operations, rec)
		}
		return nil
	})
}

func removeTuningActivationRecord(recordPath, opID, wantState string) error {
	return updateTuningActivationRecord(recordPath, func(doc *tuningActivationFile) error {
		idx := doc.find(opID)
		if idx < 0 {
			return nil
		}
		if doc.Operations[idx].State != wantState {
			return fmt.Errorf("operation %s is %s, not %s; it is kept", opID, doc.Operations[idx].State, wantState)
		}
		doc.Operations = append(doc.Operations[:idx], doc.Operations[idx+1:]...)
		return nil
	})
}

func canonicalTuningValue(raw json.RawMessage) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("trailing data after JSON document")
	}
	return v, nil
}

func tuningConfigDigest(raw []byte) (string, error) {
	v, err := canonicalTuningValue(raw)
	if err != nil {
		return "", fmt.Errorf("parse config: %w", err)
	}
	root, ok := v.(map[string]any)
	if !ok {
		return "", errors.New("config is not a JSON object")
	}
	delete(root, tuningActivationMarkerKey)
	canon, err := json.Marshal(root)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

func tuningRootDigest(root map[string]json.RawMessage) (string, error) {
	raw, err := json.Marshal(root)
	if err != nil {
		return "", err
	}
	return tuningConfigDigest(raw)
}

func parseConfigRootStrict(raw []byte) (map[string]json.RawMessage, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		if err == nil {
			err = errors.New("config is not a JSON object")
		}
		return nil, fmt.Errorf("parse config: %w", err)
	}
	return root, nil
}

func tuningMarkerFromRoot(root map[string]json.RawMessage) (*tuningActivationMarker, bool, error) {
	raw, ok := root[tuningActivationMarkerKey]
	if !ok {
		return nil, false, nil
	}
	var m tuningActivationMarker
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, true, fmt.Errorf("the config's %s marker is unreadable: %v", tuningActivationMarkerKey, err)
	}
	if m.Schema != tuningActivationMarkerSchema || m.OperationID == "" || m.OperationID != m.Operation.id() {
		return nil, true, fmt.Errorf("the config's %s marker does not bind an operation", tuningActivationMarkerKey)
	}
	return &m, true, nil
}

func strategyItemIndex(list []json.RawMessage, strategyID string) (int, error) {
	idx := -1
	for i, raw := range list {
		if strategyRawID(raw) != strategyID {
			continue
		}
		if idx >= 0 {
			return -1, fmt.Errorf("%w: %s", errTuningStrategyDup, strategyID)
		}
		idx = i
	}
	if idx < 0 {
		return -1, fmt.Errorf("%w: %s", errTuningStrategyMissing, strategyID)
	}
	return idx, nil
}

func strategyFieldStates(root map[string]json.RawMessage, strategyID string, fields []string) (map[string]tuningFieldState, error) {
	list, err := configStrategies(root)
	if err != nil {
		return nil, err
	}
	idx, err := strategyItemIndex(list, strategyID)
	if err != nil {
		return nil, err
	}
	var item map[string]json.RawMessage
	if err := json.Unmarshal(list[idx], &item); err != nil {
		return nil, fmt.Errorf("parse strategy %s: %w", strategyID, err)
	}
	out := make(map[string]tuningFieldState, len(fields))
	for _, f := range fields {
		if v, ok := item[f]; ok {
			compact, err := compactTuningJSON(v)
			if err != nil {
				return nil, err
			}
			out[f] = tuningFieldState{Present: true, Value: compact}
		} else {
			out[f] = tuningFieldState{}
		}
	}
	return out, nil
}

func setStrategyFieldStates(root map[string]json.RawMessage, strategyID string, states map[string]tuningFieldState) error {
	list, err := configStrategies(root)
	if err != nil {
		return err
	}
	idx, err := strategyItemIndex(list, strategyID)
	if err != nil {
		return err
	}
	var item map[string]json.RawMessage
	if err := json.Unmarshal(list[idx], &item); err != nil {
		return fmt.Errorf("parse strategy %s: %w", strategyID, err)
	}
	keys := make([]string, 0, len(states))
	for k := range states {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		st := states[k]
		if st.Present {
			item[k] = append(json.RawMessage(nil), st.Value...)
		} else {
			delete(item, k)
		}
	}
	nb, err := json.Marshal(item)
	if err != nil {
		return err
	}
	list[idx] = nb
	return setConfigStrategies(root, list)
}

func fieldStatesEqual(a, b map[string]tuningFieldState) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || av.Present != bv.Present {
			return false
		}
		if av.Present && !canonicalJSONEqual(av.Value, bv.Value) {
			return false
		}
	}
	return true
}

func cloneRawRoot(root map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(root))
	for k, v := range root {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out
}

func encodeConfigRoot(root map[string]json.RawMessage) ([]byte, error) {
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func writeConfigBytesDurably(configPath string, data []byte) (renamed bool, err error) {
	if tuningActivationWriteHook != nil {
		if err := tuningActivationWriteHook("config"); err != nil {
			return false, err
		}
	}
	dir := filepath.Dir(configPath)
	tmp, err := os.CreateTemp(dir, "go-trader-config-*.json")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, configPath); err != nil {
		return false, err
	}
	cleanup = false
	if tuningActivationWriteHook != nil {
		if err := tuningActivationWriteHook("config_synced"); err != nil {
			return true, err
		}
	}
	d, err := os.Open(dir)
	if err != nil {
		return true, fmt.Errorf("open config directory for sync: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return true, fmt.Errorf("sync config directory: %w", err)
	}
	return true, nil
}

type tuningActivationHold struct {
	StrategyID  string
	OperationID string
	State       string
	Reason      string
}

func tuningActivationDiskHolds(configPath string) (map[string]tuningActivationHold, error) {
	holds := map[string]tuningActivationHold{}
	recordPath, err := tuningActivationRecordPath(configPath)
	if err != nil {
		return holds, err
	}
	var firstErr error
	doc, _, rerr := readTuningActivationFile(recordPath)
	if rerr != nil {
		firstErr = rerr
	} else {
		for _, rec := range doc.Operations {
			if rec.holds() {
				holds[rec.Operation.StrategyID] = tuningActivationHold{StrategyID: rec.Operation.StrategyID, OperationID: rec.OperationID, State: rec.State, Reason: rec.Reason}
			}
		}
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		if firstErr == nil {
			firstErr = err
		}
		return holds, firstErr
	}
	root, err := parseConfigRootStrict(raw)
	if err != nil {
		if firstErr == nil {
			firstErr = err
		}
		return holds, firstErr
	}
	marker, present, merr := tuningMarkerFromRoot(root)
	if present && marker != nil {
		if _, ok := holds[marker.Operation.StrategyID]; !ok {
			holds[marker.Operation.StrategyID] = tuningActivationHold{StrategyID: marker.Operation.StrategyID, OperationID: marker.OperationID, State: "marked", Reason: "the config carries an unacknowledged activation marker"}
		}
	}
	if merr != nil && firstErr == nil {
		firstErr = merr
	}
	return holds, firstErr
}

func strategyPausedInRoot(root map[string]json.RawMessage, strategyID string) (bool, bool) {
	list, err := configStrategies(root)
	if err != nil {
		return false, false
	}
	for _, raw := range list {
		if strategyRawID(raw) != strategyID {
			continue
		}
		var item struct {
			Paused bool `json:"paused"`
		}
		if json.Unmarshal(raw, &item) != nil {
			return false, true
		}
		return item.Paused, true
	}
	return false, false
}

func tuningActivationConfigWriteRefusal(configPath string, next []byte) error {
	recordPath, err := tuningActivationRecordPath(configPath)
	if err != nil {
		return nil
	}
	if _, statErr := os.Stat(recordPath); errors.Is(statErr, os.ErrNotExist) {
		if cur, rerr := os.ReadFile(configPath); rerr == nil && !bytes.Contains(cur, []byte(`"`+tuningActivationMarkerKey+`"`)) && !bytes.Contains(next, []byte(`"`+tuningActivationMarkerKey+`"`)) {
			return nil
		}
	}
	nextRoot, err := parseConfigRootStrict(next)
	if err != nil {
		return err
	}
	if _, ok := nextRoot[tuningActivationMarkerKey]; ok {
		return tuningHoldErrorf("the config write carries the %s marker, which only the scheduler's activation commit may write", tuningActivationMarkerKey)
	}
	doc, _, rerr := readTuningActivationFile(recordPath)
	if rerr != nil {
		return tuningHoldErrorf("config write refused: %v; resolve the record (see the dashboard tuning recovery procedure) before changing the config", rerr)
	}
	if cur, cerr := os.ReadFile(configPath); cerr == nil {
		if curRoot, perr := parseConfigRootStrict(cur); perr == nil {
			if m, present, _ := tuningMarkerFromRoot(curRoot); present {
				sid := "unknown"
				if m != nil {
					sid = m.Operation.StrategyID
				}
				return tuningHoldErrorf("config write refused: a tuning activation for strategy %q is not acknowledged yet; the scheduler finishes or restores it at its next cycle boundary", sid)
			}
		}
	}
	for _, rec := range doc.Operations {
		if rec.inFlight() {
			return tuningHoldErrorf("config write refused: the tuning activation for strategy %q is %s; the scheduler finishes or restores it at its next cycle boundary", rec.Operation.StrategyID, rec.State)
		}
		if rec.holds() {
			paused, found := strategyPausedInRoot(nextRoot, rec.Operation.StrategyID)
			if found && !paused {
				return tuningHoldErrorf("unpause refused: strategy %q is held by tuning activation %s (%s: %s); an operator must resolve the activation first", rec.Operation.StrategyID, rec.OperationID, rec.State, rec.Reason)
			}
		}
	}
	return nil
}

type tuningActivationHoldError struct{ msg string }

func (e *tuningActivationHoldError) Error() string { return e.msg }

func tuningHoldErrorf(format string, args ...any) error {
	return &tuningActivationHoldError{msg: fmt.Sprintf(format, args...)}
}

func tuningActivationEntryHold(configPath string) func(string) string {
	return func(strategyID string) string {
		holds, err := tuningActivationDiskHolds(configPath)
		if h, ok := holds[strategyID]; ok {
			return fmt.Sprintf("strategy %q has a pending tuning activation (%s %s); entries wait until the scheduler verifies or restores it", strategyID, h.OperationID, h.State)
		}
		if err != nil {
			return fmt.Sprintf("the tuning activation state cannot be read (%v), so this entry cannot prove no activation is pending", err)
		}
		return ""
	}
}
