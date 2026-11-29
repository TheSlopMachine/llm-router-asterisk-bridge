// Package account keeps one harness home directory per account slot. The
// sign-in the harness stores there never leaves it: the bridge reads only
// the status the harness reports.
package account

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
)

// ErrSlot marks an invalid slot name.
var ErrSlot = errors.New("account slot must match ^[a-z0-9][a-z0-9-]{0,63}$")

var slotPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Store is the directory of account slots.
type Store struct {
	Root string
}

// Home returns the home directory of a slot and creates it.
func (s Store) Home(slot string) (string, error) {
	if !slotPattern.MatchString(slot) {
		return "", ErrSlot
	}
	directory := filepath.Join(s.Root, slot)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	return directory, nil
}

// Path returns the home directory of a slot without creating it.
func (s Store) Path(slot string) string { return filepath.Join(s.Root, slot) }

// Exists reports whether the slot has a directory.
func (s Store) Exists(slot string) bool {
	if !slotPattern.MatchString(slot) {
		return false
	}
	info, err := os.Stat(filepath.Join(s.Root, slot))
	return err == nil && info.IsDir()
}

// List returns every slot.
func (s Store) List() ([]string, error) {
	entries, err := os.ReadDir(s.Root)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	slots := []string{}
	for _, entry := range entries {
		if entry.IsDir() && slotPattern.MatchString(entry.Name()) {
			slots = append(slots, entry.Name())
		}
	}
	return slots, nil
}

// Remove deletes a slot with its sign-in and sessions.
func (s Store) Remove(slot string) error {
	if !slotPattern.MatchString(slot) {
		return ErrSlot
	}
	return os.RemoveAll(filepath.Join(s.Root, slot))
}
