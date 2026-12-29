package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const settingsJournalCommandUsage = "Usage: go-trader settings-journal <inspect|reset|drop-source|compact> [--config <path>] [--role <primary|paper|paper:<id>>] [--json] [--leave-source] [--discard-history] [--kind <state|journal>] [--apply]\nRun reset, drop-source and compact " + settingsJournalAccountRule + "."

type settingsJournalCommand struct {
	action  string
	cfg     *Config
	layout  storageLayout
	ident   storageIdentityMap
	specs   []settingsJournalFileSpec
	role    storageRole
	kind    string
	leave   bool
	discard bool
	apply   bool
	out     io.Writer
}

func runSettingsJournalCommand(args []string) int {
	if len(args) == 0 || !slices.Contains([]string{"inspect", "reset", "drop-source", "compact"}, args[0]) {
		fmt.Fprintln(os.Stderr, settingsJournalCommandUsage)
		return 2
	}
	action := args[0]
	flags := flag.NewFlagSet("settings-journal "+action, flag.ContinueOnError)
	configPath := flags.String("config", "scheduler/config.json", "Path to config file")
	role := flags.String("role", "", "State file role")
	jsonOut := flags.Bool("json", false, "Print the inspection as JSON")
	leave := flags.Bool("leave-source", false, "Start an empty journal and keep the old tables in the state file")
	discard := flags.Bool("discard-history", false, "Confirm the loss of old tables that no journal file holds")
	kind := flags.String("kind", "", "File to compact: state or journal")
	apply := flags.Bool("apply", false, "Make the change")
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if flags.NArg() > 0 || (*jsonOut && action != "inspect") || (*leave && action != "reset") || (*discard && action != "drop-source") || (*apply && action == "inspect") ||
		(action != "compact" && *kind != "") || (action == "compact" && *kind != settingsJournalCompactState && *kind != settingsJournalCompactJournal) {
		fmt.Fprintln(os.Stderr, settingsJournalCommandUsage)
		return 2
	}
	cfg, err := loadConfigQuietForJSON(*configPath, *jsonOut)
	if err != nil {
		fmt.Fprintf(os.Stderr, "settings-journal: failed to load config %s: %v\n", *configPath, err)
		return 1
	}
	c := settingsJournalCommand{action: action, cfg: cfg, role: storageRole(*role), kind: *kind, leave: *leave, discard: *discard, apply: *apply, out: os.Stdout}
	if err := c.resolve(); err != nil {
		fmt.Fprintf(os.Stderr, "settings-journal: %v\n", err)
		return 1
	}
	if err := c.takeAccount(); err != nil {
		fmt.Fprintf(os.Stderr, "settings-journal %s refused: %v; nothing was changed\n", action, err)
		return 1
	}
	if action == "inspect" {
		err = c.inspect(*jsonOut)
	} else {
		err = c.change()
	}
	var unproven *settingsJournalUnproven
	if errors.As(err, &unproven) {
		fmt.Fprintf(os.Stderr, "settings-journal %s: %v\n", action, err)
		return 3
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "settings-journal %s refused: %v\n", action, err)
		return 1
	}
	return 0
}

func (c *settingsJournalCommand) resolve() error {
	var err error
	if c.layout, err = resolveStorageLayout(c.cfg); err != nil {
		return err
	}
	if c.ident, err = buildStorageIdentityMap(c.cfg, c.layout); err != nil {
		return err
	}
	c.specs = c.layout.journalFiles()
	if c.role == "" {
		if c.action == "inspect" {
			return nil
		}
		if len(c.specs) != 1 {
			return fmt.Errorf("the config names %d state files; choose one with --role", len(c.specs))
		}
		c.role = c.specs[0].Role
	}
	if !slices.ContainsFunc(c.specs, func(s settingsJournalFileSpec) bool { return s.Role == c.role }) {
		return fmt.Errorf("the config has no state file with role %q", c.role)
	}
	return nil
}

type settingsJournalInspectReport struct {
	Role      string                    `json:"role"`
	StatePath string                    `json:"state_path"`
	Journal   settingsJournalInspection `json:"journal"`
}

func (c *settingsJournalCommand) inspect(asJSON bool) error {
	reports := []settingsJournalInspectReport{}
	for _, s := range c.specs {
		if c.role != "" && s.Role != c.role {
			continue
		}
		r := settingsJournalInspectReport{Role: string(s.Role), StatePath: s.StatePath}
		db, err := openStateDBInspect(s.StatePath)
		if err != nil {
			r.Journal = settingsJournalInspection{Error: "unavailable: " + err.Error()}
		} else {
			r.Journal = inspectSettingsJournalPair(db, c.specs, s.Role, c.ident.fileIdentity(s.Role))
			db.Close()
		}
		reports = append(reports, r)
	}
	if asJSON {
		enc := json.NewEncoder(c.out)
		enc.SetIndent("", "  ")
		return enc.Encode(reports)
	}
	for _, r := range reports {
		fmt.Fprintf(c.out, "%s: %s\n", r.Role, r.StatePath)
		for _, line := range formatSettingsJournalInspection(&r.Journal) {
			fmt.Fprintln(c.out, line)
		}
	}
	return nil
}

