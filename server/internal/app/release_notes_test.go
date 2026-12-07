package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"sync-win/server/internal/release"
)

func TestReleaseNotesRequiresASession(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleReleaseNotes(rec, httptest.NewRequest(http.MethodGet, "/api/release-notes", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestReleaseNotesReturnsTheTwoNewestVersions(t *testing.T) {
	const changelog = "## [0.19.0](https://example/compare) (2026-12-07)\n\n" +
		"### Features\n\n* **web:** release notes screen ([abc1234](https://example/commit/abc1234))\n\n" +
		"## [0.18.0](https://example/compare) (2026-11-16)\n\n" +
		"### Bug Fixes\n\n* keep the newest history rows\n\n" +
		"## [0.17.2](https://example/compare) (2026-11-16)\n\n" +
		"### Bug Fixes\n\n* older note\n"
	path := filepath.Join(t.TempDir(), "CHANGELOG.md")
	if err := os.WriteFile(path, []byte(changelog), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNCWIN_CHANGELOG_PATH", path)
	t.Setenv("SYNCWIN_VERSION", "0.19.0")

	s := newTestServer(t)
	_, token, _ := newAuthedDevice(t, s, "release-notes@example.com")
	req := httptest.NewRequest(http.MethodGet, "/api/release-notes", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.handleReleaseNotes(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var notes release.Notes
	if err := json.Unmarshal(rec.Body.Bytes(), &notes); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	if notes.Version != "0.19.0" {
		t.Errorf("version = %q, want 0.19.0", notes.Version)
	}
	if len(notes.Releases) != 2 {
		t.Fatalf("releases = %d, want the two newest", len(notes.Releases))
	}
	if notes.Releases[0].Version != "0.19.0" || notes.Releases[1].Version != "0.18.0" {
		t.Errorf("order = %q, %q", notes.Releases[0].Version, notes.Releases[1].Version)
	}
	items := notes.Releases[0].Sections[0].Items
	if len(items) != 1 || items[0] != "web: release notes screen" {
		t.Errorf("items = %#v, want clean text without markdown or the commit link", items)
	}
}
