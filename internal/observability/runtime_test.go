package observability

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRuntimeLoggingRotationRetentionAndClear(t *testing.T) {
	directory := t.TempDir()
	runtime, err := New(directory, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.maxSize = 180
	logger := runtime.Logger()
	logger.Info("first", "payload", strings.Repeat("x", 150))
	logger.Error("failure")
	normal, err := os.ReadFile(filepath.Join(directory, "app.log"))
	if err != nil {
		t.Fatal(err)
	}
	errors, err := os.ReadFile(filepath.Join(directory, "app_error.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(normal), "failure") || !strings.Contains(string(errors), "failure") {
		t.Fatal("error must appear in both files")
	}
	old := filepath.Join(directory, "app.20260101.log")
	if err := os.WriteFile(old, []byte("expired"), 0600); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().AddDate(0, 0, -8)
	if err := os.Chtimes(old, expired, expired); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(directory, "other.log")
	if err := os.WriteFile(unrelated, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(unrelated, expired, expired)
	if err := runtime.SetRetention(7); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("expired rotation not removed")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal("unrelated log removed")
	}
	if err := runtime.SetRetention(0); err == nil {
		t.Fatal("invalid retention accepted")
	}
	entries, _, err := runtime.Read(10, "ERROR")
	if err != nil || len(entries) != 1 || entries[0].Message != "failure" {
		t.Fatal(entries, err)
	}
	if _, err := runtime.Path("../private.log"); err == nil {
		t.Fatal("outside log path accepted")
	}
	if err := runtime.Clear(); err != nil {
		t.Fatal(err)
	}
	entries, _, err = runtime.Read(10, "")
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	record := slog.NewRecord(time.Now(), slog.LevelInfo, "after clear", 0)
	if err := logger.Handler().Handle(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	entries, _, err = runtime.Read(10, "")
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
}
