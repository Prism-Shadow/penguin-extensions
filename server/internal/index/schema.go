package index

import (
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// IntegrityPattern matches npm's sha512 integrity format: "sha512-" + 86 base64 chars + "==".
var IntegrityPattern = regexp.MustCompile(`^sha512-([A-Za-z0-9+/]{86}==)$`)

// BlobKeyPattern matches the 86-char path-safe base64url digest key used by plugin-index/src/entry.ts.
var BlobKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{86}$`)

// Channel is one distribution channel of an index entry.
type Channel struct {
	Kind string `json:"kind"`
	URL  string `json:"url,omitempty"`
}

// Entry represents one row of PenguinHarness's published index.json.
// Unknown fields are preserved on raw round-trip via RawEntry when rewriting assets.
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

// BlobKeyFromIntegrity converts "sha512-<base64>" into the 86-character base64url key,
// matching plugin-index/src/entry.ts's entryKey() byte-for-byte.
func BlobKeyFromIntegrity(integrity string) (string, error) {
	m := IntegrityPattern.FindStringSubmatch(integrity)
	if m == nil {
		return "", fmt.Errorf("invalid sha512 integrity %q", integrity)
	}
	raw, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil || len(raw) != sha512.Size {
		return "", fmt.Errorf("invalid sha512 digest length in %q", integrity)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// IntegrityFromDigest formats a 64-byte SHA-512 digest as "sha512-<base64>".
func IntegrityFromDigest(sum [sha512.Size]byte) string {
	return "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

// ParseDocument parses and validates a published index.json document.
// Returns an error if the document is not a valid JSON array or if any row lacks required fields.
func ParseDocument(data []byte) ([]Entry, error) {
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decode index.json: %w", err)
	}
	if entries == nil {
		return nil, fmt.Errorf("index.json must be a JSON array")
	}
	for i, e := range entries {
		if strings.TrimSpace(e.Name) == "" {
			return nil, fmt.Errorf("entry[%d]: missing name", i)
		}
		if strings.TrimSpace(e.Version) == "" {
			return nil, fmt.Errorf("entry[%d] (%s): missing version", i, e.Name)
		}
		if e.Integrity != "" {
			if _, err := BlobKeyFromIntegrity(e.Integrity); err != nil {
				return nil, fmt.Errorf("entry[%d] (%s@%s): %w", i, e.Name, e.Version, err)
			}
		}
		for j, ch := range e.Channels {
			if strings.TrimSpace(ch.Kind) == "" {
				return nil, fmt.Errorf("entry[%d] (%s@%s) channels[%d]: missing kind", i, e.Name, e.Version, j)
			}
			if ch.URL != "" {
				if err := ValidateChannelURL(ch.URL); err != nil {
					return nil, fmt.Errorf("entry[%d] (%s@%s) channels[%d]: %w", i, e.Name, e.Version, j, err)
				}
			}
		}
	}
	return entries, nil
}

// ValidateChannelURL checks that a channel URL is a well-formed http(s) URL without credentials.
func ValidateChannelURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid url %q: %w", raw, err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("unsupported url scheme %q in %q", u.Scheme, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("missing host in %q", raw)
	}
	if u.User != nil {
		return fmt.Errorf("url must not contain credentials: %q", raw)
	}
	return nil
}
