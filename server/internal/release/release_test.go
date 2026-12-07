package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fixture = `# Changelog

Preamble that belongs to no release.

## [0.19.0](https://example/compare/v0.18.0...v0.19.0) (2026-12-07)

### Features

* **web:** release notes screen ([abc1234](https://example/commit/abc1234))
* server: read the notes from the changelog ([def5678](https://example/commit/def5678))

### Bug Fixes

* **agent:** stop summing guest time twice ([0123abc](https://example/commit/0123abc))
* keep the newest history rows,
  even when wrapped ([456def0](https://example/commit/456def0))

## [0.18.0](https://example/compare/v0.17.2...v0.18.0) (2026-11-16)

### Features

* agent fleet screen ([aaa1111](https://example/commit/aaa1111))

## [0.17.2](https://example/compare/v0.17.1...v0.17.2) (2026-11-16)

### Bug Fixes

* older note ([bbb2222](https://example/commit/bbb2222))
`

func TestParseKeepsTheTwoNewestReleasesAndCleansItems(t *testing.T) {
	releases := Parse(fixture, 2)
	if len(releases) != 2 {
		t.Fatalf("releases = %d, want 2", len(releases))
	}
	if releases[0].Version != "0.19.0" || releases[0].Date != "2026-12-07" {
		t.Fatalf("newest = %+v, want 0.19.0 on 2026-12-07", releases[0])
	}
	if releases[1].Version != "0.18.0" {
		t.Fatalf("second = %q, want 0.18.0", releases[1].Version)
	}
	if len(releases[0].Sections) != 2 {
		t.Fatalf("sections = %#v, want Features and Bug Fixes", releases[0].Sections)
	}
	features := releases[0].Sections[0]
	if features.Title != "Features" || len(features.Items) != 2 {
		t.Fatalf("features = %#v", features)
	}
	if features.Items[0] != "web: release notes screen" {
		t.Fatalf("first item = %q, want the scope without markdown or the commit link", features.Items[0])
	}
	if strings.Contains(strings.Join(features.Items, " "), "http") || strings.Contains(strings.Join(features.Items, " "), "**") {
		t.Fatalf("markdown leaked into the items: %#v", features.Items)
	}
	fixes := releases[0].Sections[1]
	if fixes.Items[1] != "keep the newest history rows, even when wrapped" {
		t.Fatalf("continuation line = %q", fixes.Items[1])
	}
}

func TestParseHandlesTheShortHeadingForm(t *testing.T) {
	releases := Parse("## [1.2.3] - 2026-01-02\n\n### Notes\n\n* one\n", 1)
	if len(releases) != 1 || releases[0].Version != "1.2.3" || releases[0].Date != "2026-01-02" {
		t.Fatalf("releases = %#v", releases)
	}
	if releases[0].Sections[0].Title != "Notes" || releases[0].Sections[0].Items[0] != "one" {
		t.Fatalf("section = %#v", releases[0].Sections)
	}
}

func TestLoadReadsTheConfiguredChangelogAndVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CHANGELOG.md")
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envPath, path)
	t.Setenv(envVersion, "0.19.0")

	notes := Load(2)
	if notes.Version != "0.19.0" {
		t.Fatalf("version = %q", notes.Version)
	}
	if len(notes.Releases) != 2 || notes.Releases[0].Version != "0.19.0" {
		t.Fatalf("releases = %#v", notes.Releases)
	}
}

func TestLoadWithoutAFileStillReportsTheVersion(t *testing.T) {
	t.Setenv(envPath, filepath.Join(t.TempDir(), "missing.md"))
	t.Setenv(envVersion, "0.19.0")
	notes := Load(2)
	if notes.Version != "0.19.0" {
		t.Fatalf("version = %q", notes.Version)
	}
	if notes.Releases == nil || len(notes.Releases) != 0 {
		t.Fatalf("releases = %#v, want an empty non-nil list", notes.Releases)
	}
}

func TestParseDropsDuplicateItems(t *testing.T) {
	content := "## [0.19.1](x) (2026-12-07)\n\n### Bug Fixes\n\n" +
		"* **server:** the same change ([1111111](u))\n" +
		"* the same change ([2222222](u))\n" +
		"* **server:** the same change ([3333333](u))\n" +
		"* server: another change\n"
	releases := Parse(content, 1)
	if len(releases) != 1 || len(releases[0].Sections) != 1 {
		t.Fatalf("releases = %#v", releases)
	}
	items := releases[0].Sections[0].Items
	if len(items) != 2 || items[0] != "server: the same change" {
		t.Fatalf("items = %#v, want one scoped copy of the repeated change", items)
	}
}

func TestParseKeepsTheSameTextUnderDifferentScopes(t *testing.T) {
	content := "## [0.19.1](x) (2026-12-07)\n\n### Features\n\n" +
		"* server: refresh the cache\n* web: refresh the cache\n"
	releases := Parse(content, 1)
	items := releases[0].Sections[0].Items
	if len(items) != 2 {
		t.Fatalf("items = %#v, want both scopes kept", items)
	}
}

// The repository changelog is the real input; release-please lists a merge
// commit's title next to the scoped commit, and the screen must not show the
// change twice.
func TestRepositoryChangelogHasNoDuplicateItems(t *testing.T) {
	data, err := os.ReadFile("../../../CHANGELOG.md")
	if err != nil {
		t.Skip(err)
	}
	for _, release := range Parse(string(data), 50) {
		for _, section := range release.Sections {
			seen := map[string]string{}
			for _, item := range section.Items {
				scope, rest := splitScope(item)
				if previous, ok := seen[rest]; ok && (previous == "" || scope == "" || previous == scope) {
					t.Errorf("%s %s repeats %q (scopes %q and %q)", release.Version, section.Title, rest, previous, scope)
				}
				seen[rest] = scope
			}
		}
	}
}
