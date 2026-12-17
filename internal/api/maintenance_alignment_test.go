package api

import (
	"context"
	"github.com/zhinianboke/xianyu-auto-go/internal/config"
	"github.com/zhinianboke/xianyu-auto-go/internal/database"
	"github.com/zhinianboke/xianyu-auto-go/internal/observability"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemLogClearDoesNotDeleteBusinessHistory(t *testing.T) {
	directory := t.TempDir()
	db, err := database.Open(filepath.Join(directory, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO event_logs(kind,message) VALUES('auto_delivery','keep'),('auto_reply','keep'),('scheduled_rate','keep')`)
	if err != nil {
		t.Fatal(err)
	}
	logs, err := observability.New(filepath.Join(directory, "logs"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	logs.Logger().Info("run log")
	server := &Server{db: db, runtimeLogs: logs}
	response := httptest.NewRecorder()
	server.adminLogsClear(response, httptest.NewRequest("POST", "/", nil))
	var count int
	if err := db.QueryRow("SELECT count(*) FROM event_logs").Scan(&count); err != nil || count != 3 || response.Code != 200 {
		t.Fatal(count, response.Body.String(), err)
	}
	entries, _, err := logs.Read(10, "")
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}
func TestTaskClearDefaultsToTenDaysAndKeepsRealtimeRates(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "clear.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO event_logs(kind,message,created_at) VALUES('scheduled_rate','old',datetime('now','-11 days')),('scheduled_rate','new',CURRENT_TIMESTAMP),('rate','realtime',datetime('now','-30 days'))`)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db}
	response := httptest.NewRecorder()
	server.adminEventKindClear("rate")(response, httptest.NewRequest("DELETE", "/", nil))
	var count int
	if err := db.QueryRow("SELECT count(*) FROM event_logs").Scan(&count); err != nil || count != 2 {
		t.Fatal(count, err)
	}
}
func TestBackupDeleteRollbackAndRecovery(t *testing.T) {
	directory := t.TempDir()
	db, err := database.Open(filepath.Join(directory, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	root := filepath.Join(directory, "backups")
	os.Mkdir(root, 0700)
	path := filepath.Join(root, "xianyu-fixture.db.gz")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO xy_db_backup_log(id,status,file_name,file_path) VALUES(1,'success','xianyu-fixture.db.gz',?);CREATE TRIGGER fail_backup_delete BEFORE DELETE ON xy_db_backup_log BEGIN SELECT RAISE(ABORT,'fixture'); END`, path)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{db: db, cfg: config.Config{DataDir: directory}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	request := httptest.NewRequest("POST", "/", nil)
	request = request.WithContext(context.WithValue(request.Context(), userKey{}, User{ID: 1, Role: "ADMIN"}))
	response := httptest.NewRecorder()
	server.deleteBackupRecords(response, request, []int64{1})
	if response.Code != 500 {
		t.Fatal(response.Body.String())
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "fixture" {
		t.Fatal("rollback lost backup", err)
	}
	if _, err := db.Exec("DROP TRIGGER fail_backup_delete"); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(root, ".xianyu-fixture.db.gz.1.deleting")
	if err := os.Rename(path, staged); err != nil {
		t.Fatal(err)
	}
	if err := server.RecoverBackupDeletions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("recovery lost live record file", err)
	}
	response = httptest.NewRecorder()
	server.deleteBackupRecords(response, request, []int64{1, 1})
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"success":true`) {
		t.Fatal(response.Body.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file was not removed")
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM xy_db_backup_log").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if err := os.WriteFile(staged, []byte("orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := server.RecoverBackupDeletions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatal("committed deletion not completed")
	}
}
