package database

import (
	"compress/gzip"
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestBusinessBackupPreservesBusinessAndOmitsLogRows(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "live.db")
	db, err := Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO cards(user_id,name,type,data) VALUES(1,'fixture','data','{"data_content":"one\ntwo"}');
	INSERT INTO xy_orders(owner_id,account_id,order_no,status,data) VALUES(1,'a','fixture','pending_ship','{"delivery_card_sent":true}');
	INSERT INTO auto_reply_receipts(owner_id,account_id,receipt_key,claim_token,expires_at) VALUES(1,'a','fixture','claim',9999999999999);
	INSERT INTO event_logs(kind,message) VALUES('auto_delivery','history');
	INSERT INTO xy_db_backup_log(status,file_name) VALUES('success','old.db')`)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(directory, "business.db.gz")
	stats, err := ExportBusinessBackup(context.Background(), source, target)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Tables < 10 || stats.Rows < 3 {
		t.Fatal(stats)
	}
	input, err := os.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	compressed, err := gzip.NewReader(input)
	if err != nil {
		t.Fatal(err)
	}
	defer compressed.Close()
	restored := filepath.Join(directory, "restored.db")
	output, err := os.Create(restored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(output, compressed); err != nil {
		t.Fatal(err)
	}
	output.Close()
	copy, err := sql.Open("sqlite", restored)
	if err != nil {
		t.Fatal(err)
	}
	defer copy.Close()
	for table, want := range map[string]int{"cards": 1, "xy_orders": 1, "auto_reply_receipts": 1, "event_logs": 0, "xy_db_backup_log": 0} {
		var count int
		if err := copy.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != want {
			t.Fatal(table, count, err)
		}
	}
	var stock string
	if err := copy.QueryRow(`SELECT json_extract(data,'$.data_content') FROM cards`).Scan(&stock); err != nil || stock != "one\ntwo" {
		t.Fatal(stock, err)
	}
	var history int
	if err := db.QueryRow(`SELECT count(*) FROM event_logs`).Scan(&history); err != nil || history != 1 {
		t.Fatal("backup modified source", history, err)
	}
	var integrity string
	if err := copy.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatal(integrity, err)
	}
	_, err = ExportBusinessBackup(context.Background(), source, target)
	if err == nil {
		t.Fatal("existing backup overwritten")
	}
}
