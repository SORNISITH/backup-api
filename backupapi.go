// Package backupapi:
//
//	backup := backupapi.New(backupapi.Config{DB: db.DB, Dialect: string(db.Dialect), DSN: dsn})
//	err := backup.Init()
//	jobs.Every("backup", 24*time.Hour, backup.Run) // job-api
//	jobs.Every("backup away", time.Hour, backup.Send) // with Config{Offsite: s3, Password: secret}
//
// Custom: Config{Dir: "/backups", Keep: 30, Files: []string{"./data/uploads"}, Upload: toCloud}
package backupapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	Dialect  string                                       // "sqlite" (default) | "postgres" | "mysql"
	DB       *sql.DB                                      // required for sqlite
	DSN      string                                       // required for postgres "postgres://user:pass@host/name" and mysql "user:pass@tcp(host:3306)/name"
	Dir      string                                       // "./backups" (default)
	Name     string                                       // "app" (default) -> app-20260101-000000.db.gz
	Keep     int                                          // 7 (default), newest files that stay
	Tool     string                                       // "pg_dump" | "mysqldump" (default)
	Files    []string                                     // []string{"./data/uploads"}: folders to copy too, only new files each time
	Upload   func(ctx context.Context, path string) error // copies a finished backup to another place
	Offsite  Store                                        // fileapi.S3{...} of another company: Send keeps an encrypted copy of Dir there
	Password string                                       // required with Offsite, 20+ characters; without it nobody can read the copies
}

// Store [Interface]: another place for the copies, fileapi.S3 has these methods.
type Store interface {
	Save(ctx context.Context, name string, content io.Reader) error
	Delete(ctx context.Context, name string) error
}

// Lister [Interface]: a Store that can name its files; then Send finds its old copies again when its list is lost, fileapi.S3 can.
type Lister interface {
	List(ctx context.Context, each func(name string) error) error
}

// Module [Public]: saves copies of a database.
type Module struct {
	config  Config
	busy    sync.Mutex
	sending sync.Mutex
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
	if c.Offsite != nil && len(c.Password) < 20 {
		return errors.New("backup-api: Offsite needs a Password of 20 characters or more")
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
	for i, folder := range c.Files {
		inside, err := filepath.Rel(folder, c.Dir)
		if err != nil || inside != ".." && !strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
			return fmt.Errorf("backup-api: Dir is inside of %s, or one of them is not a full path", folder)
		}
		for _, other := range c.Files[:i] {
			if filepath.Base(other) == filepath.Base(folder) {
				return fmt.Errorf("backup-api: two folders with the name %s in Files", filepath.Base(folder))
			}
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
	if err := m.dropHalf(); err != nil {
		return "", fmt.Errorf("backup-api: %w", err)
	}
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
	uploadErr := m.copyFiles(ctx)
	if m.config.Upload != nil {
		if err := m.config.Upload(ctx, path); err != nil {
			uploadErr = errors.Join(uploadErr, fmt.Errorf("backup-api: upload: %w", err))
		}
	}
	// Old files go also after a failed upload, or they fill the disk.
	files, err := m.List()
	if err != nil {
		return path, errors.Join(uploadErr, err)
	}
	for _, old := range files[min(m.config.Keep, len(files)):] {
		if err := os.Remove(old); err != nil {
			return path, errors.Join(uploadErr, err)
		}
	}
	return path, uploadErr
}

// dropHalf [Private]: deletes half written backups of a server that stopped, older than a day.
func (m *Module) dropHalf() error {
	files, err := filepath.Glob(filepath.Join(m.config.Dir, m.config.Name+"-[0-9]*.gz.part*"))
	for _, path := range files {
		if info, e := os.Stat(path); e == nil && time.Since(info.ModTime()) > 24*time.Hour {
			err = errors.Join(err, os.Remove(path))
		}
	}
	return err
}

// copyFiles [Private]: copies new files of the folders to Dir/files/NAME.
func (m *Module) copyFiles(ctx context.Context) error {
	var problems error
	for _, folder := range m.config.Files {
		if err := m.mirror(ctx, folder, filepath.Join(m.config.Dir, "files", filepath.Base(folder))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			problems = errors.Join(problems, fmt.Errorf("backup-api: files: %w", err))
		}
	}
	return problems
}

const gone = ".gone" // a file that is not in the app any more

// mirror [Private]: copies new and changed files; a deleted one stays Keep days as NAME.gone.
func (m *Module) mirror(ctx context.Context, from, to string) error {
	if _, err := os.Stat(from); err != nil {
		return err // no uploads yet
	}
	if err := os.MkdirAll(to, 0o700); err != nil {
		return err
	}
	// os.Root: a link in the folder never leads out of it.
	source, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	defer target.Close()
	err = fs.WalkDir(source.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return err
		}
		if entry.IsDir() {
			return target.MkdirAll(name, 0o700)
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			return nil // deleted just now, or a link
		}
		if err != nil {
			return err
		}
		if old, err := target.Stat(name); err == nil && old.Size() == info.Size() && old.ModTime().Equal(info.ModTime()) {
			return nil
		}
		return copyFile(source, target, name, info.ModTime())
	})
	if err != nil {
		return err
	}
	return fs.WalkDir(target.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if strings.HasSuffix(name, gone) {
			info, err := entry.Info()
			if err == nil && time.Since(info.ModTime()) > time.Duration(m.config.Keep)*24*time.Hour {
				err = target.Remove(name)
			}
			return err
		}
		if _, err := source.Stat(name); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		now := time.Now()
		return errors.Join(target.Rename(name, name+gone), target.Chtimes(name+gone, now, now))
	})
}

// copyFile [Private]: copies one file, half copies never get the real name.
func copyFile(from, to *os.Root, name string, at time.Time) error {
	in, err := from.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	part := name + ".part" + gone
	out, err := to.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Close()); err == nil {
		err = to.Chtimes(part, at, at)
	}
	if err != nil {
		return errors.Join(err, to.Remove(part))
	}
	return to.Rename(part, name)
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
