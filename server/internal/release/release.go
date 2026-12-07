// Package release reads the release notes the dashboard shows.
//
// CHANGELOG.md is the single source of truth: release-please writes it from the
// Conventional Commits on main, and the Release workflow uses the same section
// as the GitHub release body. The application must not keep a second copy.
package release

import (
	"os"
	"regexp"
	"strings"
)

// Section is one heading of a release, such as Features or Bug Fixes.
type Section struct {
	Title string   `json:"title"`
	Items []string `json:"items"`
}

// Release is one published version and its notes.
type Release struct {
	Version  string    `json:"version"`
	Date     string    `json:"date,omitempty"`
	Sections []Section `json:"sections"`
}

// Notes is what the endpoint returns: the server's version and the newest
// releases, newest first.
type Notes struct {
	Version  string    `json:"version"`
	Releases []Release `json:"releases"`
}

// The lookup allows the packaged image (/app), a source checkout run by hand,
// and an explicit path for tests and non-standard deployments.
const (
	envPath    = "SYNCWIN_CHANGELOG_PATH"
	envVersion = "SYNCWIN_VERSION"
)

var (
	versionHeading = regexp.MustCompile(`^##\s+\[([0-9]+\.[0-9]+\.[0-9]+)\]`)
	datePattern    = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})`)
	sectionHeading = regexp.MustCompile(`^###\s+(.+?)\s*$`)
	itemLine       = regexp.MustCompile(`^\s*[*-]\s+(.+?)\s*$`)
	markdownLink   = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	commitSuffix   = regexp.MustCompile(`\s*\(\[?[0-9a-f]{7,40}\]?(?:\([^)]*\))?\)\s*$`)
	spaces         = regexp.MustCompile(`\s+`)
)

// Load reads the changelog and returns at most limit releases, newest first.
// A missing file is not an error: a build without the notes answers with the
// version and an empty list, and the screen says the notes are unavailable.
func Load(limit int) Notes {
	notes := Notes{Version: ServerVersion(), Releases: []Release{}}
	path := changelogPath()
	if path == "" {
		return notes
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return notes
	}
	notes.Releases = Parse(string(data), limit)
	if notes.Version == "" && len(notes.Releases) > 0 {
		notes.Version = notes.Releases[0].Version
	}
	return notes
}

// Parse turns a changelog into releases. It understands what release-please
// writes (`## [x.y.z](compare) (date)`, `### Features`, `* item (hash)`) and
// the short manual form (`## [x.y.z] - date`).
func Parse(content string, limit int) []Release {
	if limit <= 0 {
		limit = 2
	}
	var releases []Release
	var current *Release
	var section *Section

	flushSection := func() {
		if current == nil || section == nil {
			return
		}
		if len(section.Items) > 0 {
			current.Sections = append(current.Sections, *section)
		}
		section = nil
	}
	flushRelease := func() {
		flushSection()
		if current == nil {
			return
		}
		if len(current.Sections) > 0 {
			releases = append(releases, *current)
		}
		current = nil
	}

	for _, line := range strings.Split(content, "\n") {
		if match := versionHeading.FindStringSubmatch(line); match != nil {
			flushRelease()
			if len(releases) >= limit {
				break
			}
			current = &Release{Version: match[1]}
			if date := datePattern.FindStringSubmatch(line); date != nil {
				current.Date = date[1]
			}
			continue
		}
		if current == nil {
			continue
		}
		if match := sectionHeading.FindStringSubmatch(line); match != nil {
			flushSection()
			section = &Section{Title: clean(match[1])}
			continue
		}
		if match := itemLine.FindStringSubmatch(line); match != nil {
			if section == nil {
				section = &Section{Title: "Changes"}
			}
			item := cleanItem(match[1])
			// Release-please can list the same change twice: the scoped commit
			// and the pull-request title that repeats it without a scope.
			if item != "" {
				section.Items = addItem(section.Items, item)
			}
			continue
		}
		// A wrapped bullet continues the previous item; release-please does not
		// wrap, but a hand-edited note might.
		if section != nil && len(section.Items) > 0 && strings.HasPrefix(line, "  ") && strings.TrimSpace(line) != "" {
			section.Items[len(section.Items)-1] = cleanItem(section.Items[len(section.Items)-1] + " " + strings.TrimSpace(line))
		}
	}
	flushRelease()
	return releases
}

// ServerVersion is the version of the running server image.
func ServerVersion() string {
	if v := strings.TrimSpace(os.Getenv(envVersion)); v != "" {
		return v
	}
	for _, path := range []string{"/app/version.txt", "version.txt", "../version.txt"} {
		if data, err := os.ReadFile(path); err == nil {
			if v := strings.TrimSpace(string(data)); v != "" {
				return v
			}
		}
	}
	return ""
}

func changelogPath() string {
	if path := strings.TrimSpace(os.Getenv(envPath)); path != "" {
		return path
	}
	for _, path := range []string{"/app/CHANGELOG.md", "CHANGELOG.md", "../CHANGELOG.md"} {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return ""
}

func cleanItem(item string) string {
	item = commitSuffix.ReplaceAllString(item, "")
	item = clean(item)
	return item
}

// addItem adds a note unless the section already describes the same change.
//
// Release-please lists both the merge commit's title and the scoped commit, so
// "show each release note once" and "server: show each release note once"
// arrive as two bullets for one change. The scoped form wins because it says
// where the change lives. Two different scopes with the same text stay apart:
// they are different changes.
func addItem(items []string, item string) []string {
	itemScope, itemRest := splitScope(item)
	for i, existing := range items {
		existingScope, existingRest := splitScope(existing)
		if existingRest != itemRest {
			continue
		}
		if existingScope == itemScope || existingScope == "" || itemScope == "" {
			if existingScope == "" && itemScope != "" {
				items[i] = item
			}
			return items
		}
	}
	return append(items, item)
}

// splitScope separates the conventional-commit scope release-please writes in
// bold ("server: text") from the note itself.
func splitScope(item string) (scope, rest string) {
	if index := strings.Index(item, ": "); index > 0 {
		candidate := item[:index]
		if !strings.ContainsAny(candidate, " \t") && len(candidate) <= 24 {
			return candidate, item[index+2:]
		}
	}
	return "", item
}

func clean(value string) string {
	value = markdownLink.ReplaceAllString(value, "$1")
	value = strings.ReplaceAll(value, "**", "")
	value = strings.ReplaceAll(value, "`", "")
	return strings.TrimSpace(spaces.ReplaceAllString(value, " "))
}
