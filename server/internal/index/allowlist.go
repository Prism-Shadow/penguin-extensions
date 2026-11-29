package index

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// AllowedBlob describes one exact upstream URL authorized by index.json.
type AllowedBlob struct {
	Name        string
	Version     string
	Integrity   string
	Key         string
	ChannelKind string
	URL         string
	AllChannels []Channel
}

// Snapshot is an immutable allowlist built from one validated index.json.
type Snapshot struct {
	Entries     []Entry
	ByURL       map[string]AllowedBlob
	ByKey       map[string]AllowedBlob
	LoadedAt    time.Time
	IndexPath   string
	TotalEntries int
}

// Lookup returns the allowlisted blob for an exact canonical URL.
func (s *Snapshot) Lookup(canonicalURL string) (AllowedBlob, bool) {
	if s == nil {
		return AllowedBlob{}, false
	}
	b, ok := s.ByURL[canonicalURL]
	return b, ok
}

// LookupKey returns the allowlisted blob for an exact 86-char sha512 base64url key.
func (s *Snapshot) LookupKey(key string) (AllowedBlob, bool) {
	if s == nil {
		return AllowedBlob{}, false
	}
	b, ok := s.ByKey[key]
	return b, ok
}

// BuildSnapshot constructs an immutable Snapshot from validated index.json bytes.
func BuildSnapshot(data []byte, indexPath string) (*Snapshot, error) {
	entries, err := ParseDocument(data)
	if err != nil {
		return nil, err
	}
	byURL := make(map[string]AllowedBlob, len(entries)*2)
	byKey := make(map[string]AllowedBlob, len(entries))
	for _, e := range entries {
		if e.Integrity == "" || len(e.Channels) == 0 {
			continue
		}
		key, err := BlobKeyFromIntegrity(e.Integrity)
		if err != nil {
			return nil, fmt.Errorf("%s@%s: %w", e.Name, e.Version, err)
		}
		for _, ch := range e.Channels {
			if ch.URL == "" {
				continue
			}
			blob := AllowedBlob{
				Name:        e.Name,
				Version:     e.Version,
				Integrity:   e.Integrity,
				Key:         key,
				ChannelKind: ch.Kind,
				URL:         ch.URL,
				AllChannels: e.Channels,
			}
			// First entry wins on identical URL; same integrity is already enforced by the index.
			if _, exists := byURL[ch.URL]; !exists {
				byURL[ch.URL] = blob
			}
			if _, exists := byKey[key]; !exists {
				byKey[key] = blob
			}
		}
	}
	return &Snapshot{
		Entries:      entries,
		ByURL:        byURL,
		ByKey:        byKey,
		LoadedAt:     time.Now().UTC(),
		IndexPath:    indexPath,
		TotalEntries: len(entries),
	}, nil
}

// Store holds the active Snapshot via lock-free atomic swap for SIGHUP reloads.
type Store struct {
	current atomic.Pointer[Snapshot]
}

// NewStore creates an empty Store.
func NewStore() *Store {
	return &Store{}
}

// Get returns the active Snapshot (or nil if none has been loaded yet).
func (s *Store) Get() *Snapshot {
	return s.current.Load()
}

// Set atomically swaps the active Snapshot.
func (s *Store) Set(snap *Snapshot) {
	s.current.Store(snap)
}

// LoadFile reads, validates, and atomically activates index.json from disk.
func (s *Store) LoadFile(path string) (*Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	snap, err := BuildSnapshot(data, path)
	if err != nil {
		return nil, err
	}
	s.Set(snap)
	return snap, nil
}

// HotBlobPath returns the canonical immutable filename for a blob key inside blobsDir.
func HotBlobPath(blobsDir, key string) (string, error) {
	if !BlobKeyPattern.MatchString(key) {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	return filepath.Join(blobsDir, key+".tgz"), nil
}
