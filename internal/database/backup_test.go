package database

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupDoesNotBorrowBusinessConnectionAndCopiesCommittedWAL(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "live.db"), filepath.Join(dir, "snapshot.db")
	db, err := Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`INSERT INTO event_logs(kind,message) VALUES('test','committed')`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO event_logs(kind,message) VALUES('test','not committed')`); err != nil {
		t.Fatal(err)
	}
	// The only business connection is held by a writer. Backup must still
	// finish and must not include the writer's uncommitted record.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := BackupFile(ctx, source, target); err != nil {
		t.Fatal(err)
	}
	copyDB, err := sql.Open("sqlite", target+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	var count int
	if err := copyDB.QueryRow(`SELECT count(*) FROM event_logs`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("snapshot rows=%d err=%v", count, err)
	}
	var integrity string
	if err := copyDB.QueryRow(`PRAGMA quick_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("snapshot integrity=%s err=%v", integrity, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM event_logs`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("live writes were changed: rows=%d err=%v", count, err)
	}
}

func TestBackupFailureAndExistingDestination(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "missing.db"), filepath.Join(dir, "snapshot.db")
	if err := BackupFile(context.Background(), source, target); err == nil {
		t.Fatal("backup of missing source succeeded")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("failed backup left a partial file: %v", err)
	}
	if err := os.WriteFile(target, []byte("preserve existing backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := BackupFile(context.Background(), source, target); err == nil {
		t.Fatal("existing backup overwritten")
	}
	if content, _ := os.ReadFile(target); string(content) != "preserve existing backup" {
		t.Fatal("existing backup changed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := BackupFile(ctx, source, filepath.Join(dir, "cancelled.db")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled backup: %v", err)
	}
}

func TestLogQueriesUseIndexes(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "indexes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("migration is not idempotent: %v", err)
	}
	for _, tc := range []struct{ query, index string }{
		{`SELECT id FROM event_logs WHERE owner_id=1 AND kind='incoming_message' ORDER BY id DESC LIMIT 20`, "idx_events_owner_kind_id"},
		{`SELECT count(*) FROM event_logs WHERE owner_id=1 AND kind IN ('auto_reply','ai_reply') AND upper(level)='INFO' AND date(created_at,'localtime')=date('now','localtime')`, "idx_events_reply_counts"},
		{`SELECT data FROM event_logs WHERE kind='cookie_refresh' AND account_id='a' ORDER BY id DESC LIMIT 10`, "idx_events_kind_account"},
		{`DELETE FROM event_logs WHERE created_at<datetime('now','-30 days')`, "idx_events_created"},
		{`UPDATE event_logs INDEXED BY idx_events_pending_delivery SET level='WARN' WHERE kind='auto_delivery' AND json_extract(data,'$.send_status')='unknown' AND created_at<datetime('now','-5 minutes')`, "idx_events_pending_delivery"},
	} {
		rows, err := db.Query("EXPLAIN QUERY PLAN " + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan += detail
		}
		rows.Close()
		if !strings.Contains(plan, tc.index) {
			t.Errorf("%s: expected %s, got %s", tc.query, tc.index, plan)
		}
	}
}
