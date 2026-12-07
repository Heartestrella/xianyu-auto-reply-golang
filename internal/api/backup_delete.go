package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

func (s *Server) dbBackupDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "log_id"), 10, 64)
	if err != nil || id < 1 {
		fail(w, 400, "备份日志ID无效")
		return
	}
	s.deleteBackupRecords(w, r, []int64{id})
}
func (s *Server) dbBackupBatchDelete(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		IDs []int64 `json:"log_ids"`
	}
	if decode(r, &payload) != nil || len(payload.IDs) == 0 || len(payload.IDs) > 100 {
		fail(w, 400, "请选择1到100条备份日志")
		return
	}
	s.deleteBackupRecords(w, r, payload.IDs)
}

func (s *Server) deleteBackupRecords(w http.ResponseWriter, r *http.Request, ids []int64) {
	if current(r).Role != "ADMIN" {
		fail(w, 403, "需要管理员权限")
		return
	}
	directory := s.backupDirectory()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	defer tx.Rollback()
	type stagedFile struct {
		original, staged string
		id               int64
	}
	staged := []stagedFile{}
	rollbackFiles := func() {
		for _, file := range staged {
			if _, err := os.Lstat(file.original); os.IsNotExist(err) {
				if err := os.Rename(file.staged, file.original); err != nil {
					s.log.Error("restore staged backup", "error", err)
				}
			}
		}
	}
	failed := []int64{}
	deleted := 0
	seen := map[int64]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		var name string
		var recorded sql.NullString
		if id < 1 || tx.QueryRowContext(r.Context(), `SELECT COALESCE(file_name,''),file_path FROM xy_db_backup_log WHERE id=?`, id).Scan(&name, &recorded) != nil {
			failed = append(failed, id)
			continue
		}
		path := locateBackupIn(directory, name, recorded)
		if path != "" {
			target := filepath.Join(directory, "."+name+"."+strconv.FormatInt(id, 10)+".deleting")
			if _, err := os.Lstat(target); !os.IsNotExist(err) {
				failed = append(failed, id)
				continue
			}
			if err := os.Rename(path, target); err != nil {
				failed = append(failed, id)
				continue
			}
			staged = append(staged, stagedFile{path, target, id})
		}
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM xy_db_backup_log WHERE id=?`, id); err != nil {
			tx.Rollback()
			rollbackFiles()
			fail(w, 500, "删除备份日志失败")
			return
		}
		deleted++
	}
	if err := tx.Commit(); err != nil {
		for _, file := range staged {
			var present int
			if checkErr := s.db.QueryRowContext(context.WithoutCancel(r.Context()), `SELECT count(*) FROM xy_db_backup_log WHERE id=?`, file.id).Scan(&present); checkErr != nil {
				continue
			}
			if present > 0 {
				if _, statErr := os.Lstat(file.original); os.IsNotExist(statErr) {
					_ = os.Rename(file.staged, file.original)
				}
			}
		}
		fail(w, 500, "备份日志提交结果未确认，已保留文件供恢复")
		return
	}
	for _, file := range staged {
		if err := os.Remove(file.staged); err != nil {
			failed = append(failed, file.id)
		}
	}
	code := 200
	if len(failed) > 0 {
		code = 40001
		if deleted > 0 {
			code = 40002
		}
	}
	write(w, 200, map[string]any{"success": len(failed) == 0, "code": code, "message": fmt.Sprintf("已删除%d条备份日志及关联文件", deleted), "data": map[string]any{"deleted_count": deleted, "failed_ids": failed}})
}

var stagedBackup = regexp.MustCompile(`^\.(.+)\.([0-9]+)\.deleting$`)

func (s *Server) RecoverBackupDeletions(ctx context.Context) error {
	directory := s.backupDirectory()
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		matches := stagedBackup.FindStringSubmatch(entry.Name())
		if len(matches) != 3 || entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
			continue
		}
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM xy_db_backup_log WHERE id=? AND file_name=?`, matches[2], matches[1]).Scan(&count); err != nil {
			return err
		}
		staged := filepath.Join(directory, entry.Name())
		if count == 0 {
			if err := os.Remove(staged); err != nil {
				return err
			}
			continue
		}
		original := filepath.Join(directory, matches[1])
		if _, err := os.Lstat(original); !os.IsNotExist(err) {
			return fmt.Errorf("备份恢复目标已存在: %s", strings.TrimSpace(matches[1]))
		}
		if err := os.Rename(staged, original); err != nil {
			return err
		}
	}
	return nil
}
