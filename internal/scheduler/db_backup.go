package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhinianboke/xianyu-auto-go/internal/database"
)

func (e *Engine) dbBackup(ctx context.Context, _ map[string]any) (err error) {
	source, err := e.databasePath(ctx)
	if err != nil {
		return err
	}
	directory := database.BackupDirectory(ctx, e.db, filepath.Dir(source))
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if cleanupErr := e.cleanupBackups(cleanupCtx, directory); cleanupErr != nil {
			e.log.Error("backup retention failed", "error", cleanupErr)
		}
	}()
	started := time.Now()
	name := "xianyu-" + started.In(ratingLocation).Format("20060102-150405") + fmt.Sprintf("-%09d.db.gz", started.Nanosecond())
	target := filepath.Join(directory, name)
	var stats database.BackupStats
	if err = os.MkdirAll(directory, 0700); err == nil {
		stats, err = database.ExportBusinessBackup(ctx, source, target)
	}
	duration := time.Since(started).Milliseconds()
	if err != nil {
		_, recordErr := e.db.ExecContext(ctx, `INSERT INTO xy_db_backup_log(status,duration_ms,error_message) VALUES('failed',?,?)`, duration, err.Error())
		return errors.Join(err, recordErr)
	}
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	_, err = e.db.ExecContext(ctx, `INSERT INTO xy_db_backup_log(status,file_name,file_path,file_size,table_count,total_rows,duration_ms) VALUES('success',?,?,?,?,?,?)`, name, target, info.Size(), stats.Tables, stats.Rows, duration)
	return err
}

func (e *Engine) cleanupBackups(ctx context.Context, directory string) error {
	cutoff := time.Now().AddDate(0, 0, -10)
	var problems []error
	entries, err := os.ReadDir(directory)
	if err != nil && !os.IsNotExist(err) {
		problems = append(problems, err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "xianyu-") || (!strings.HasSuffix(name, ".db") && !strings.HasSuffix(name, ".db.gz")) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(directory, name)); err != nil {
			problems = append(problems, err)
		}
	}
	_, err = e.db.ExecContext(ctx, `DELETE FROM xy_db_backup_log WHERE created_at<?`, cutoff.UTC().Format("2006-01-02 15:04:05"))
	return errors.Join(append(problems, err)...)
}
