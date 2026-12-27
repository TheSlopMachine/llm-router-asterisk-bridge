package conversation

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/transcript"
)

// Snapshot is a finished reply that a later request can resume from.
type Snapshot struct {
	Hash    string `json:"hash"`
	Account string `json:"account"`
	Session string `json:"session"`
	// Session is the harness session or thread id.
	// Message is the last message or turn of the reply.
	Message        string   `json:"message"`
	AnonymizeTools bool     `json:"anonymize_tools,omitempty"`
	ToolAliases    []string `json:"tool_aliases,omitempty"`
	Created        int64    `json:"created"`
}

// Index maps prefix hashes to snapshots. It persists as JSON lines.
type Index struct {
	path    string
	maxAge  time.Duration
	mutex   sync.Mutex
	entries map[transcript.Hash]Snapshot
	lines   int
}

// OpenIndex loads the index file. Entries older than maxAge are skipped.
func OpenIndex(path string, maxAge time.Duration) (*Index, error) {
	index := &Index{path: path, maxAge: maxAge, entries: map[transcript.Hash]Snapshot{}}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return index, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var snapshot Snapshot
		if json.Unmarshal(scanner.Bytes(), &snapshot) != nil {
			continue
		}
		hash, valid := transcript.ParseHash(snapshot.Hash)
		if !valid || index.expired(snapshot) {
			continue
		}
		index.entries[hash] = snapshot
		index.lines++
	}
	return index, scanner.Err()
}

// Put records a snapshot.
func (i *Index) Put(hash transcript.Hash, snapshot Snapshot) error {
	snapshot.Hash = hash.String()
	if snapshot.Created == 0 {
		snapshot.Created = time.Now().Unix()
	}
	line, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	i.mutex.Lock()
	defer i.mutex.Unlock()
	if err := os.MkdirAll(filepath.Dir(i.path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(i.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Write(append(line, '\n')); err != nil {
		return err
	}
	i.entries[hash] = snapshot
	i.lines++
	return nil
}

// Get returns the snapshot of a hash.
func (i *Index) Get(hash transcript.Hash) (Snapshot, bool) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	snapshot, found := i.entries[hash]
	if !found || i.expired(snapshot) {
		return Snapshot{}, false
	}
	return snapshot, true
}

// Prune drops expired entries and rewrites the file.
func (i *Index) Prune() error {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	for hash, snapshot := range i.entries {
		if i.expired(snapshot) {
			delete(i.entries, hash)
		}
	}
	if i.lines == len(i.entries) {
		return nil
	}
	temporary := i.path + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	writer := bufio.NewWriter(file)
	for _, snapshot := range i.entries {
		line, err := json.Marshal(snapshot)
		if err != nil {
			file.Close()
			return err
		}
		writer.Write(append(line, '\n'))
	}
	if err := writer.Flush(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, i.path); err != nil {
		return err
	}
	i.lines = len(i.entries)
	return nil
}

func (i *Index) expired(snapshot Snapshot) bool {
	return time.Since(time.Unix(snapshot.Created, 0)) > i.maxAge
}
