package backupapi

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	dbconnector "github.com/SORNISITH/db-connector"
)

type away struct {
	files map[string][]byte
	saved int
}

func (a *away) Save(_ context.Context, name string, content io.Reader) error {
	data, err := io.ReadAll(content)
	a.files[name], a.saved = data, a.saved+1
	return err
}

func (a *away) Delete(_ context.Context, name string) error {
	delete(a.files, name)
	return nil
}

func (a *away) List(_ context.Context, each func(name string) error) error {
	for name := range a.files {
		if err := each(name); err != nil {
			return err
		}
	}
	return nil
}

func TestLostList(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: "sqlite", DSN: filepath.Join(dir, "app.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old, other, picture := "app-20200101-000000.000.db.gz.enc", "shop-20200101-000000.000.db.gz.enc", "files/uploads/one.enc"
	place := &away{files: map[string][]byte{old: nil, other: nil, picture: nil, "notes.txt": nil}}
	m := New(Config{DB: db.DB, Name: "app", Dir: filepath.Join(dir, "backups"), Keep: 2, Offsite: place, Password: strings.Repeat("secret", 4)})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	// A new disk: with no or one backup here, the old copy may be the only good one.
	for backups := range 3 {
		if backups > 0 {
			if _, err := m.Backup(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.Send(ctx); err != nil {
			t.Fatal(err)
		}
		if _, there := place.files[old]; there != (backups < 2) {
			t.Fatalf("%d backups here, the old copy is there: %v", backups, there)
		}
	}
	for _, name := range []string{other, picture, "notes.txt"} {
		if _, there := place.files[name]; !there {
			t.Error("deleted a file that is not an old backup of this app: ", name)
		}
	}
}

func TestSend(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: "sqlite", DSN: filepath.Join(dir, "app.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pictures, place := filepath.Join(dir, "uploads"), &away{files: map[string][]byte{}}
	picture := bytes.Repeat([]byte("picture "), 20_000)
	if err := os.MkdirAll(pictures, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pictures, "one"), picture, 0o600); err != nil {
		t.Fatal(err)
	}
	config := Config{DB: db.DB, Dir: filepath.Join(dir, "backups"), Keep: 1, Files: []string{pictures}, Offsite: place, Password: "short"}
	if New(config).Init() == nil {
		t.Fatal("a short password is fine")
	}
	config.Password = strings.Repeat("secret", 4)
	m := New(config)
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	run := func() string {
		t.Helper()
		path, err := m.Backup(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Send(ctx); err != nil {
			t.Fatal(err)
		}
		return filepath.Base(path) + ".enc"
	}
	first := run()
	if place.files[first] == nil || len(place.files) != 2 || bytes.Contains(place.files["files/uploads/one.enc"], []byte("picture")) {
		t.Fatal(len(place.files))
	}
	if err := m.Send(ctx); err != nil || place.saved != 2 {
		t.Fatal("sent again", place.saved, err)
	}
	// A deleted picture stays there as long as here, the old backup goes.
	if err := os.Remove(filepath.Join(pictures, "one")); err != nil {
		t.Fatal(err)
	}
	second := run()
	if place.files[first] != nil || place.files[second] == nil || place.files["files/uploads/one.enc"] == nil || place.saved != 3 {
		t.Fatal(len(place.files), place.saved)
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip(err)
	}
	cmd := exec.Command("openssl", "enc", "-d", "-aes-256-cbc", "-pbkdf2", "-pass", "env:BACKUP_PASSWORD")
	cmd.Env, cmd.Stdin = append(os.Environ(), "BACKUP_PASSWORD="+config.Password), bytes.NewReader(place.files["files/uploads/one.enc"])
	if got, err := cmd.Output(); err != nil || !bytes.Equal(got, picture) {
		t.Fatal("openssl cannot read it", len(got), err)
	}
	if err := os.Remove(filepath.Join(config.Dir, "files", "uploads", "one"+gone)); err != nil {
		t.Fatal(err)
	}
	if err := m.Send(ctx); err != nil || place.files["files/uploads/one.enc"] != nil {
		t.Fatal("the deleted picture stays for ever", err)
	}
}

type writeOnly struct{ *away }

func (writeOnly) List(context.Context, func(string) error) error { return os.ErrPermission }

func TestSendWithoutList(t *testing.T) {
	dir := t.TempDir()
	db, err := dbconnector.Open(t.Context(), dbconnector.Config{Dialect: "sqlite", DSN: filepath.Join(dir, "app.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	place := &away{files: map[string][]byte{}}
	m := New(Config{DB: db.DB, Dir: filepath.Join(dir, "backups"), Offsite: writeOnly{place}, Password: strings.Repeat("secret", 4)})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Backup(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := m.Send(t.Context()); err != nil || len(place.files) != 1 {
		t.Fatal(err, len(place.files))
	}
}
