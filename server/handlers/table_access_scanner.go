package handlers

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	appdb "github.com/anveesa/nias/db"
)

// ── Table Access: new-table scanner ──────────────────────────────────
//
// Laravel migrations add tables that nobody but their owner can use. The
// scanner keeps a snapshot of the tables per connection/database and flags the
// ones that appear later as "new" until someone grants something on them or
// dismisses them. A connection/database is tracked from the first time a
// reviewer opens Table Access on it (that first scan is the baseline); the
// worker then rescans every tracked pair every 10 minutes.

const taScanInterval = 10 * time.Minute

var taScanMu sync.Mutex

type taSnapEntry struct {
	id     int64
	schema string
	table  string
	oid    int64
	state  string
}

// taTableAssigned: a table counts as assigned once someone other than its
// owner (and other than PUBLIC) holds a table-level grant on it.
func taTableAssigned(t *taTable) bool {
	for k, privs := range t.Grants {
		if k == taPublicKey || k == t.Owner || len(privs) == 0 {
			continue
		}
		return true
	}
	return false
}

// taSnapshotScan compares the tables in m with the stored snapshot. It returns
// the tables flagged as new by this scan, and baseline=true when this was the
// first scan of the pair (nothing is flagged then).
func taSnapshotScan(connID int64, m *taModel) ([]taSnapshotRow, bool, error) {
	taScanMu.Lock()
	defer taScanMu.Unlock()

	rows, err := appdb.DB.Query(appdb.ConvertQuery(`
		SELECT id, schema_name, table_name, table_oid, state
		FROM table_access_snapshot WHERE conn_id=? AND database_name=?`), connID, m.Database)
	if err != nil {
		return nil, false, fmt.Errorf("read snapshot: %w", err)
	}
	byName := map[string]*taSnapEntry{}
	byOID := map[int64]*taSnapEntry{}
	for rows.Next() {
		e := &taSnapEntry{}
		if rows.Scan(&e.id, &e.schema, &e.table, &e.oid, &e.state) == nil {
			byName[e.schema+"."+e.table] = e
			if e.oid > 0 {
				byOID[e.oid] = e
			}
		}
	}
	rows.Close()

	now := taNow()
	insert := func(t *taTable, state string) {
		_, _ = appdb.DB.Exec(appdb.ConvertQuery(`
			INSERT INTO table_access_snapshot (conn_id, database_name, schema_name, table_name, table_oid, state, first_seen_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`), connID, m.Database, t.Schema, t.Name, t.oid, state, now, now)
	}

	if len(byName) == 0 {
		for _, t := range m.Tables {
			insert(t, "baseline")
		}
		return []taSnapshotRow{}, true, nil
	}

	found := []taSnapshotRow{}
	seen := map[int64]bool{}
	for _, t := range m.Tables {
		e := byName[t.qualified()]
		if e == nil && t.oid > 0 {
			// Renamed (PostgreSQL keeps the oid): follow the rename.
			if prev := byOID[t.oid]; prev != nil && !seen[prev.id] {
				e = prev
				_, _ = appdb.DB.Exec(appdb.ConvertQuery(`UPDATE table_access_snapshot SET schema_name=?, table_name=?, updated_at=? WHERE id=?`), t.Schema, t.Name, now, e.id)
			}
		}
		if e != nil {
			seen[e.id] = true
			if e.state == "new" && taTableAssigned(t) {
				_, _ = appdb.DB.Exec(appdb.ConvertQuery(`UPDATE table_access_snapshot SET state='assigned', resolved_by='grants found', updated_at=? WHERE id=?`), now, e.id)
			}
			if e.oid == 0 && t.oid > 0 {
				_, _ = appdb.DB.Exec(appdb.ConvertQuery(`UPDATE table_access_snapshot SET table_oid=? WHERE id=?`), t.oid, e.id)
			}
			continue
		}
		state := "new"
		if taTableAssigned(t) {
			state = "assigned"
		}
		insert(t, state)
		if state == "new" {
			found = append(found, taSnapshotRow{Database: m.Database, Schema: t.Schema, Table: t.Name, State: state, FirstSeenAt: now})
		}
	}
	// Tables that are gone (dropped, or renamed on MySQL).
	for _, e := range byName {
		if !seen[e.id] {
			_, _ = appdb.DB.Exec(appdb.ConvertQuery(`DELETE FROM table_access_snapshot WHERE id=?`), e.id)
		}
	}
	return found, false, nil
}

// StartTableAccessScanner rescans every tracked connection/database pair.
func StartTableAccessScanner() {
	go func() {
		time.Sleep(45 * time.Second)
		ticker := time.NewTicker(taScanInterval)
		defer ticker.Stop()
		for {
			runTableAccessScan()
			<-ticker.C
		}
	}()
}

func runTableAccessScan() {
	defer func() { _ = recover() }()
	rows, err := appdb.DB.Query(`SELECT DISTINCT conn_id, database_name FROM table_access_snapshot`)
	if err != nil {
		return
	}
	type pair struct {
		connID   int64
		database string
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if rows.Scan(&p.connID, &p.database) == nil {
			pairs = append(pairs, p)
		}
	}
	rows.Close()

	for _, p := range pairs {
		conn, err := taLoadConn(p.connID)
		if err != nil {
			// The connection was deleted: forget its snapshot.
			_, _ = appdb.DB.Exec(appdb.ConvertQuery(`DELETE FROM table_access_snapshot WHERE conn_id=?`), p.connID)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		_, db, database, _, closeFn, err := taOpen(ctx, conn, p.database)
		if err != nil {
			closeFn()
			cancel()
			continue
		}
		m, err := loadTableAccessModel(ctx, db, conn.Driver, database)
		closeFn()
		cancel()
		if err != nil {
			continue
		}
		found, _, err := taSnapshotScan(p.connID, m)
		if err != nil || len(found) == 0 {
			continue
		}
		names := make([]string, 0, len(found))
		for _, f := range found {
			names = append(names, f.Table)
		}
		list := strings.Join(names, ", ")
		if len(names) > 5 {
			list = strings.Join(names[:5], ", ") + fmt.Sprintf(" and %d more", len(names)-5)
		}
		EmitNotification(NotificationEventInput{
			EventType:     "table_access.new_tables",
			Category:      "access",
			Severity:      "info",
			Title:         fmt.Sprintf("%d new table(s) need access", len(found)),
			Message:       fmt.Sprintf("%s / %s: %s. Only their owner can use them until access is assigned.", conn.Name, database, list),
			EntityType:    "connection",
			EntityID:      p.connID,
			ConnectionID:  p.connID,
			TargetUserIDs: taReviewerIDs(),
			Payload:       map[string]any{"database": database, "tables": names},
		})
	}
}
