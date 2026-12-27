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