func (c *settingsJournalCommand) change() error {
	var spec settingsJournalFileSpec
	for _, s := range c.specs {
		if s.Role == c.role {
			spec = s
		}
	}
	for _, s := range c.specs {
		if s.StatePath == spec.Path {
			return fmt.Errorf("%s is the %s state file", spec.Path, s.Role)
		}
	}
	if _, err := os.Stat(spec.StatePath); err != nil {
		return err
	}
	if c.apply {
		if c.action == "compact" {
			release, err := acquireBackfillOwnership(c.cfg)
			if err != nil {
				return settingsJournalLockError(err)
			}
			defer release()
		} else {
			owned, err := acquireStateOwnershipAs(c.layout.Files, "")
			if err != nil {
				return settingsJournalLockError(err)
			}
			defer owned.Release()
		}
		for _, s := range c.specs {
			if info, err := os.Lstat(s.Path); err == nil && !info.Mode().IsRegular() {
				continue
			}
			lock, err := acquireStateDBLockAs(s.Path, "")
			if err != nil {
				return settingsJournalLockError(err)
			}
			defer lock.Release()
		}
	}
	switch c.action {
	case "reset":
		return c.reset(spec)
	case "compact":
		return c.compact(spec)
	}
	return c.dropSource(spec)
}

func settingsJournalLockError(err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w; the scheduler account must own each lock file, so correct the owner first; no state or journal file was changed", err)
	}
	return err
}

func openSettingsJournalStateFile(path string) (*sql.DB, error) {
	q := url.Values{}
	q.Add("mode", "rw")
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", stateDBBusyTimeoutMillis))
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (c *settingsJournalCommand) stateSide(path string) (settingsJournalStateSide, map[string]string, error) {
	db, err := openStateDBInspect(path)
	if err != nil {
		return settingsJournalStateSide{}, nil, err
	}
	defer db.Close()
	side, err := loadSettingsJournalStateSide(context.Background(), db.db, nil)
	if err != nil {
		return side, nil, err
	}
	meta, err := readEmbeddedSettingsJournalMeta(context.Background(), db.db)
	return side, meta, err
}

func (c *settingsJournalCommand) reset(spec settingsJournalFileSpec) error {
	side, meta, err := c.stateSide(spec.StatePath)
	if err != nil {
		return err
	}
	source := stateJournalSourceNone
	switch {
	case side.Present && side.Source == stateJournalSourceEmbedded, !side.Present && meta["schema_version"] == settingsJournalSchemaVersion:
		source = stateJournalSourceEmbedded
	case side.Present && (side.Source == stateJournalSourceLeft || side.Source == stateJournalSourceDropping):
		source = stateJournalSourceLeft
	}
	if source == stateJournalSourceEmbedded && c.leave {
		source = stateJournalSourceLeft
	}
	old := side.JournalID
	if old == "" {
		old = "unnamed-" + time.Now().UTC().Format("20060102T150405Z")
	}
	kept := strings.TrimSuffix(spec.Path, ".db") + "." + old + ".db"
	var moves [][2]string
	for _, suffix := range []string{"-wal", "-shm", "-journal", ""} {
		if _, err := os.Lstat(spec.Path + suffix); err == nil {
			moves = append(moves, [2]string{spec.Path + suffix, kept + suffix})
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, m := range moves {
		if _, err := os.Lstat(m[1]); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s already exists (%v); move it away first", m[1], err)
		}
	}
	next := map[string]string{
		stateJournalSourceNone:     "the next scheduler start creates an empty journal",
		stateJournalSourceLeft:     "the next scheduler start creates an empty journal; the old tables stay in the state file and are no evidence; drop-source --discard-history removes them",
		stateJournalSourceEmbedded: "the next scheduler start copies the old journal tables from the state file into a new journal file",
	}[source]
	if !c.apply {
		for _, m := range moves {
			fmt.Fprintf(c.out, "would rename %s to %s\n", m[0], m[1])
		}
		fmt.Fprintf(c.out, "dry run: %s; add --apply to make the change\n", next)
		return nil
	}
	db, err := openSettingsJournalStateFile(spec.StatePath)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ddl := range stateCommitDDL {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("create the state commit tables: %w", err)
		}
	}
	now := formatTime(time.Now().UTC())
	if source == stateJournalSourceEmbedded {
		if err := admitSettingsJournalMigration(ctx, tx, c.specs, spec.Path); err != nil {
			return err
		}
	}
	if side.Present {
		if _, err := tx.ExecContext(ctx, `UPDATE state_journal_pair SET journal_id = ?, stage = ?, source = ?, created_at = ?, ack_append_seq = 0, ack_head = '', ack_commit_seq = 0, ack_commit_run = '', ack_commit_id = '' WHERE id = 1`,
			randomSettingsJournalID(), stateJournalStageCreating, source, now); err != nil {
			return fmt.Errorf("name a new journal: %w", err)
		}
	} else if _, err := createSettingsJournalPair(ctx, tx, now, c.leave); err != nil {
		return err
	}
	for _, m := range moves {
		if err := settingsJournalFault("reset_rename", spec.Role); err != nil {
			return err
		}
		if err := os.Rename(m[0], m[1]); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "renamed %s to %s\n", m[0], m[1])
	}
	if err := syncDirectory(filepath.Dir(spec.Path)); err != nil {
		return err
	}
	if err := settingsJournalFault("reset_commit", spec.Role); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "%s: %s\n", spec.Role, next)
	return nil
}

func syncDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (c *settingsJournalCommand) dropSource(spec settingsJournalFileSpec) error {
	ctx := context.Background()
	side, _, err := c.stateSide(spec.StatePath)
	if err != nil {
		return err
	}
	if side.Present && side.Source == stateJournalSourceLeft {
		return c.dropLeft(ctx, spec)
	}
	if c.discard {
		return fmt.Errorf("--discard-history is only for tables that a reset left in the state file (source %q)", side.Source)
	}
	if _, _, err := checkSettingsJournalPath(c.specs, spec.Role); err != nil {
		return err
	}
	state, err := openStateDBInspect(spec.StatePath)
	if err != nil {
		return err
	}
	defer state.Close()
	journal, done, err := openSettingsJournalForInspection(spec.Path)
	if err != nil {
		return err
	}
	defer done()
	view, err := resolveSettingsJournalPair(ctx, state.db, journal, nil)
	if err != nil {
		return err
	}
	if !view.Result.Accepted {
		return &settingsJournalUnavailable{Code: view.Result.Reason, Detail: view.Result.Detail}
	}
	if view.State.Source != stateJournalSourceEmbedded && view.State.Source != stateJournalSourceDropping {
		return fmt.Errorf("the state file holds no copied journal tables (source %q)", view.State.Source)
	}
	if view.State.Ack == nil {
		return fmt.Errorf("the state file has not acknowledged journal %s yet; run one scheduler cycle first", view.State.JournalID)
	}
	prunes, err := settingsJournalPruneSpans(ctx, journal)
	if err != nil {
		return err
	}
	var tables []settingsJournalTableSpec
	var total int64
	for _, t := range settingsJournalAllTables() {
		present, err := settingsJournalSourceColumns(ctx, state.db, t)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		n, err := verifySettingsJournalSource(ctx, state.db, journal, t, prunes)
		if err != nil {
			return err
		}
		total += n
		if t.name != "settings_journal_meta" {
			tables = append(tables, t)
		}
	}
	fmt.Fprintf(c.out, "%s: %d copied rows verified in %s\n", spec.Role, total, spec.Path)
	if !c.apply {
		fmt.Fprintf(c.out, "dry run: %d tables can be removed from %s; add --apply to make the change\n", len(tables), spec.StatePath)
		return nil
	}
	state.Close()
	return c.removeTables(ctx, spec, tables, stateJournalSourceDropping)
}

func (c *settingsJournalCommand) dropLeft(ctx context.Context, spec settingsJournalFileSpec) error {
	state, err := openStateDBInspect(spec.StatePath)
	if err != nil {
		return err
	}
	defer state.Close()
	var tables []settingsJournalTableSpec
	var total int64
	for _, t := range settingsJournalAllTables() {
		_, present, err := ledgerTableColumnsCtx(ctx, state.db, t.name)
		if err != nil {
			return err
		}
		if !present || t.name == "settings_journal_meta" {
			continue
		}
		var n int64
		if err := state.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+t.name).Scan(&n); err != nil {
			return fmt.Errorf("count %s: %w", t.name, err)
		}
		total += n
		tables = append(tables, t)
	}
	fmt.Fprintf(c.out, "%s: %d old tables hold %d rows of history that the current journal file does not have\n", spec.Role, len(tables), total)
	switch {
	case c.apply && !c.discard:
		return fmt.Errorf("the removal would delete that history for good; add --discard-history to confirm")
	case !c.apply:
		fmt.Fprintf(c.out, "dry run: %d tables can be removed from %s, and their history would be lost; add --discard-history --apply to make the change\n", len(tables), spec.StatePath)
		return nil
	}
	state.Close()
	return c.removeTables(ctx, spec, tables, stateJournalSourceLeft)
}

