package registry

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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

// BuildSnapshot validates bytes in-memory using the exact single-pass streaming decoder.
func BuildSnapshot(data []byte, maxEntries int, allowLoopback bool) (*Snapshot, error) {
	return BuildSnapshotFromReader(bytes.NewReader(data), int64(len(data)), maxEntries, allowLoopback)
}

// BuildSnapshotFromReader parses index.json in ONE byte-limited, row-by-row streaming pass:
//   - Enforces maxBytes BEFORE buffering the document.
//   - Enforces maxEntries BEFORE decoding/allocating the next row (prevents OOM amplification).
//   - Rejects duplicate and case-variant JSON keys on every entry and nested channel object so
//     our allowlist interpretation is guaranteed identical to exact-key harness readers.
//   - Accepts an explicit empty JSON array `[]` as a valid deny-all generation.
func BuildSnapshotFromReader(r io.Reader, maxBytes int64, maxEntries int, allowLoopback bool) (*Snapshot, error) {
	var limited *io.LimitedReader
	src := r
	if maxBytes > 0 {
		limited = &io.LimitedReader{R: r, N: maxBytes + 1}
		src = limited
	}
	var rawBuf bytes.Buffer
	dec := json.NewDecoder(io.TeeReader(src, &rawBuf))

	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode index.json: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("index.json must be a JSON array")
	}

	var entries []Entry
	byURL := make(map[string]AllowedBlob)
	byKey := make(map[string]AllowedBlob)
	keyChannelSeen := make(map[string]map[string]struct{})

	for idx := 0; dec.More(); idx++ {
		if maxEntries > 0 && idx >= maxEntries {
			return nil, fmt.Errorf("index.json exceeds max entries (%d)", maxEntries)
		}
		if limited != nil && limited.N == 0 {
			return nil, fmt.Errorf("index.json exceeds max bytes (%d)", maxBytes)
		}
		e, err := decodeStrictEntry(dec)
		if err != nil {
			return nil, fmt.Errorf("entry[%d]: %w", idx, err)
		}
		if err := validateAndIndexEntry(idx, e, allowLoopback, byURL, byKey, keyChannelSeen); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}

	tok, err = dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode index.json closing bracket: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != ']' {
		return nil, errors.New("index.json missing closing ']'")
	}
	// Drain any remaining whitespace (and reject trailing tokens or oversized trailing bytes).
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("index.json contains trailing data after array")
	}
	_, _ = io.Copy(io.Discard, io.TeeReader(src, &rawBuf))
	if maxBytes > 0 && int64(rawBuf.Len()) > maxBytes {
		return nil, fmt.Errorf("index.json exceeds max bytes (%d)", maxBytes)
	}

	rawCopy := make([]byte, rawBuf.Len())
	copy(rawCopy, rawBuf.Bytes())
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

func decodeStrictEntry(dec *json.Decoder) (Entry, error) {
	var e Entry
	tok, err := dec.Token()
	if err != nil {
		return e, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return e, errors.New("expected JSON object")
	}

	seenLower := make(map[string]struct{}, 12)
	var hasName, hasVer, hasDesc, hasAuthors, hasLic, hasInteg, hasChannels bool

	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return e, err
		}
		key, ok := ktok.(string)
		if !ok {
			return e, errors.New("expected object key string")
		}
		lower := strings.ToLower(key)
		if _, dup := seenLower[lower]; dup {
			return e, fmt.Errorf("duplicate or case-variant field %q", key)
		}
		seenLower[lower] = struct{}{}

		switch key {
		case "name":
			if err := dec.Decode(&e.Name); err != nil {
				return e, fmt.Errorf("field name: %w", err)
			}
			hasName = true
		case "version":
			if err := dec.Decode(&e.Version); err != nil {
				return e, fmt.Errorf("field version: %w", err)
			}
			hasVer = true
		case "description":
			if err := dec.Decode(&e.Description); err != nil {
				return e, fmt.Errorf("field description: %w", err)
			}
			hasDesc = true
		case "authors":
			if err := dec.Decode(&e.Authors); err != nil {
				return e, fmt.Errorf("field authors: %w", err)
			}
			hasAuthors = true
		case "license":
			if err := dec.Decode(&e.License); err != nil {
				return e, fmt.Errorf("field license: %w", err)
			}
			hasLic = true
		case "integrity":
			if err := dec.Decode(&e.Integrity); err != nil {
				return e, fmt.Errorf("field integrity: %w", err)
			}
			hasInteg = true
		case "channels":
			chs, err := decodeStrictChannels(dec)
			if err != nil {
				return e, fmt.Errorf("field channels: %w", err)
			}
			e.Channels = chs
			hasChannels = true
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return e, fmt.Errorf("field %q: %w", key, err)
			}
		}
	}

	tok, err = dec.Token()
	if err != nil {
		return e, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '}' {
		return e, errors.New("missing closing '}'")
	}
	if !(hasName && hasVer && hasDesc && hasAuthors && hasLic && hasInteg && hasChannels) {
		return e, errors.New("missing one or more required exact lowercase fields")
	}
	return e, nil
}

func decodeStrictChannels(dec *json.Decoder) ([]Channel, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, errors.New("expected array")
	}
	var out []Channel
	for dec.More() {
		ch, err := decodeStrictChannel(dec)
		if err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	tok, err = dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != ']' {
		return nil, errors.New("missing closing ']'")
	}
	return out, nil
}

func decodeStrictChannel(dec *json.Decoder) (Channel, error) {
	var ch Channel
	tok, err := dec.Token()
	if err != nil {
		return ch, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return ch, errors.New("expected channel object")
	}
	seenLower := make(map[string]struct{}, 4)
	var hasKind, hasURL bool
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return ch, err
		}
		key, ok := ktok.(string)
		if !ok {
			return ch, errors.New("expected channel key string")
		}
		lower := strings.ToLower(key)
		if _, dup := seenLower[lower]; dup {
			return ch, fmt.Errorf("duplicate or case-variant channel field %q", key)
		}
		seenLower[lower] = struct{}{}
		switch key {
		case "kind":
			if err := dec.Decode(&ch.Kind); err != nil {
				return ch, err
			}
			hasKind = true
		case "url":
			if err := dec.Decode(&ch.URL); err != nil {
				return ch, err
			}
			hasURL = true
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return ch, err
			}
		}
	}
	tok, err = dec.Token()
	if err != nil {
		return ch, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '}' {
		return ch, errors.New("missing channel closing '}'")
	}
	if !hasKind || !hasURL {
		return ch, errors.New("channel missing exact lowercase kind or url")
	}
	return ch, nil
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

func HotBlobPath(blobsDir, key string) (string, error) {
	if !blobKeyRe.MatchString(key) {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	return filepath.Join(blobsDir, key+".tgz"), nil
}

// LoadFile streams a persisted source-bound index file with both maxBytes and maxEntries enforced.
func (s *Store) LoadFile(path string, maxBytes int64, maxEntries int, allowLoopback bool) (*Snapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("cached index %s exceeds max bytes (%d)", path, maxBytes)
	}
	snap, err := BuildSnapshotFromReader(f, maxBytes, maxEntries, allowLoopback)
	if err != nil {
		return nil, err
	}
	snap.UpdatedAt = info.ModTime().UTC()
	s.Set(snap)
	return snap, nil
}
