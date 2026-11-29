package index

import (
	"crypto/sha512"
	"encoding/json"
	"testing"
)

func TestBlobKeyFromIntegrity_MatchesPluginIndexVector(t *testing.T) {
	// Real integrity from packages/@penguinharness/la/ng/language-typst/0.0.4/manifest.toml
	integrity := "sha512-ebOnRwgf6QllvZzzerP5NmvyrqSWN9YUIlxzIGrF//ny2YR/KeliZ1Y0vKjyWBuUefxQVff/u+5wG8jzzfVDnA=="
	key, err := BlobKeyFromIntegrity(integrity)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "ebOnRwgf6QllvZzzerP5NmvyrqSWN9YUIlxzIGrF__ny2YR_KeliZ1Y0vKjyWBuUefxQVff_u-5wG8jzzfVDnA"
	if key != want {
		t.Fatalf("key mismatch:\n got: %s\nwant: %s", key, want)
	}
	if len(key) != 86 || !BlobKeyPattern.MatchString(key) {
		t.Fatalf("expected 86-char base64url key, got len=%d %q", len(key), key)
	}
}

func TestBlobKeyFromIntegrity_RejectsInvalid(t *testing.T) {
	for _, bad := range []string{
		"",
		"sha256-abcdef==",
		"sha512-short==",
		"sha512-../bad/path==",
	} {
		if _, err := BlobKeyFromIntegrity(bad); err == nil {
			t.Errorf("expected error for %q, got nil", bad)
		}
	}
}

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.0.2", "0.0.10", -1},
		{"0.2.19-rc.2", "0.2.19", -1},
		{"0.2.19-rc.2", "0.2.19-rc.10", -1},
		{"0.2.19", "0.2.20", -1},
		{"1.0.0", "1.0.0", 0},
		{"2.0.0", "1.9.9", 1},
	}
	for _, tc := range cases {
		if got := CompareSemver(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareSemver(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestBuildSnapshot_ExactAllowlist(t *testing.T) {
	sum := sha512.Sum512([]byte("tarball-bytes"))
	integrity := IntegrityFromDigest(sum)
	doc, _ := json.Marshal([]Entry{
		{
			Name:        "@penguinharness/demo",
			Version:     "1.0.0",
			Description: "Demo plugin",
			Authors:     []string{"Alice <@alice>"},
			License:     "MIT",
			Integrity:   integrity,
			Channels: []Channel{
				{Kind: "github", URL: "https://github.com/Prism-Shadow/demo/releases/download/v1.0.0/demo-1.0.0.tgz"},
				{Kind: "npm", URL: "https://registry.npmjs.org/@penguinharness/demo/-/demo-1.0.0.tgz"},
			},
		},
	})

	snap, err := BuildSnapshot(doc, "index.json")
	if err != nil {
		t.Fatalf("BuildSnapshot failed: %v", err)
	}
	if len(snap.ByURL) != 2 {
		t.Fatalf("expected 2 allowlisted URLs, got %d", len(snap.ByURL))
	}
	if _, ok := snap.Lookup("https://github.com/Prism-Shadow/demo/releases/download/v1.0.0/demo-1.0.0.tgz"); !ok {
		t.Fatal("expected github channel URL in allowlist")
	}
	if _, ok := snap.Lookup("https://github.com/evil/repo/releases/download/v1/malware.tgz"); ok {
		t.Fatal("unlisted URL must not be in allowlist")
	}
}
