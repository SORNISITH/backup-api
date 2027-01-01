package backupapi

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	sentFile = ".sent.json" // name -> time of the copies in the other place
	found    = 0            // time of a copy that was found there
)

// Send [Public]: sends new files of Dir to Offsite, encrypted, and deletes there what is gone here; for jobs.Every.
func (m *Module) Send(ctx context.Context) error {
	if m.config.Offsite == nil {
		return errors.New("backup-api: Offsite is required")
	}
	m.sending.Lock()
	defer m.sending.Unlock()
	list, sent := filepath.Join(m.config.Dir, sentFile), map[string]int64{}
	if text, err := os.ReadFile(list); err == nil {
		if err := json.Unmarshal(text, &sent); err != nil {
			return fmt.Errorf("backup-api: %s: %w", list, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	} else if err := m.findSent(ctx, sent); err != nil {
		// A key that may only write is fine: a new copy is more important than the old ones.
		slog.Warn("backup-api: cannot list the other place, delete old copies there by hand", "error", err)
	}
	save := func() error { // after every file, so the next run goes on from here
		text, err := json.Marshal(sent)
		if err != nil {
			return err
		}
		return errors.Join(os.WriteFile(list+".part", text, 0o600), os.Rename(list+".part", list))
	}
	here := map[string]bool{}
	err := filepath.WalkDir(m.config.Dir, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // deleted just now
		}
		if err = errors.Join(err, ctx.Err()); err != nil || !entry.Type().IsRegular() {
			return err
		}
		name, err := filepath.Rel(m.config.Dir, path)
		// NAME.gone is the same file, it is deleted later.
		name = strings.TrimSuffix(filepath.ToSlash(name), gone)
		if err != nil || name == sentFile || strings.HasSuffix(name, ".part") || strings.Contains("/"+name, "/.part-") {
			return err
		}
		here[name] = true
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		at, known := sent[name]
		if err != nil || known && (strings.HasSuffix(path, gone) || at == info.ModTime().UnixMilli()) {
			return err
		}
		if err := m.sendFile(ctx, path, name); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return fmt.Errorf("backup-api: send %s: %w", name, err)
		}
		sent[name] = info.ModTime().UnixMilli()
		return save()
	})
	if err != nil {
		return err
	}
	files, err := m.List()
	if err != nil {
		return err
	}
	for name, at := range sent {
		// A found copy may be the only one after a lost disk: it goes only when Keep new backups are here.
		if here[name] || at == found && len(files) < m.config.Keep {
			continue
		}
		if err := m.config.Offsite.Delete(ctx, name+".enc"); err != nil {
			return fmt.Errorf("backup-api: delete old copy %s: %w", name, err)
		}
		delete(sent, name)
		if err := save(); err != nil {
			return err
		}
	}
	return nil
}

// findSent [Private]: puts the backups that are in the other place into an empty list.
func (m *Module) findSent(ctx context.Context, sent map[string]int64) error {
	store, ok := m.config.Offsite.(Lister)
	if !ok {
		return nil
	}
	backup, others := regexp.MustCompile(`^`+regexp.QuoteMeta(m.config.Name)+`-\d{8}-\d{6}\.\d{3}\.(db|sql)\.gz$`), 0
	err := store.List(ctx, func(name string) error {
		if name, ok := strings.CutSuffix(name, ".enc"); ok && backup.MatchString(name) {
			sent[name] = found
		} else if ok && strings.HasPrefix(name, "files/") {
			others++
		}
		return nil
	})
	if others > 0 { // nobody knows if they were deleted here or lost with the disk
		slog.Warn("backup-api: the list of sent files was lost, old copies in files/ stay in the other place", "files", others)
	}
	return err
}

// sendFile [Private]: sends one file as NAME.enc.
func (m *Module) sendFile(ctx context.Context, path, name string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	out, in := io.Pipe()
	defer out.Close() // Save can stop early
	go func() { in.CloseWithError(encrypt(in, file, m.config.Password)) }()
	return m.config.Offsite.Save(ctx, name+".enc", out)
}

// encrypt [Private]: writes what "openssl enc -d -aes-256-cbc -pbkdf2" can read.
func encrypt(out io.Writer, in io.Reader, password string) error {
	start := append([]byte("Salted__"), make([]byte, 8)...)
	_, _ = rand.Read(start[8:])
	key, err := pbkdf2.Key(sha256.New, password, start[8:], 10_000, 48)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key[:32])
	if err != nil {
		return err
	}
	if _, err := out.Write(start); err != nil {
		return err
	}
	code, part := cipher.NewCBCEncrypter(block, key[32:]), make([]byte, 64<<10)
	for {
		n, err := io.ReadFull(in, part)
		last := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		if err != nil && !last {
			return err
		}
		text := part[:n]
		if last { // the end is filled up to a full block
			fill := aes.BlockSize - n%aes.BlockSize
			for range fill {
				text = append(text, byte(fill))
			}
		}
		code.CryptBlocks(text, text)
		if _, err := out.Write(text); err != nil || last {
			return err
		}
	}
}
