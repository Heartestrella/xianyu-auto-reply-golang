package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
)

// BackupFile copies a consistent WAL snapshot using a dedicated read-only
// connection. It never borrows the business pool or rewrites the live database.
func BackupFile(ctx context.Context, source, target string) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		_ = os.Remove(target)
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(target) // Only the new file reserved above belongs to us.
		}
	}()
	absSource, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	uriPath := filepath.ToSlash(absSource)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	uri := url.URL{Scheme: "file", Path: uriPath}
	query := uri.Query()
	query.Set("mode", "ro")
	query.Set("_pragma", "busy_timeout(5000)")
	uri.RawQuery = query.Encode()
	reader, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer reader.Close()
	reader.SetMaxOpenConns(1)
	conn, err := reader.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Hold one snapshot across incremental steps, so ongoing writes do not
	// continuously restart the copy. WAL writers can continue alongside it.
	if _, err = conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	var schemaObjects int
	if err = conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&schemaObjects); err != nil {
		return err
	}
	err = conn.Raw(func(raw any) (result error) {
		sourceConn, ok := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return fmt.Errorf("SQLite driver does not support online backup")
		}
		backup, err := sourceConn.NewBackup(target)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, backup.Finish()) }()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			more, err := backup.Step(256)
			if err != nil || !more {
				return err
			}
		}
	})
	if err != nil {
		return err
	}
	completed, err := os.OpenFile(target, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	err = completed.Sync()
	return errors.Join(err, completed.Close())
}
