package main

import (
	"context"
	"fmt"
	"sort"
	"time"
)

func (st *StateStore) ReadAttributionPartition(p RiskPartition, ids []string, since time.Time) (*attributionFileRead, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	role := st.layout.roleForPartition(p)
	db := st.file(role)
	if db == nil {
		return nil, fmt.Errorf("state file for partition %s unavailable", p)
	}
	if ids == nil {
		ids = []string{}
	}
	read, err := db.readAttributionFile(ids, since)
	if err != nil {
		return nil, fmt.Errorf("trade attribution (%s): %w", role, err)
	}
	return read, nil
}

func (st *StateStore) ReadEdgePartition(ctx context.Context, p RiskPartition, ids []string, since time.Time, maxRows int) (*attributionFileRead, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	role := st.layout.roleForPartition(p)
	db := st.file(role)
	if db == nil {
		return nil, fmt.Errorf("state file for partition %s unavailable", p)
	}
	if ids == nil {
		ids = []string{}
	}
	reader, release, err := db.edgeReadHandle()
	if err != nil {
		return nil, fmt.Errorf("edge check (%s): %w", role, err)
	}
	defer release()
	read, err := reader.readAttributionFileWith(ctx, ids, since, attributionReadLimits{Edge: true, MaxRows: maxRows})
	if err != nil {
		return nil, fmt.Errorf("edge check (%s): %w", role, err)
	}
	return read, nil
}

func (sdb *StateDB) edgeReadHandle() (*StateDB, func(), error) {
	if sdb == nil || sdb.db == nil {
		return nil, nil, fmt.Errorf("state db unavailable")
	}
	if sdb.readOnly || isInMemoryDBPath(sdb.path) {
		return sdb, func() {}, nil
	}
	ro, err := openStateDBReadOnly(sdb.path)
	if err != nil {
		return nil, nil, err
	}
	ro.role = sdb.role
	ro.ident = sdb.ident
	return ro, func() { ro.Close() }, nil
}

func (st *StateStore) ReadAttributionFiles(strategyID string) ([]*attributionFileRead, func(storageRole, string) bool, error) {
	if st == nil {
		return nil, nil, fmt.Errorf("state store unavailable")
	}
	keep := func(role storageRole, id string) bool { return st.rowBelongsToRole(id, role) }
	if strategyID != "" {
		db, err := st.dbForStrategy(strategyID)
		if err != nil {
			return nil, nil, err
		}
		read, err := db.readAttributionFile([]string{strategyID}, time.Time{})
		if err != nil {
			return nil, nil, fmt.Errorf("trade attribution (%s): %w", db.storageRoleOf(), err)
		}
		return []*attributionFileRead{read}, keep, nil
	}
	var out []*attributionFileRead
	for _, role := range st.order {
		read, err := st.file(role).readAttributionFile(nil, time.Time{})
		if err != nil {
			return nil, nil, fmt.Errorf("trade attribution (%s): %w", role, err)
		}
		out = append(out, read)
	}
	return out, keep, nil
}

func (sdb *StateDB) ReadAttributionFiles(strategyID string) ([]*attributionFileRead, func(storageRole, string) bool, error) {
	var ids []string
	if strategyID != "" {
		ids = []string{strategyID}
	}
	read, err := sdb.readAttributionFile(ids, time.Time{})
	if err != nil {
		return nil, nil, err
	}
	return []*attributionFileRead{read}, func(storageRole, string) bool { return true }, nil
}

func (st *StateStore) stampDiagnosticsPage(page *diagnosticsLedgerPage, role storageRole) *diagnosticsLedgerPage {
	page.Rows = st.stampDiagnosticsScope(page.Rows, role)
	return page
}

func (st *StateStore) TradeDiagnosticsPageWithLedger(strategyID string, limit, offset int) (*diagnosticsLedgerPage, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	if strategyID != "" {
		db, err := st.dbForStrategy(strategyID)
		if err != nil {
			return nil, err
		}
		page, err := db.diagnosticsPageWithLedger([]string{strategyID}, limit, offset)
		if err != nil {
			return nil, err
		}
		return st.stampDiagnosticsPage(page, db.storageRoleOf()), nil
	}
	if !st.layout.Split {
		return st.primary().diagnosticsPageWithLedger(nil, limit, offset)
	}
	if offset < 0 {
		offset = 0
	}
	window := offset + limit
	merged := &diagnosticsLedgerPage{Rows: []TradeDiagnosticsRow{}, Ledger: map[attributionKey]attributionLedgerNet{}}
	var all []TradeDiagnosticsRow
	for _, role := range st.order {
		page, err := st.file(role).diagnosticsPageWithLedger(nil, window, 0)
		if err != nil {
			return nil, fmt.Errorf("trade diagnostics page (%s): %w", role, err)
		}
		merged.Total += page.Total
		all = append(all, st.stampDiagnosticsScope(page.Rows, role)...)
		for k, v := range page.Ledger {
			merged.Ledger[k] = v
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return diagnosticsLessAsc(all[j], all[i]) })
	if offset >= len(all) {
		return merged, nil
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	merged.Rows = all[offset:end]
	return merged, nil
}

func (st *StateStore) TradeDiagnosticsPageWithLedgerForPartition(p RiskPartition, ids []string, limit, offset int) (*diagnosticsLedgerPage, error) {
	if st == nil {
		return nil, fmt.Errorf("state store unavailable")
	}
	if len(ids) == 0 {
		return &diagnosticsLedgerPage{Rows: []TradeDiagnosticsRow{}, Ledger: map[attributionKey]attributionLedgerNet{}}, nil
	}
	role := st.layout.roleForPartition(p)
	db := st.file(role)
	if db == nil {
		return nil, fmt.Errorf("state file for partition %s unavailable", p)
	}
	page, err := db.diagnosticsPageWithLedger(ids, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("trade diagnostics page (%s): %w", role, err)
	}
	return st.stampDiagnosticsPage(page, role), nil
}
