# backup-api: Database backups with one line

**[Example](https://sornisith.github.io/example/backup-api)**

Saves a packed copy of the database and deletes old copies. Works with SQLite, PostgreSQL and MySQL while the app is running. It can send every copy to another place.

## Configuration

```go
backup := backupapi.New(backupapi.Config{DB: db.DB, Dialect: string(db.Dialect), DSN: dsn})
err := backup.Init()
jobs.Every("backup", 24*time.Hour, backup.Run) // job-api
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `DB` | `*sql.DB` | required for SQLite |
| `DSN` | `string` | required for PostgreSQL `postgres://user:pass@host/name` and MySQL `user:pass@tcp(host:3306)/name` |
| `Dir` | `string` | `"./backups"` |
| `Files` | `[]string` | none; folders to copy too, for example `"./data/uploads"`: only new files each time |
| `Name` | `string` | `"app"` |
| `Keep` | `int` | `7` newest files |
| `Tool` | `string` | `"pg_dump"` or `"mysqldump"` |
| `Upload` | `func(ctx, path string) error` | none |
| `Offsite` | `backupapi.Store` | none; `fileapi.S3{...}` of another company: `Send` keeps an encrypted copy of `Dir` there |
| `Password` | `string` | required with `Offsite`, 20+ characters |

## Custom

An encrypted copy of everything in another place, with `file-api`:

```go
s3 := fileapi.S3{Endpoint: "https://ID.r2.cloudflarestorage.com", Region: "auto", Bucket: "my-backups", AccessKey: key, SecretKey: secret}
backup := backupapi.New(backupapi.Config{DB: db.DB, Offsite: s3, Password: password})
jobs.Every("backup away", time.Hour, backup.Send) // only new files
```

```bash
export BACKUP_PASSWORD=... # read a copy
openssl enc -d -aes-256-cbc -pbkdf2 -pass env:BACKUP_PASSWORD -in app-20260101-000000.000.sql.gz.enc -out app.sql.gz
```

Only the database, not encrypted:

```go
cloud := fileapi.S3FromEnv()
backupapi.Config{Upload: func(ctx context.Context, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return cloud.Save(ctx, filepath.Base(path), file)
}}
```

Restore:

```bash
gunzip -c app-20260101-000000.000.sql.gz | psql "$DATABASE_URL"  # PostgreSQL, empty database
gunzip -c app-20260101-000000.000.sql.gz | mysql -u user -p name # MySQL
gunzip -c app-20260101-000000.000.db.gz > app.db                 # SQLite, stop the app first, delete app.db-wal and app.db-shm
```

## API

- `backupapi.New(config Config) *Module`, `(m *Module) Init() error`
- `Run(ctx) error`: for `jobs.Every`
- `Send(ctx) error`: new files to `Offsite`, what is gone here is deleted there
- `Backup(ctx) (path string, err error)`, `List() ([]string, error)`: newest first

## Limits

- PostgreSQL needs `pg_dump` with the version of the server or newer, MySQL needs `mysqldump`.
- Files on the same computer are lost with it: use `Offsite`.
- Keep `Password` in a password manager, not only on the server: without it the copies are lost.
- Who has the server also has the key of `Offsite`: turn on versions or a lock for the bucket at the provider.
- `Dir/.sent.json` lists the files in `Offsite`. When it is lost, `Send` finds the old backups again (`Offsite` with `List`, `fileapi.S3` has it) and deletes them after `Keep` new ones; old copies in `files/` stay, delete them by hand. A key that may not list files still sends; then delete the old backups by hand too.
- `Upload` does not delete old copies in the other place.
- Deleted files stay in the copy for some days. Images in S3 or MinIO: `files.Copy(ctx, dir, keep)` of `file-api`.
- Test a restore before you need it.
