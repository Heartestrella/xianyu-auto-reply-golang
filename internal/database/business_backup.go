package database

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type BackupStats struct {
	Tables, Rows int64
}

func IsLogTable(name string) bool {
	name = strings.ToLower(name)
	return strings.HasSuffix(name, "_log") || strings.HasSuffix(name, "_logs")
}

func quoteIdentifier(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func readOnlyURI(source string) (string, error) {
	abs, err := filepath.Abs(source)
	if err != nil {
		return "", err
	}
	path := filepath.ToSlash(abs)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	uri := url.URL{Scheme: "file", Path: path}
	uri.RawQuery = "mode=ro&_pragma=busy_timeout(5000)"
	return uri.String(), nil
}

func ExportBusinessBackup(ctx context.Context, source, target string) (stats BackupStats, err error) {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".business-backup-*.db")
	if err != nil {
		return stats, err
	}
	tmpPath := tmp.Name()
	if err = tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return stats, err
	}
	defer os.Remove(tmpPath)
	if stats, err = copyBusinessSnapshot(ctx, source, tmpPath); err != nil {
		return stats, err
	}
	input, err := os.Open(tmpPath)
	if err != nil {
		return stats, err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return stats, err
	}
	defer func() {
		_ = output.Close()
		if err != nil {
			_ = os.Remove(target)
		}
	}()
	compressed := gzip.NewWriter(output)
	_, err = io.Copy(compressed, &contextReader{ctx, input})
	err = errors.Join(err, compressed.Close())
	if err == nil {
		err = output.Sync()
	}
	return stats, errors.Join(err, output.Close())
}

type backupSchema struct{ name, kind, sql string }

func copyBusinessSnapshot(ctx context.Context, source, target string) (stats BackupStats, err error) {
	uri, err := readOnlyURI(source)
	if err != nil {
		return stats, err
	}
	src, err := sql.Open("sqlite", uri)
	if err != nil {
		return stats, err
	}
	defer src.Close()
	src.SetMaxOpenConns(1)
	snapshot, err := src.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return stats, err
	}
	defer snapshot.Rollback()
	rows, err := snapshot.QueryContext(ctx, `SELECT name,type,sql FROM sqlite_schema WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'index' THEN 1 WHEN 'view' THEN 2 ELSE 3 END,name`)
	if err != nil {
		return stats, err
	}
	schemas := []backupSchema{}
	for rows.Next() {
		var schema backupSchema
		if err := rows.Scan(&schema.name, &schema.kind, &schema.sql); err != nil {
			rows.Close()
			return stats, err
		}
		schemas = append(schemas, schema)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return stats, err
	}
	dst, err := sql.Open("sqlite", target+"?_pragma=foreign_keys(0)&_pragma=journal_mode(DELETE)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return stats, err
	}
	defer dst.Close()
	dst.SetMaxOpenConns(1)
	for _, schema := range schemas {
		if schema.kind != "table" {
			continue
		}
		if _, err := dst.ExecContext(ctx, schema.sql); err != nil {
			return stats, fmt.Errorf("create backup table %s: %w", schema.name, err)
		}
		stats.Tables++
		if IsLogTable(schema.name) {
			continue
		}
		n, err := copyBackupTable(ctx, snapshot, dst, schema.name)
		if err != nil {
			return stats, err
		}
		stats.Rows += n
	}
	var sequences int
	if err := snapshot.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name='sqlite_sequence'`).Scan(&sequences); err != nil {
		return stats, err
	}
	if sequences > 0 {
		if _, err := dst.ExecContext(ctx, `DELETE FROM sqlite_sequence`); err != nil {
			return stats, err
		}
		if _, err := copyBackupTable(ctx, snapshot, dst, "sqlite_sequence"); err != nil {
			return stats, err
		}
	}
	for _, schema := range schemas {
		if schema.kind != "table" {
			if _, err := dst.ExecContext(ctx, schema.sql); err != nil {
				return stats, fmt.Errorf("create backup %s %s: %w", schema.kind, schema.name, err)
			}
		}
	}
	var integrity string
	if err := dst.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		return stats, fmt.Errorf("backup integrity: %s: %v", integrity, err)
	}
	return stats, dst.Close()
}

func copyBackupTable(ctx context.Context, src *sql.Tx, dst *sql.DB, table string) (int64, error) {
	rows, err := src.QueryContext(ctx, "SELECT * FROM "+quoteIdentifier(table)+" NOT INDEXED LIMIT 0")
	if err != nil {
		return 0, err
	}
	columns, err := rows.Columns()
	rows.Close()
	if err != nil {
		return 0, err
	}
	quoted := make([]string, len(columns))
	marks := make([]string, len(columns))
	for i, column := range columns {
		quoted[i], marks[i] = quoteIdentifier(column), "?"
	}
	query := "INSERT INTO " + quoteIdentifier(table) + "(" + strings.Join(quoted, ",") + ") VALUES(" + strings.Join(marks, ",") + ")"
	flush := func(batch [][]any) error {
		tx, err := dst.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stmt, err := tx.PrepareContext(ctx, query)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, values := range batch {
			if _, err := stmt.ExecContext(ctx, values...); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	rows, err = src.QueryContext(ctx, "SELECT "+strings.Join(quoted, ",")+" FROM "+quoteIdentifier(table)+" NOT INDEXED")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	batch := make([][]any, 0, 1000)
	var n int64
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return n, err
		}
		batch = append(batch, values)
		n++
		if len(batch) == 1000 {
			if err := flush(batch); err != nil {
				return n, err
			}
			batch = batch[:0]
		}
	}
	if err := rows.Err(); err != nil {
		return n, err
	}
	if len(batch) > 0 {
		if err := flush(batch); err != nil {
			return n, err
		}
	}
	return n, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
