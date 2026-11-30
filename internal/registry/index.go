package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/mod/semver"
)

const maxFallbackChannels = 4

var (
	integrityRe = regexp.MustCompile(`^sha512-([A-Za-z0-9+/]{86}==)$`)
	blobKeyRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{86}$`)
)

type Channel struct {
	Kind string `json:"kind"`
	URL  string `json:"url"`
}

type Entry struct {
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	Description string    `json:"description"`
	Authors     []string  `json:"authors"`
	License     string    `json:"license"`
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
	Channels    []Channel
}

// Snapshot holds ONE consistent generation of both the public index.json bytes and its allowlist tables.
type Snapshot struct {
	RawJSON   []byte
	ETag      string
	Entries   []Entry
	ByURL     map[string]AllowedBlob
	ByKey     map[string]AllowedBlob
	UpdatedAt time.Time
}

type Store struct {
	current atomic.Pointer[Snapshot]
}

func (s *Store) Get() *Snapshot     { return s.current.Load() }
func (s *Store) Set(snap *Snapshot) { s.current.Store(snap) }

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

func CompareSemver(a, b string) int {
	return semver.Compare("v"+strings.TrimPrefix(a, "v"), "v"+strings.TrimPrefix(b, "v"))
}

// BuildSnapshot parses and validates index.json via Go's stdlib encoding/json/v2.
func BuildSnapshot(raw []byte, allowLoopback bool) (*Snapshot, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("index.json must be a JSON array")
	}
	var entries []Entry
	if err := jsonv2.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("parse index.json: %w", err)
	}

	byURL := make(map[string]AllowedBlob, len(entries))
	byKey := make(map[string]AllowedBlob, len(entries))
	keyChannelSeen := make(map[string]map[string]struct{}, len(entries))
	for i, e := range entries {
		if err := validateAndIndexEntry(i, e, allowLoopback, byURL, byKey, keyChannelSeen); err != nil {
			return nil, err
		}
	}

	rawCopy := bytes.Clone(raw)
	sum := sha256.Sum256(rawCopy)
	return &Snapshot{
		RawJSON:   rawCopy,
		ETag:      `"` + hex.EncodeToString(sum[:16]) + `"`,
		Entries:   entries,
		ByURL:     byURL,
		ByKey:     byKey,
		UpdatedAt: time.Now().UTC(),
	}, nil
}

func validateAndIndexEntry(
	i int,
	e Entry,
	allowLoopback bool,
	byURL map[string]AllowedBlob,
	byKey map[string]AllowedBlob,
	keyChannelSeen map[string]map[string]struct{},
) error {
	if strings.TrimSpace(e.Name) == "" {
		return fmt.Errorf("entry[%d]: missing name", i)
	}
	if !semver.IsValid("v" + strings.TrimPrefix(e.Version, "v")) {
		return fmt.Errorf("entry[%d] (%s): invalid semver %q", i, e.Name, e.Version)
	}
	if strings.TrimSpace(e.Description) == "" || strings.TrimSpace(e.License) == "" || len(e.Authors) == 0 {
		return fmt.Errorf("entry[%d] (%s@%s): missing description, license, or authors", i, e.Name, e.Version)
	}
	for _, a := range e.Authors {
		if strings.TrimSpace(a) == "" {
			return fmt.Errorf("entry[%d] (%s@%s): empty or null author entry", i, e.Name, e.Version)
		}
	}
	if len(e.Channels) == 0 {
		return fmt.Errorf("entry[%d] (%s@%s): missing channels", i, e.Name, e.Version)
	}
	key, err := BlobKeyFromIntegrity(e.Integrity)
	if err != nil {
		return fmt.Errorf("entry[%d] (%s@%s): %w", i, e.Name, e.Version, err)
	}

	ordered := prioritizeChannels(e.Channels)
	for j, ch := range e.Channels {
		if strings.TrimSpace(ch.Kind) == "" {
			return fmt.Errorf("entry[%d] (%s@%s) channels[%d]: missing kind", i, e.Name, e.Version, j)
		}
		u, err := FetchableURL(ch.URL, allowLoopback)
		if err != nil {
			return fmt.Errorf("entry[%d] (%s@%s) channels[%d]: %w", i, e.Name, e.Version, j, err)
		}
		if u.Fragment != "" {
			return fmt.Errorf("entry[%d] (%s@%s) channels[%d]: fragment not allowed", i, e.Name, e.Version, j)
		}
		if prev, exists := byURL[ch.URL]; exists && prev.Integrity != e.Integrity {
			return fmt.Errorf("conflicting digests for url %q (%s vs %s)", ch.URL, prev.Integrity, e.Integrity)
		}
		byURL[ch.URL] = AllowedBlob{
			Name: e.Name, Version: e.Version, Integrity: e.Integrity,
			Key: key, ChannelKind: ch.Kind, URL: ch.URL, Channels: ordered,
		}
	}

	seen, ok := keyChannelSeen[key]
	if !ok {
		seen = make(map[string]struct{}, len(ordered))
		keyChannelSeen[key] = seen
		byKey[key] = AllowedBlob{
			Name: e.Name, Version: e.Version, Integrity: e.Integrity,
			Key: key, ChannelKind: ordered[0].Kind, URL: ordered[0].URL,
		}
	}
	acc := byKey[key]
	for _, ch := range ordered {
		if len(acc.Channels) >= maxFallbackChannels {
			break
		}
		if _, dup := seen[ch.URL]; dup {
			continue
		}
		seen[ch.URL] = struct{}{}
		acc.Channels = append(acc.Channels, ch)
	}
	byKey[key] = acc
	return nil
}

func prioritizeChannels(channels []Channel) []Channel {
	out := make([]Channel, 0, len(channels))
	for _, ch := range channels {
		if ch.Kind == "github" {
			out = append(out, ch)
		}
	}
	for _, ch := range channels {
		if ch.Kind != "github" {
			out = append(out, ch)
		}
	}
	return out
}

// HotBlobPath returns the 2-level hex-sharded on-disk path (<blobsDir>/<b0>/<b1>/<key>.tgz)
// derived from the first two raw bytes of the SHA-512 digest so no single directory accumulates
// excessive entries (256x256 = 65,536 uniform case-insensitive shards).
func HotBlobPath(blobsDir, key string) (string, error) {
	if !blobKeyRe.MatchString(key) {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	prefix, err := base64.RawURLEncoding.DecodeString(key[:4])
	if err != nil || len(prefix) < 2 {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	return filepath.Join(blobsDir, hex.EncodeToString(prefix[:1]), hex.EncodeToString(prefix[1:2]), key+".tgz"), nil
}

// LoadFromDB loads a persisted source-scoped index snapshot from SQLite.
func (s *Store) LoadFromDB(ctx context.Context, db *StateDB, sourceURL string, allowLoopback bool) (*Snapshot, error) {
	raw, updatedAt, ok, err := db.LoadIndexSnapshot(ctx, sourceURL)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, sql.ErrNoRows
	}
	snap, err := BuildSnapshot(raw, allowLoopback)
	if err != nil {
		return nil, err
	}
	snap.UpdatedAt = updatedAt
	s.Set(snap)
	return snap, nil
}
