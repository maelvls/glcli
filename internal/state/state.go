// Package state keeps what the watch commands already printed, so that a
// watch restarted with the same flags (a Monitor re-arms the same command
// every 30 minutes) prints only what is new.
package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Dir is $GLCLI_STATE_DIR, else $XDG_STATE_HOME/glcli, else
// ~/.local/state/glcli.
func Dir() (string, error) {
	if d := os.Getenv("GLCLI_STATE_DIR"); d != "" {
		return d, nil
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "glcli"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "glcli"), nil
}

// Path is the state file of a watch: name says what is watched (readable
// in a directory listing), and the hash of parts (the flags that change
// what is printed) keeps two watches with different flags apart.
func Path(kind, name string, parts ...string) (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(strings.Join(append([]string{kind, name}, parts...), "\x00")))
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '_'
	}, name)
	if len(clean) > 80 {
		clean = clean[:80]
	}
	return filepath.Join(dir, kind, clean+"-"+hex.EncodeToString(h[:4])+".json"), nil
}

// Load reads the state at path into v. It reports false when there is no
// state yet (or it cannot be read: a fresh start is better than a stop).
func Load(path string, v any) (bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, err
	}
	return true, nil
}

// Save writes v to path atomically.
func Save(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
