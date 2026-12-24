// Package backupapi:
//
//	backup := backupapi.New(backupapi.Config{DB: db.DB, Dialect: string(db.Dialect), DSN: dsn})
//	err := backup.Init()
//	jobs.Every("backup", 24*time.Hour, backup.Run) // job-api
//
// Custom: Config{Dir: "/backups", Keep: 30, Upload: toCloud}
package backupapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Config [Public]: settings and dependencies.
type Config struct {
	Dialect string                                       // "sqlite" (default) | "postgres" | "mysql"
	DB      *sql.DB                                      // required for sqlite
	DSN     string                                       // required for postgres "postgres://user:pass@host/name" and mysql "user:pass@tcp(host:3306)/name"
	Dir     string                                       // "./backups" (default)
	Name    string                                       // "app" (default) -> app-20260101-000000.db.gz
	Keep    int                                          // 7 (default), newest files that stay
	Tool    string                                       // "pg_dump" | "mysqldump" (default)
	Upload  func(ctx context.Context, path string) error // copies a finished backup to another place
}

// Module [Public]: saves copies of a database.
type Module struct {
	config Config
	busy   sync.Mutex
}

// New [Public]: creates the module.
func New(config Config) *Module {
	if config.Dialect == "" {
		config.Dialect = "sqlite"
	}
	if config.Dir == "" {
		config.Dir = "./backups"
	}
	if config.Name == "" {
		config.Name = "app"
	}
	if config.Keep == 0 {
		config.Keep = 7
	}
	if config.Tool == "" {
		config.Tool = map[string]string{"postgres": "pg_dump", "mysql": "mysqldump"}[config.Dialect]
	}
	return &Module{config: config}
}

// Init [Public]: checks the config and creates the folder.
func (m *Module) Init() error {
	c := m.config
	if c.Keep < 1 || strings.ContainsAny(c.Name, `/\*?[`) {
		return errors.New("backup-api: wrong Keep or Name")
	}
	if c.Dialect == "sqlite" {
		if c.DB == nil {
			return errors.New("backup-api: DB is required for sqlite")
		}
	} else {
		if _, err := m.command(context.Background()); err != nil {
			return err
		}
		if _, err := exec.LookPath(c.Tool); err != nil {
			return fmt.Errorf("backup-api: install %s: %w", c.Tool, err)
		}
	}
	return os.MkdirAll(c.Dir, 0o700)
}

// Run [Public]: makes a backup, for jobs.Every.
func (m *Module) Run(ctx context.Context) error {
	_, err := m.Backup(ctx)
	return err
}

// Backup [Public]: makes a backup, deletes the oldest ones and returns the new file.
func (m *Module) Backup(ctx context.Context) (string, error) {
	m.busy.Lock()
	defer m.busy.Unlock()
	kind := ".sql.gz"
	if m.config.Dialect == "sqlite" {
		kind = ".db.gz"
	}
	path := filepath.Join(m.config.Dir, m.config.Name+"-"+time.Now().UTC().Format("20060102-150405.000")+kind)
	// The .part name keeps a half written backup out of the list.
	part := path + ".part"
	if err := m.write(ctx, part); err != nil {
		return "", errors.Join(fmt.Errorf("backup-api: %w", err), os.Remove(part))
	}
	if err := os.Rename(part, path); err != nil {
		return "", err
	}
	if m.config.Upload != nil {
		if err := m.config.Upload(ctx, path); err != nil {
			return path, fmt.Errorf("backup-api: upload: %w", err)
		}
	}
	files, err := m.List()
	if err != nil {
		return path, err
	}
	for _, old := range files[min(m.config.Keep, len(files)):] {
		if err := os.Remove(old); err != nil {
			return path, err
		}
	}
	return path, nil
}

// List [Public]: returns the backup files, newest first.
func (m *Module) List() ([]string, error) {
	files, err := filepath.Glob(filepath.Join(m.config.Dir, m.config.Name+"-[0-9]*.gz"))
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(files)-1; i < j; i, j = i+1, j-1 {
		files[i], files[j] = files[j], files[i]
	}
	return files, nil
}

// write [Private]: writes a packed copy of the database.
func (m *Module) write(ctx context.Context, path string) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	packed := gzip.NewWriter(file)
	if m.config.Dialect == "sqlite" {
		err = m.copySQLite(ctx, packed, path+".db")
	} else {
		err = m.dump(ctx, packed)
	}
	if err = errors.Join(err, packed.Close()); err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

// copySQLite [Private]: copies the open database without stopping it.
func (m *Module) copySQLite(ctx context.Context, out io.Writer, temp string) error {
	defer os.Remove(temp)
	if _, err := m.config.DB.ExecContext(ctx, "VACUUM INTO ?", temp); err != nil {
		return err
	}
	file, err := os.Open(temp)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.Copy(out, file)
	return err
}

// dump [Private]: runs pg_dump or mysqldump.
func (m *Module) dump(ctx context.Context, out io.Writer) error {
	cmd, err := m.command(ctx)
	if err != nil {
		return err
	}
	var problem bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &problem
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", m.config.Tool, err, strings.TrimSpace(problem.String()))
	}
	return nil
}

// command [Private]: makes the dump command, the password goes in the environment and not in the process list.
func (m *Module) command(ctx context.Context) (*exec.Cmd, error) {
	switch m.config.Dialect {
	case "postgres":
		u, err := url.Parse(m.config.DSN)
		if err != nil || u.Host == "" || u.Scheme != "postgres" && u.Scheme != "postgresql" {
			return nil, errors.New("backup-api: DSN must look like postgres://user:pass@host/name")
		}
		password, _ := u.User.Password()
		u.User = url.User(u.User.Username())
		cmd := exec.CommandContext(ctx, m.config.Tool, "--no-owner", "--no-privileges", "--dbname="+u.String())
		cmd.Env = append(os.Environ(), "PGPASSWORD="+password)
		return cmd, nil
	case "mysql":
		dsn, err := mysql.ParseDSN(m.config.DSN)
		if err != nil || dsn.DBName == "" {
			return nil, errors.New("backup-api: DSN must look like user:pass@tcp(host:3306)/name")
		}
		args := []string{"--single-transaction", "--no-tablespaces", "--user=" + dsn.User}
		if dsn.Net == "unix" {
			args = append(args, "--socket="+dsn.Addr)
		} else {
			host, port, err := net.SplitHostPort(dsn.Addr)
			if err != nil {
				return nil, errors.New("backup-api: wrong address in DSN")
			}
			args = append(args, "--host="+host, "--port="+port, "--protocol=tcp")
		}
		cmd := exec.CommandContext(ctx, m.config.Tool, append(args, "--", dsn.DBName)...)
		cmd.Env = append(os.Environ(), "MYSQL_PWD="+dsn.Passwd)
		return cmd, nil
	}
	return nil, fmt.Errorf("backup-api: unknown Dialect %q", m.config.Dialect)
}
