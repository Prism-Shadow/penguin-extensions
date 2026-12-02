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
	"sort"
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
	Name          string    `json:"name"`
	Version       string    `json:"version"`
	Title         string    `json:"title,omitempty"`
	TitleZh       string    `json:"titleZh,omitempty"`
	Description   string    `json:"description"`
	DescriptionZh string    `json:"descriptionZh,omitempty"`
	Authors       []string  `json:"authors"`
	License       string    `json:"license"`
	Repository    string    `json:"repository,omitempty"`
	Homepage      string    `json:"homepage,omitempty"`
	Readme        string    `json:"readme,omitempty"`
	Icon          string    `json:"icon,omitempty"`
	Keywords      []string  `json:"keywords,omitempty"`
	Categories    []string  `json:"categories,omitempty"`
	Integrity     string    `json:"integrity"`
	Channels      []Channel `json:"channels"`
	UpdatedAt     int64     `json:"updatedAt,omitempty"`
}

// StaticDoc holds a pre-serialized JSON document and its strong ETag for /index/v1 and /index/v2 endpoints.
type StaticDoc struct {
	Raw  []byte
	ETag string
}

type V2CatalogEntry struct {
	Name       string   `json:"name"`
	Latest     string   `json:"latest"`
	Title      string   `json:"title,omitempty"`
	TitleZh    string   `json:"titleZh,omitempty"`
	Summary    string   `json:"summary"`
	Categories []string `json:"categories,omitempty"`
	UpdatedAt  int64    `json:"updatedAt,omitempty"`
}

type V2PkgVersion struct {
	Version   string    `json:"version"`
	Integrity string    `json:"integrity"`
	Channels  []Channel `json:"channels"`
	UpdatedAt int64     `json:"updatedAt,omitempty"`
}

type V2PkgManifest struct {
	Name     string         `json:"name"`
	License  string         `json:"license"`
	Latest   string         `json:"latest"`
	Versions []V2PkgVersion `json:"versions"`
}

