package registry

import (
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/mod/semver"
)

var (
	integrityRe = regexp.MustCompile(`^sha512-([A-Za-z0-9+/]{86}==)$`)
	blobKeyRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{86}$`)
)

type Channel struct {
	Kind string `json:"kind"`
	URL  string `json:"url,omitempty"`
}

type Entry struct {
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	Description string    `json:"description"`
	Authors     []string  `json:"authors"`
	License     string    `json:"license"`
	Icon        string    `json:"icon,omitempty"`
	Readme      string    `json:"readme,omitempty"`
	Integrity   string    `json:"integrity"`
	Channels    []Channel `json:"channels"`
	UpdatedAt   int64     `json:"updatedAt,omitempty"`
}

type AllowedBlob struct {
	Name        string
	Version     string
	Integrity   string
	Key         string
	ChannelKind string
	URL         string
}

type Snapshot struct {
	Entries  []Entry
	ByURL    map[string]AllowedBlob
	ByKey    map[string]AllowedBlob
	LoadedAt time.Time
}

// Store holds the active allowlist snapshot via lock-free atomic pointer swap.
type Store struct {
	current atomic.Pointer[Snapshot]
}

func (s *Store) Get() *Snapshot     { return s.current.Load() }
func (s *Store) Set(snap *Snapshot) { s.current.Store(snap) }
func (s *Store) LoadFile(path string) (*Snapshot, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	snap, err := BuildSnapshot(raw)
	if err != nil {
		return nil, err
	}
	s.Set(snap)
	return snap, nil
}

// BlobKeyFromIntegrity converts npm's "sha512-<base64>" into the 86-char base64url key
// matching plugin-index/src/entry.ts.
func BlobKeyFromIntegrity(integrity string) (string, error) {
	m := integrityRe.FindStringSubmatch(integrity)
	if m == nil {
		return "", fmt.Errorf("invalid sha512 integrity %q", integrity)
	}
	raw, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil || len(raw) != sha512.Size {
		return "", fmt.Errorf("invalid sha512 digest %q", integrity)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func IntegrityFromDigest(sum [sha512.Size]byte) string {
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

// CompareSemver compares two SemVer 2.0 strings using the official golang.org/x/mod/semver package.
func CompareSemver(a, b string) int {
	va, vb := "v"+strings.TrimPrefix(a, "v"), "v"+strings.TrimPrefix(b, "v")
	aOk, bOk := semver.IsValid(va), semver.IsValid(vb)
	switch {
	case aOk && bOk:
		return semver.Compare(va, vb)
	case aOk:
		return 1
	case bOk:
		return -1
	default:
		return strings.Compare(a, b)
	}
}

func ParseIndexDocument(data []byte) ([]Entry, error) {
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decode index.json: %w", err)
	}
	if entries == nil {
		return nil, fmt.Errorf("index.json must be a JSON array")
	}
	for i, e := range entries {
		if strings.TrimSpace(e.Name) == "" || strings.TrimSpace(e.Version) == "" {
			return nil, fmt.Errorf("entry[%d]: missing name or version", i)
		}
		if e.Integrity != "" {
			if _, err := BlobKeyFromIntegrity(e.Integrity); err != nil {
				return nil, fmt.Errorf("entry[%d] (%s@%s): %w", i, e.Name, e.Version, err)
			}
		}
		for j, ch := range e.Channels {
			if ch.URL == "" {
				continue
			}
			u, err := url.Parse(ch.URL)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
				return nil, fmt.Errorf("entry[%d] channels[%d]: invalid url %q", i, j, ch.URL)
			}
		}
	}
	return entries, nil
}

func BuildSnapshot(data []byte) (*Snapshot, error) {
	entries, err := ParseIndexDocument(data)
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
			return nil, err
		}
		for _, ch := range e.Channels {
			if ch.URL == "" {
				continue
			}
			b := AllowedBlob{Name: e.Name, Version: e.Version, Integrity: e.Integrity, Key: key, ChannelKind: ch.Kind, URL: ch.URL}
			if _, ok := byURL[ch.URL]; !ok {
				byURL[ch.URL] = b
			}
			if _, ok := byKey[key]; !ok {
				byKey[key] = b
			}
		}
	}
	return &Snapshot{Entries: entries, ByURL: byURL, ByKey: byKey, LoadedAt: time.Now().UTC()}, nil
}

func HotBlobPath(blobsDir, key string) (string, error) {
	if !blobKeyRe.MatchString(key) {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	return filepath.Join(blobsDir, key+".tgz"), nil
}
