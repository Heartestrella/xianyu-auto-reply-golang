package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
)

func BackupDirectory(ctx context.Context, db *sql.DB, dataDir string) string {
	var raw string
	var config map[string]any
	if db.QueryRowContext(ctx, `SELECT data FROM scheduled_tasks WHERE task_code='db_backup'`).Scan(&raw) == nil && json.Unmarshal([]byte(raw), &config) == nil {
		if directory, ok := config["directory"].(string); ok && strings.TrimSpace(directory) != "" {
			if filepath.IsAbs(directory) {
				return filepath.Clean(directory)
			}
			return filepath.Join(dataDir, directory)
		}
	}
	return filepath.Join(dataDir, "backups")
}
