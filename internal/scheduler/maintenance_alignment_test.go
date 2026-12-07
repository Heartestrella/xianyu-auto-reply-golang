package scheduler

import (
	"context"
	"github.com/zhinianboke/xianyu-auto-go/internal/database"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClassifiedLogRetentionPreservesBusinessHistory(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "retention.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, kind := range []string{"scheduled_rate", "scheduled_redelivery", "api_cookie_renew", "listing_monitor_run", "auto_reply", "auto_delivery", "incoming_message", "account_login", "user_login", "risk_control", "rate"} {
		_, err = db.Exec(`INSERT INTO event_logs(kind,message,created_at) VALUES(?,'old',datetime('now','-40 days')),(?,'recent',datetime('now','-1 day'))`, kind, kind)
		if err != nil {
			t.Fatal(err)
		}
	}
	engine := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := engine.logRetention(context.Background(), map[string]any{"retention_days": 1}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"scheduled_rate", "scheduled_redelivery", "api_cookie_renew", "listing_monitor_run"} {
		var count int
		if err := db.QueryRow(`SELECT count(*) FROM event_logs WHERE kind=?`, kind).Scan(&count); err != nil || count != 1 {
			t.Fatal(kind, count, err)
		}
	}
	for _, kind := range []string{"auto_reply", "auto_delivery", "incoming_message", "account_login", "user_login", "risk_control", "rate"} {
		var count int
		if err := db.QueryRow(`SELECT count(*) FROM event_logs WHERE kind=?`, kind).Scan(&count); err != nil || count != 2 {
			t.Fatal(kind, count, err)
		}
	}
}
func TestBackupRetentionAndMetadata(t *testing.T) {
	directory := t.TempDir()
	db, err := database.Open(filepath.Join(directory, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	backupDir := filepath.Join(directory, "backups")
	os.Mkdir(backupDir, 0700)
	old := time.Now().AddDate(0, 0, -11)
	for _, name := range []string{"xianyu-old.db", "xianyu-old.db.gz", "before-repair.db", "uploaded-old.db", "xianyu-recent.db"} {
		path := filepath.Join(backupDir, name)
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		if name != "xianyu-recent.db" {
			os.Chtimes(path, old, old)
		}
	}
	_, err = db.Exec(`INSERT INTO xy_db_backup_log(status,created_at) VALUES('success',datetime('now','-11 days'))`)
	if err != nil {
		t.Fatal(err)
	}
	engine := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := engine.dbBackup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"xianyu-old.db", "xianyu-old.db.gz"} {
		if _, err := os.Stat(filepath.Join(backupDir, name)); !os.IsNotExist(err) {
			t.Fatal("expired backup retained", name)
		}
	}
	for _, name := range []string{"before-repair.db", "uploaded-old.db", "xianyu-recent.db"} {
		if _, err := os.Stat(filepath.Join(backupDir, name)); err != nil {
			t.Fatal("unrelated/recent backup deleted", name)
		}
	}
	var count, tables, rows int
	var status, name string
	if err := db.QueryRow(`SELECT count(*),status,file_name,table_count,total_rows FROM xy_db_backup_log`).Scan(&count, &status, &name, &tables, &rows); err != nil || count != 1 || status != "success" || tables < 1 || rows < 1 {
		t.Fatal(count, status, name, tables, rows, err)
	}
}
func TestImageCleanupProtectsSharedUploads(t *testing.T) {
	directory := t.TempDir()
	db, err := database.Open(filepath.Join(directory, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, folder := range []string{"cards", "images", "products"} {
		os.MkdirAll(filepath.Join(directory, "uploads", folder), 0700)
	}
	_, err = db.Exec(`INSERT INTO cards(user_id,name,type,data) VALUES(1,'image','image','{"image_url":"/uploads/cards/live.jpg"}');
	INSERT INTO product_materials(owner_id,title,description,price,data) VALUES(1,'active','','1','{"image_url":"/uploads/images/shared.jpg"}'),(1,'removed','','1','{"is_deleted":true,"image_urls":["/uploads/images/removed.jpg","/uploads/images/shared.jpg"]}')`)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	for _, file := range []string{"cards/live.jpg", "cards/orphan.jpg", "cards/new.jpg", "images/removed.jpg", "images/shared.jpg", "images/unrelated.jpg", "images/movie.mp4"} {
		path := filepath.Join(directory, "uploads", filepath.FromSlash(file))
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if file != "cards/new.jpg" {
			os.Chtimes(path, old, old)
		}
	}
	engine := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := engine.imageCleanup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"cards/orphan.jpg", "images/removed.jpg"} {
		if _, err := os.Stat(filepath.Join(directory, "uploads", filepath.FromSlash(file))); !os.IsNotExist(err) {
			t.Fatal("expired image retained", file)
		}
	}
	for _, file := range []string{"cards/live.jpg", "cards/new.jpg", "images/shared.jpg", "images/unrelated.jpg", "images/movie.mp4"} {
		if _, err := os.Stat(filepath.Join(directory, "uploads", filepath.FromSlash(file))); err != nil {
			t.Fatal("protected image deleted", file)
		}
	}
}

func TestLogRetentionMultipleBatchesAndIndex(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "batches.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`WITH RECURSIVE sequence(value) AS (SELECT 1 UNION ALL SELECT value+1 FROM sequence WHERE value<1501) INSERT INTO event_logs(kind,message,created_at) SELECT 'scheduled_rate','expired',datetime('now','-11 days') FROM sequence`)
	if err != nil {
		t.Fatal(err)
	}
	engine := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := engine.logRetention(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM event_logs").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
func TestBackupFailureStillRecordsAndCleansOldLogs(t *testing.T) {
	directory := t.TempDir()
	db, err := database.Open(filepath.Join(directory, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := os.WriteFile(filepath.Join(directory, "backups"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO xy_db_backup_log(status,created_at) VALUES('success',datetime('now','-11 days'))`)
	if err != nil {
		t.Fatal(err)
	}
	engine := New(db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := engine.dbBackup(context.Background(), nil); err == nil {
		t.Fatal("expected backup failure")
	}
	var count int
	var status string
	if err := db.QueryRow("SELECT count(*),status FROM xy_db_backup_log").Scan(&count, &status); err != nil || count != 1 || status != "failed" {
		t.Fatal(count, status, err)
	}
}
