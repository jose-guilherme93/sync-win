package app

import (
	"encoding/json"
	"net/http"

	"sync-win/server/internal/release"
)

// handleReleaseNotes serves the newest release notes to the dashboard.
//
// The changelog is shipped inside the image and read as is: the same section
// that release-please wrote is the GitHub release body and the screen's source,
// so the two can never disagree.
func (s *Server) handleReleaseNotes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.requireSession(w, r); !ok {
		return
	}
	notes := release.Load(2)
	if notes.Version == "" {
		notes.Version = "unknown"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(notes)
}
