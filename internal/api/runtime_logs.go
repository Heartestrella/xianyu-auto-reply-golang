package api

import (
	"mime"
	"net/http"
	"path/filepath"
	"strconv"

	"github.com/zhinianboke/xianyu-auto-go/internal/observability"
)

func (s *Server) SetRuntimeLogs(logs *observability.Runtime) { s.runtimeLogs = logs }
func (s *Server) adminLogs(w http.ResponseWriter, r *http.Request) {
	if s.runtimeLogs == nil {
		write(w, 200, map[string]any{"success": true, "data": []any{}, "logs": []string{}, "total": 0})
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("lines"))
	if limit == 0 {
		limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	}
	if limit < 1 || limit > 5000 {
		limit = 100
	}
	entries, lines, err := s.runtimeLogs.Read(limit, r.URL.Query().Get("level"))
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	write(w, 200, map[string]any{"success": true, "data": entries, "logs": lines, "total": len(entries)})
}
func (s *Server) adminLogsClear(w http.ResponseWriter, r *http.Request) {
	if s.runtimeLogs == nil {
		fail(w, 503, "运行日志未初始化")
		return
	}
	if err := s.runtimeLogs.Clear(); err != nil {
		fail(w, 500, err.Error())
		return
	}
	ok(w, "运行日志已清空", nil)
}
func (s *Server) adminLogsExport(w http.ResponseWriter, r *http.Request) {
	if s.runtimeLogs == nil {
		fail(w, 503, "运行日志未初始化")
		return
	}
	name := r.URL.Query().Get("file")
	if name == "" {
		name = "app.log"
	}
	path, err := s.runtimeLogs.Path(name)
	if err != nil {
		fail(w, 404, "日志文件不存在")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(path)}))
	http.ServeFile(w, r, path)
}
func (s *Server) adminLogFiles(w http.ResponseWriter, r *http.Request) {
	if s.runtimeLogs == nil {
		write(w, 200, map[string]any{"success": true, "files": []any{}, "data": []any{}})
		return
	}
	files, err := s.runtimeLogs.Files()
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	write(w, 200, map[string]any{"success": true, "files": files, "data": files})
}