type V2PkgMeta struct {
	Name          string   `json:"name"`
	Title         string   `json:"title,omitempty"`
	TitleZh       string   `json:"titleZh,omitempty"`
	Description   string   `json:"description"`
	DescriptionZh string   `json:"descriptionZh,omitempty"`
	Icon          string   `json:"icon,omitempty"`
	Homepage      string   `json:"homepage,omitempty"`
	Repository    string   `json:"repository,omitempty"`
	Readme        string   `json:"readme,omitempty"`
	Authors       []string `json:"authors"`
	License       string   `json:"license"`
	Keywords      []string `json:"keywords,omitempty"`
	Categories    []string `json:"categories,omitempty"`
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

type AllowedAsset struct {
	Name      string
	Version   string
	File      string
	Integrity string
	Key       string
	Channels  []Channel
}

// Snapshot holds ONE consistent generation of the upstream index bytes, public index docs, and allowlist tables.
type Snapshot struct {
	RawJSON   []byte
	ETag      string
	PublicV1  StaticDoc
	Entries   []Entry
	ByURL     map[string]AllowedBlob
	ByKey     map[string]AllowedBlob
	ByAsset   map[string]AllowedAsset
	V2Catalog StaticDoc
	V2Pkg     map[string]StaticDoc
	V2Meta    map[string]StaticDoc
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

// BuildSnapshot parses and validates index.json via Go's stdlib encoding/json/v2 without URL rewriting.
func BuildSnapshot(raw []byte, allowLoopback bool) (*Snapshot, error) {
	return BuildSnapshotWithBase(raw, allowLoopback, "")
}

// BuildSnapshotWithBase parses and validates index.json, optionally rewriting ONLY display asset URLs
// (icon and readme) to <publicBaseURL>/assets/<name>/<version>/{icon.svg,README.md}.
// Name, version, integrity, and channels are never modified.
func BuildSnapshotWithBase(raw []byte, allowLoopback bool, publicBaseURL string) (*Snapshot, error) {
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
	byAsset := make(map[string]AllowedAsset, len(entries)*2)
	keyChannelSeen := make(map[string]map[string]struct{}, len(entries))
	for i, e := range entries {
		if err := validateAndIndexEntry(i, e, allowLoopback, byURL, byKey, byAsset, keyChannelSeen); err != nil {
			return nil, err
		}
	}

	rawCopy := bytes.Clone(raw)
	rawETag := etagForBytes(rawCopy)
	base := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")

	publicEntries := entries
	publicV1 := StaticDoc{Raw: rawCopy, ETag: rawETag}
	if base != "" {
		publicEntries = make([]Entry, len(entries))
		for i, e := range entries {
			pe := e
			if pe.Icon != "" {
				pe.Icon = fmt.Sprintf("%s/assets/%s/%s/%s", base, pe.Name, pe.Version, assetIconFile)
			}
			if pe.Readme != "" {
				pe.Readme = fmt.Sprintf("%s/assets/%s/%s/%s", base, pe.Name, pe.Version, assetReadmeFile)
			}
			publicEntries[i] = pe
		}
		publicV1 = makeStaticDoc(publicEntries)
	}

	v2Catalog, v2Pkg, v2Meta := buildV2Docs(publicEntries)
	return &Snapshot{
		RawJSON:   rawCopy,
		ETag:      rawETag,
		PublicV1:  publicV1,
		Entries:   entries,
		ByURL:     byURL,
		ByKey:     byKey,
		ByAsset:   byAsset,
		V2Catalog: v2Catalog,
		V2Pkg:     v2Pkg,
		V2Meta:    v2Meta,
		UpdatedAt: time.Now().UTC(),
	}, nil
}

func validateAndIndexEntry(
	i int,
	e Entry,
	allowLoopback bool,
	byURL map[string]AllowedBlob,
	byKey map[string]AllowedBlob,
	byAsset map[string]AllowedAsset,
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
	if e.Icon != "" {
		assetKey := e.Name + "/" + e.Version + "/" + assetIconFile
		if _, exists := byAsset[assetKey]; !exists {
			byAsset[assetKey] = AllowedAsset{
				Name: e.Name, Version: e.Version, File: assetIconFile,
				Integrity: e.Integrity, Key: key, Channels: ordered,
			}
		}
	}
	if e.Readme != "" {
		assetKey := e.Name + "/" + e.Version + "/" + assetReadmeFile
		if _, exists := byAsset[assetKey]; !exists {
			byAsset[assetKey] = AllowedAsset{
				Name: e.Name, Version: e.Version, File: assetReadmeFile,
				Integrity: e.Integrity, Key: key, Channels: ordered,
			}
		}
	}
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

// LoadFromDB loads a persisted source-scoped index snapshot from SQLite without URL rewriting.
func (s *Store) LoadFromDB(ctx context.Context, db *StateDB, sourceURL string, allowLoopback bool) (*Snapshot, error) {
	return s.LoadFromDBWithBase(ctx, db, sourceURL, allowLoopback, "")
}

// LoadFromDBWithBase loads a persisted source-scoped index snapshot from SQLite and applies publicBaseURL rewriting.
func (s *Store) LoadFromDBWithBase(ctx context.Context, db *StateDB, sourceURL string, allowLoopback bool, publicBaseURL string) (*Snapshot, error) {
	raw, updatedAt, ok, err := db.LoadIndexSnapshot(ctx, sourceURL)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, sql.ErrNoRows
	}
	snap, err := BuildSnapshotWithBase(raw, allowLoopback, publicBaseURL)
	if err != nil {
		return nil, err
	}
	snap.UpdatedAt = updatedAt
	s.Set(snap)
	return snap, nil
}

func etagForBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func makeStaticDoc(v any) StaticDoc {
	b, err := jsonv2.Marshal(v)
	if err != nil {
		return StaticDoc{}
	}
	return StaticDoc{Raw: b, ETag: etagForBytes(b)}
}

func summarizeDescription(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	runes := []rune(s)
	if len(runes) > 200 {
		return strings.TrimSpace(string(runes[:199])) + "…"
	}
	return s
}

func buildV2Docs(entries []Entry) (StaticDoc, map[string]StaticDoc, map[string]StaticDoc) {
	byPkg := make(map[string][]Entry)
	for _, e := range entries {
		byPkg[e.Name] = append(byPkg[e.Name], e)
	}
	names := make([]string, 0, len(byPkg))
	for name := range byPkg {
		names = append(names, name)
	}
	sort.Strings(names)

	catalog := make([]V2CatalogEntry, 0, len(names))
	pkgDocs := make(map[string]StaticDoc, len(names))
	metaDocs := make(map[string]StaticDoc, len(names))

	for _, name := range names {
		list := byPkg[name]
		sort.Slice(list, func(i, j int) bool {
			if cmp := CompareSemver(list[i].Version, list[j].Version); cmp != 0 {
				return cmp > 0
			}
			return list[i].Integrity < list[j].Integrity
		})
		latest := list[0]
		catalog = append(catalog, V2CatalogEntry{
			Name:       name,
			Latest:     latest.Version,
			Title:      latest.Title,
			TitleZh:    latest.TitleZh,
			Summary:    summarizeDescription(latest.Description),
			Categories: latest.Categories,
			UpdatedAt:  latest.UpdatedAt,
		})

		versions := make([]V2PkgVersion, 0, len(list))
		for _, e := range list {
			versions = append(versions, V2PkgVersion{
				Version:   e.Version,
				Integrity: e.Integrity,
				Channels:  e.Channels,
				UpdatedAt: e.UpdatedAt,
			})
		}
		pkgDocs[name] = makeStaticDoc(V2PkgManifest{
			Name:     name,
			License:  latest.License,
			Latest:   latest.Version,
			Versions: versions,
		})
		metaDocs[name] = makeStaticDoc(V2PkgMeta{
			Name:          name,
			Title:         latest.Title,
			TitleZh:       latest.TitleZh,
			Description:   latest.Description,
			DescriptionZh: latest.DescriptionZh,
			Icon:          latest.Icon,
			Homepage:      latest.Homepage,
			Repository:    latest.Repository,
			Readme:        latest.Readme,
			Authors:       latest.Authors,
			License:       latest.License,
			Keywords:      latest.Keywords,
			Categories:    latest.Categories,
		})
	}
	return makeStaticDoc(catalog), pkgDocs, metaDocs
}
