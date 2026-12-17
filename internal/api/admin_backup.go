package api

import (
	"context"
	"github.com/zhinianboke/xianyu-auto-go/internal/database"
	"net/http"
)

func (s *Server) backupDirectory() string {
	return database.BackupDirectory(context.Background(), s.db, s.cfg.DataDir)
}
func (s *Server) adminBackupList(w http.ResponseWriter, r *http.Request) {
	ok(w, "请从数据库备份日志查看和下载备份", map[string]any{"backups": []any{}, "total": 0})
}
func (s *Server) adminBackupDownload(w http.ResponseWriter, r *http.Request) {
	fail(w, http.StatusNotImplemented, "请触发数据库备份任务，并从备份日志下载已有文件")
}
func (s *Server) adminBackupUpload(w http.ResponseWriter, r *http.Request) {
	fail(w, http.StatusNotImplemented, "请停机后使用备份文件恢复数据库")
}