func (c *settingsJournalCommand) removeTables(ctx context.Context, spec settingsJournalFileSpec, tables []settingsJournalTableSpec, during string) error {
	volume, err := readSettingsJournalVolume(c.specs, spec.Path)
	if err != nil {
		return journalUnavailable(journalReasonCapacityUnknown, "%v", err)
	}
	if need := settingsJournalFileSize(spec.StatePath+"-wal") + settingsJournalCapacity.growth; volume.available < need {
		return journalUnavailable(journalReasonStateReserve, "%d bytes are free, the log of the removal needs %d", volume.available, need)
	}
	db, err := openSettingsJournalStateFile(spec.StatePath)
	if err != nil {
		return err
	}
	defer db.Close()
	mark := func(source string) error {
		_, err := db.ExecContext(ctx, `UPDATE state_journal_pair SET source = ? WHERE id = 1`, source)
		return err
	}
	if err := mark(during); err != nil {
		return err
	}
	for _, t := range tables {
		if err := settingsJournalFault("drop:"+t.name, spec.Role); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `DROP TABLE `+t.name); err != nil {
			return fmt.Errorf("drop %s: %w", t.name, err)
		}
		fmt.Fprintf(c.out, "removed %s\n", t.name)
	}
	if err := mark(stateJournalSourceDropped); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "%s: the old journal tables are gone; the state file keeps its size until settings-journal compact --kind state returns the free pages\n", spec.Role)
	return nil
}

type settingsJournalPruneSpan struct{ first, last int64 }

func settingsJournalPruneSpans(ctx context.Context, q ledgerCtxQueryer) (map[[2]string][]settingsJournalPruneSpan, error) {
	out := map[[2]string][]settingsJournalPruneSpan{}
	query := `SELECT owner_key, run_id, first_boundary_seq, last_boundary_seq FROM settings_journal_prunes`
	if _, present, err := ledgerTableColumnsCtx(ctx, q, "settings_journal_trims"); err != nil {
		return nil, err
	} else if present {
		query += ` UNION ALL SELECT owner_key, run_id, first_boundary_seq, last_boundary_seq FROM settings_journal_trims`
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key [2]string
		var s settingsJournalPruneSpan
		if err := rows.Scan(&key[0], &key[1], &s.first, &s.last); err != nil {
			return nil, err
		}
		out[key] = append(out[key], s)
	}
	return out, rows.Err()
}

func verifySettingsJournalSource(ctx context.Context, state, journal ledgerCtxQueryer, t settingsJournalTableSpec, prunes map[[2]string][]settingsJournalPruneSpan) (int64, error) {
	var total, after int64
	owner, run, seq := slices.Index(t.columns, "owner_key"), slices.Index(t.columns, "run_id"), slices.Index(t.columns, "boundary_seq")
	prunable := slices.Contains(settingsJournalPrunableTables, t.name)
	for {
		rows, err := readSettingsJournalSourceRows(ctx, state, t, after, settingsJournalMaxRowID, settingsJournalCapacity.batchRows, settingsJournalCapacity.batchBytes)
		if err != nil {
			return 0, err
		}
		if len(rows) == 0 {
			return total, nil
		}
		settingsJournalFenced(t, rows, true)
		last := rows[len(rows)-1].rowid
		copied, err := readSettingsJournalSourceRows(ctx, journal, t, after, last, len(rows)+1, settingsJournalMaxRowID)
		if err != nil {
			return 0, err
		}
		held := make(map[int64]settingsJournalSourceRow, len(copied))
		for _, r := range copied {
			held[r.rowid] = r
		}
		for _, r := range rows {
			if got, ok := held[r.rowid]; ok {
				if !slices.Equal(got.vals, r.vals) {
					return 0, journalUnavailable(journalReasonMigrationClash, "row %d of %s differs from its copy", r.rowid, t.name)
				}
				total++
				continue
			}
			if prunable {
				o, _ := r.vals[owner].(string)
				id, _ := r.vals[run].(string)
				n, _ := r.vals[seq].(int64)
				if slices.ContainsFunc(prunes[[2]string{o, id}], func(s settingsJournalPruneSpan) bool { return n >= s.first && n <= s.last }) {
					continue
				}
			}
			return 0, journalUnavailable(journalReasonMigrationClash, "row %d of %s is not in the journal file and no retention record covers it", r.rowid, t.name)
		}
		after = last
	}
}
