package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDeviceHistoryEndpointsHideDeviceExistence covers the three device
// endpoints that used to load the device before authenticating. An
// unauthenticated caller got 403 for a real id and 404 for an invented one,
// which makes the whole id space enumerable and reports a missing credential
// as a permission problem.
func TestDeviceHistoryEndpointsHideDeviceExistence(t *testing.T) {
	s := newTestServer(t)
	_, _, deviceID := newAuthedDevice(t, s, "history-owner@example.com")
	missingID := "00000000-0000-0000-0000-000000000000"

	endpoints := []struct {
		name   string
		method string
		suffix string
		handle func(*Server, http.ResponseWriter, *http.Request, string)
	}{
		{
			name:   "history",
			method: http.MethodGet,
			suffix: "/telemetry/history",
			handle: func(s *Server, w http.ResponseWriter, r *http.Request, id string) {
				s.handleTelemetryHistory(w, r, id)
			},
		},
		{
			name:   "series",
			method: http.MethodGet,
			suffix: "/telemetry/series?window=1h",
			handle: func(s *Server, w http.ResponseWriter, r *http.Request, id string) {
				s.handleTelemetrySeries(w, r, id)
			},
		},
		{
			name:   "delete",
			method: http.MethodDelete,
			suffix: "/telemetry/delete",
			handle: func(s *Server, w http.ResponseWriter, r *http.Request, id string) {
				s.handleDeleteDeviceTelemetry(w, r, id)
			},
		},
	}

	for _, endpoint := range endpoints {
		t.Run(endpoint.name, func(t *testing.T) {
			statusFor := func(id, token string) (int, string) {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(endpoint.method, "/api/devices/"+id+endpoint.suffix, nil)
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				endpoint.handle(s, rec, req, id)
				return rec.Code, rec.Body.String()
			}

			// Without a credential the answer must be identical for a real and
			// an invented id; a difference is the oracle.
			realStatus, realBody := statusFor(deviceID, "")
			missingStatus, missingBody := statusFor(missingID, "")
			if realStatus != missingStatus || realBody != missingBody {
				t.Errorf("unauthenticated answer reveals device existence: %d %q vs %d %q",
					realStatus, realBody, missingStatus, missingBody)
			}

			// With another owner's session the device must look absent, not
			// forbidden, exactly like a missing one.
			_, otherToken, _ := newAuthedDevice(t, s, "other-owner-"+endpoint.name+"@example.com")
			foreignStatus, foreignBody := statusFor(deviceID, otherToken)
			otherMissingStatus, otherMissingBody := statusFor(missingID, otherToken)
			if foreignStatus != http.StatusNotFound {
				t.Errorf("another owner's device = %d, want 404", foreignStatus)
			}
			if foreignStatus != otherMissingStatus || foreignBody != otherMissingBody {
				t.Errorf("authenticated answer reveals device existence: %d %q vs %d %q",
					foreignStatus, foreignBody, otherMissingStatus, otherMissingBody)
			}
		})
	}
}

// TestLegacyInstallerKeepsTokenOutOfTheUnit covers the legacy user-service
// installer. It used to interpolate the device token into ExecStart in a unit
// created under a 022 umask, so any local user could read a working credential.
// The token must live in a 0600 file the agent is pointed at.
func TestLegacyInstallerKeepsTokenOutOfTheUnit(t *testing.T) {
	s := newTestServer(t)
	s.flags.EnableLegacyInstall = true
	_, sessionToken, _ := newAuthedDevice(t, s, "legacy-install@example.com")

	req := httptest.NewRequest(http.MethodGet, "/api/agent/install.sh?hostname=pc&user=alice", nil)
	req.Header.Set("Authorization", "Bearer "+sessionToken)
	rec := httptest.NewRecorder()
	s.handleAgentInstallScript(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	script := rec.Body.String()

	if !strings.Contains(script, `DEVICE_TOKEN="`) {
		t.Fatal("the script no longer carries the enrollment token")
	}
	if strings.Contains(script, "--device-token ") {
		t.Error("the unit still passes the device token on the command line")
	}
	if !strings.Contains(script, "--device-token-file") {
		t.Error("the unit does not point the agent at a token file")
	}
	if !strings.Contains(script, "umask 077") {
		t.Error("the token file is not created with a private umask")
	}
	// The token has to be in the script body (it enrolls and probes the
	// device), but it must never appear in an ExecStart line: the user unit is
	// written under the caller's umask and is therefore world-readable.
	for _, line := range strings.Split(script, "\n") {
		if strings.HasPrefix(line, "ExecStart=") && strings.Contains(line, "DEVICE_TOKEN") {
			t.Errorf("the service unit embeds the device token: %s", line)
		}
	}
}
