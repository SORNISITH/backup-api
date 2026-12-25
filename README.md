# backup-api: Database backups with one line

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

## Custom

Copy to S3 with `file-api`:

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
- `Backup(ctx) (path string, err error)`, `List() ([]string, error)`: newest first

## Limits

- PostgreSQL needs `pg_dump` with the version of the server or newer, MySQL needs `mysqldump`.
- Files on the same computer are lost with it: use `Upload`.
- `Upload` does not delete old copies in the other place.
- Deleted files stay in the copy for some days. Images in S3 or MinIO: `files.Copy(ctx, dir, keep)` of `file-api`.
- Test a restore before you need it.
