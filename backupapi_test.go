package backupapi

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dbconnector "github.com/SORNISITH/db-connector"
)

func TestBackup(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, dialect, table string) {
		ctx := context.Background()
		for _, query := range []string{"CREATE TABLE " + table + " (id INTEGER PRIMARY KEY, name VARCHAR(50))", "INSERT INTO " + table + " (id, name) VALUES (1, 'saved ខ្មែរ')"} {
			if _, err := db.Exec(query); err != nil {
				t.Fatal(err)
			}
		}
		dsn := map[string]string{"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"), "mysql": env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true")}[dialect]
		uploaded := ""
		m := New(Config{DB: db, Dialect: dialect, DSN: dsn, Dir: filepath.Join(t.TempDir(), "backups"), Keep: 2, Upload: func(_ context.Context, path string) error { uploaded = path; return nil }})
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		var path string
		for range 3 {
			var err error
			if path, err = m.Backup(ctx); err != nil {
				if strings.Contains(err.Error(), "version mismatch") {
					t.Skip(err)
				}
				t.Fatal(err)
			}
			time.Sleep(2 * time.Millisecond)
		}
		files, err := m.List()
		if err != nil || len(files) != 2 || files[0] != path || uploaded != path {
			t.Fatal(files, path, uploaded, err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Error("others can read the backup")
		}
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		packed, err := gzip.NewReader(file)
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(packed)
		if err != nil {
			t.Fatal(err)
		}
		if dialect != "sqlite" {
			if !strings.Contains(string(content), "saved ខ្មែរ") {
				t.Error("the row is not in the backup")
			}
			return
		}
		restored := filepath.Join(t.TempDir(), "restored.db")
		if err := os.WriteFile(restored, content, 0o600); err != nil {
			t.Fatal(err)
		}
		copy, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: "sqlite", DSN: restored})
		if err != nil {
			t.Fatal(err)
		}
		defer copy.Close()
		var text string
		if err := copy.DB.QueryRow("SELECT name FROM " + table).Scan(&text); err != nil || text != "saved ខ្មែរ" {
			t.Error(text, err)
		}
	})
}

func TestFailedBackupLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	m := New(Config{Dialect: "postgres", DSN: "postgres://user:topsecret@127.0.0.1:1/none", Dir: dir, Tool: "pg_dump"})
	if err := m.Init(); err != nil {
		t.Skip(err)
	}
	_, err := m.Backup(context.Background())
	left, _ := os.ReadDir(dir)
	if err == nil || strings.Contains(err.Error(), "topsecret") || len(left) != 0 || errors.Is(err, os.ErrNotExist) {
		t.Error(err, left)
	}
	cmd, _ := m.command(context.Background())
	if strings.Contains(strings.Join(cmd.Args, " "), "topsecret") {
		t.Error("the password is in the process list")
	}
}

// eachDatabase runs a test on SQLite, and on PostgreSQL and MySQL when they answer.
func eachDatabase(t *testing.T, test func(t *testing.T, db *sql.DB, dialect, table string)) {
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			table := fmt.Sprintf("nz_test_%d", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + table); err != nil {
					t.Error(err)
				}
				db.Close()
			})
			test(t, db.DB, name, table)
		})
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
