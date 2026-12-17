package observability

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var beijing = time.FixedZone("Asia/Shanghai", 8*60*60)

type Runtime struct {
	mu        sync.Mutex
	directory string
	days      int
	maxSize   int64
	files     [2]*os.File
	sizes     [2]int64
	stdout    io.Writer
}
type sink struct {
	runtime *Runtime
	index   int
}
type handler struct{ normal, failures slog.Handler }
type Entry struct {
	ID      string `json:"id"`
	Created string `json:"created_at"`
	Level   string `json:"level"`
	Module  string `json:"module"`
	Message string `json:"message"`
}
type File struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified_time"`
}

func New(directory string, stdout io.Writer) (*Runtime, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	if stdout == nil {
		stdout = io.Discard
	}
	runtime := &Runtime{directory: directory, days: 7, maxSize: 70 * 1000 * 1000, stdout: stdout}
	for index, name := range []string{"app.log", "app_error.log"} {
		file, err := os.OpenFile(filepath.Join(directory, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			runtime.Close()
			return nil, err
		}
		runtime.files[index] = file
		info, err := file.Stat()
		if err != nil {
			runtime.Close()
			return nil, err
		}
		runtime.sizes[index] = info.Size()
	}
	if raw := strings.ToUpper(strings.ReplaceAll(os.Getenv("LOG_FILE_MAX_SIZE"), " ", "")); raw != "" {
		var multiplier float64 = 1
		for _, unit := range []struct {
			name string
			size float64
		}{{"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1}} {
			if strings.HasSuffix(raw, unit.name) {
				raw = strings.TrimSuffix(raw, unit.name)
				multiplier = unit.size
				break
			}
		}
		if size, err := strconv.ParseFloat(raw, 64); err == nil && size > 0 && size*multiplier < 1e12 {
			runtime.maxSize = int64(size * multiplier)
		}
	}
	return runtime, nil
}
func (runtime *Runtime) Logger() *slog.Logger {
	options := &slog.HandlerOptions{ReplaceAttr: func(_ []string, attribute slog.Attr) slog.Attr {
		if attribute.Key == slog.TimeKey {
			attribute.Value = slog.TimeValue(attribute.Value.Time().In(beijing))
		}
		return attribute
	}}
	normal := slog.NewJSONHandler(io.MultiWriter(runtime.stdout, sink{runtime, 0}), options)
	failures := slog.NewJSONHandler(sink{runtime, 1}, options)
	return slog.New(handler{normal, failures})
}
func (value handler) Enabled(ctx context.Context, level slog.Level) bool {
	return value.normal.Enabled(ctx, level)
}
func (value handler) Handle(ctx context.Context, record slog.Record) error {
	err := value.normal.Handle(ctx, record)
	if record.Level >= slog.LevelError {
		err = errors.Join(err, value.failures.Handle(ctx, record))
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "runtime log output failed:", err)
	}
	return err
}
func (value handler) WithAttrs(attributes []slog.Attr) slog.Handler {
	return handler{value.normal.WithAttrs(attributes), value.failures.WithAttrs(attributes)}
}
func (value handler) WithGroup(name string) slog.Handler {
	return handler{value.normal.WithGroup(name), value.failures.WithGroup(name)}
}
func (value sink) Write(content []byte) (int, error) {
	runtime := value.runtime
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	index := value.index
	if runtime.files[index] == nil {
		return 0, os.ErrClosed
	}
	if runtime.sizes[index] > 0 && runtime.sizes[index]+int64(len(content)) > runtime.maxSize {
		path := runtime.files[index].Name()
		if err := runtime.files[index].Close(); err != nil {
			return 0, err
		}
		runtime.files[index] = nil
		rotated := strings.TrimSuffix(path, ".log") + "." + time.Now().In(beijing).Format("20060102-150405.000000000") + ".log"
		renameErr := os.Rename(path, rotated)
		file, openErr := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if openErr != nil {
			return 0, errors.Join(renameErr, openErr)
		}
		runtime.files[index] = file
		info, err := file.Stat()
		if err != nil {
			return 0, err
		}
		runtime.sizes[index] = info.Size()
		if renameErr != nil {
			return 0, renameErr
		}
		if err := runtime.cleanupLocked(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "runtime log cleanup failed:", err)
		}
	}
	written, err := runtime.files[index].Write(content)
	runtime.sizes[index] += int64(written)
	return written, err
}
func (runtime *Runtime) Close() error {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	var failures []error
	for index, file := range runtime.files {
		if file != nil {
			failures = append(failures, file.Close())
			runtime.files[index] = nil
		}
	}
	return errors.Join(failures...)
}
func ownLog(name string) bool {
	return name == "app.log" || name == "app_error.log" || (strings.HasPrefix(name, "app.") || strings.HasPrefix(name, "app_error.")) && strings.HasSuffix(name, ".log")
}
func (runtime *Runtime) cleanupLocked() error {
	entries, err := os.ReadDir(runtime.directory)
	if err != nil {
		return err
	}
	cutoff := time.Now().AddDate(0, 0, -runtime.days)
	for _, entry := range entries {
		name := entry.Name()
		if !ownLog(name) || name == "app.log" || name == "app_error.log" || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			if err := os.Remove(filepath.Join(runtime.directory, name)); err != nil {
				return err
			}
		}
	}
	return nil
}
func (runtime *Runtime) SetRetention(days int) error {
	if days < 1 || days > 365 {
		return errors.New("日志保留天数必须为1到365")
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	runtime.days = days
	return runtime.cleanupLocked()
}
func (runtime *Runtime) Sync(ctx context.Context, db *sql.DB) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		var value string
		if db.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key='log.retention_days'`).Scan(&value) == nil {
			if days, err := strconv.Atoi(value); err == nil {
				if err := runtime.SetRetention(days); err != nil {
					_, _ = fmt.Fprintln(os.Stderr, "runtime log retention failed:", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (runtime *Runtime) Files() ([]File, error) {
	entries, err := os.ReadDir(runtime.directory)
	if err != nil {
		return nil, err
	}
	files := []File{}
	for _, entry := range entries {
		if !ownLog(entry.Name()) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		files = append(files, File{entry.Name(), info.Size(), info.ModTime()})
	}
	sort.Slice(files, func(left, right int) bool { return files[left].Modified.After(files[right].Modified) })
	return files, nil
}
func (runtime *Runtime) Path(name string) (string, error) {
	if filepath.Base(name) != name || !ownLog(name) {
		return "", errors.New("日志文件名无效")
	}
	path := filepath.Join(runtime.directory, name)
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("日志文件无效")
	}
	return path, nil
}
func (runtime *Runtime) Read(limit int, level string) ([]Entry, []string, error) {
	files, err := runtime.Files()
	if err != nil {
		return nil, nil, err
	}
	records, lines := []Entry{}, []string{}
	level = strings.ToUpper(level)
	if level == "WARNING" {
		level = "WARN"
	}
	for _, file := range files {
		if strings.HasPrefix(file.Name, "app_error") {
			continue
		}
		path, err := runtime.Path(file.Name)
		if err != nil {
			return nil, nil, err
		}
		input, err := os.Open(path)
		if err != nil {
			return nil, nil, err
		}
		offset := file.Size - int64(4<<20)
		if offset < 0 {
			offset = 0
		}
		_, err = input.Seek(offset, io.SeekStart)
		if err != nil {
			input.Close()
			return nil, nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(input, 4<<20))
		input.Close()
		if err != nil {
			return nil, nil, err
		}
		values := strings.Split(string(raw), "\n")
		if offset > 0 && len(values) > 0 {
			values = values[1:]
		}
		for index := len(values) - 1; index >= 0 && len(records) < limit; index-- {
			var value map[string]any
			if json.Unmarshal([]byte(values[index]), &value) != nil {
				continue
			}
			actual, _ := value["level"].(string)
			if level != "" && actual != level {
				continue
			}
			created, _ := value["time"].(string)
			message, _ := value["msg"].(string)
			records = append(records, Entry{file.Name + ":" + strconv.Itoa(index), created, strings.ToLower(strings.ReplaceAll(actual, "WARN", "warning")), "runtime", message})
			lines = append(lines, values[index])
		}
		if len(records) >= limit {
			break
		}
	}
	return records, lines, nil
}
func (runtime *Runtime) Clear() error {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	entries, err := os.ReadDir(runtime.directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !ownLog(entry.Name()) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(runtime.directory, entry.Name())
		if entry.Name() == "app.log" || entry.Name() == "app_error.log" {
			index := 0
			if entry.Name() == "app_error.log" {
				index = 1
			}
			if runtime.files[index] == nil {
				return os.ErrClosed
			}
			if err := runtime.files[index].Truncate(0); err != nil {
				return err
			}
			runtime.sizes[index] = 0
		} else {
			if err := os.Truncate(path, 0); err != nil {
				return err
			}
		}
	}
	return nil
}
