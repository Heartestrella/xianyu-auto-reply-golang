package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (e *Engine) imageCleanup(ctx context.Context, _ map[string]any) error {
	databasePath, err := e.databasePath(ctx)
	if err != nil {
		return err
	}
	root := filepath.Join(filepath.Dir(databasePath), "uploads")
	cardReferences := map[string]bool{}
	rows, err := e.db.QueryContext(ctx, `SELECT data FROM cards`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			break
		}
		var data any
		if err = json.Unmarshal([]byte(raw), &data); err != nil {
			break
		}
		collectImageNames(data, cardReferences)
	}
	rowErr := rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if rowErr != nil {
		return rowErr
	}
	active, deleted := map[string]bool{}, map[string]bool{}
	rows, err = e.db.QueryContext(ctx, `SELECT data FROM product_materials`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			break
		}
		var data map[string]any
		if err = json.Unmarshal([]byte(raw), &data); err != nil {
			break
		}
		isDeleted := data["is_deleted"] == true || data["is_deleted"] == float64(1) || data["is_deleted"] == "1" || data["is_deleted"] == "true"
		if isDeleted {
			collectImageNames(data, deleted)
		} else {
			collectImageNames(data, active)
		}
	}
	rowErr = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if rowErr != nil {
		return rowErr
	}
	for name := range active {
		delete(deleted, name)
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, directory := range []string{"cards", "images", "products"} {
		dir := filepath.Join(root, directory)
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			switch strings.ToLower(filepath.Ext(entry.Name())) {
			case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
			default:
				continue
			}
			if directory == "cards" {
				if cardReferences[entry.Name()] {
					continue
				}
			} else if !deleted[entry.Name()] {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.ModTime().Before(cutoff) {
				continue
			}
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
