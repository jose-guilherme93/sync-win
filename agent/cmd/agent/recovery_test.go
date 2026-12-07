package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The unit and the token file were the only copies of the credential. A lost
// unit then meant a reboot left no agent at all, and the updater had nothing to
// rebuild it with. The state file is now the durable copy.
func TestPersistCredentialsWritesTheAgentState(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	state := loadAgentState()
	persistCredentials(state, "device-1", "token-1")

	path := stateFilePath()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("state file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state mode = %o, want 600: the token is a credential", info.Mode().Perm())
	}
	got := loadAgentStateFrom(path)
	if got.DeviceID != "device-1" || got.DeviceToken != "token-1" {
		t.Fatalf("state = %+v, want the persisted credential", got)
	}
}

func TestPersistCredentialsIgnoresEmptyValues(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	state := loadAgentState()
	persistCredentials(state, "", "token")
	persistCredentials(state, "device", "")
	if _, err := os.Stat(stateFilePath()); err == nil {
		t.Fatal("an incomplete credential must not create a state file")
	}
}

func TestEnsureTokenFileCreatesAPrivateFileAndNeverOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync-win", "device-token")
	if err := ensureTokenFile(path, "token-1", "sync-win"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "token-1\n" {
		t.Fatalf("token file = %q", data)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 640", info.Mode().Perm())
	}

	// A reinstall writes the current token; the updater's older copy must not
	// replace it.
	if err := ensureTokenFile(path, "older-token", "sync-win"); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if string(data) != "token-1\n" {
		t.Fatalf("an existing token file was overwritten: %q", data)
	}
}

func TestUnitTokenFilePath(t *testing.T) {
	for _, tc := range []struct {
		name string
		unit string
		want string
	}{
		{
			name: "separate argument",
			unit: "[Service]\nExecStart=/usr/local/bin/sync-win-agent daemon --server http://s --device-id id --device-token-file /etc/sync-win/device-token --interval 5s\n",
			want: "/etc/sync-win/device-token",
		},
		{
			name: "equals form",
			unit: "[Service]\nExecStart=/usr/local/bin/sync-win-agent daemon --device-token-file=/run/token\n",
			want: "/run/token",
		},
		{
			name: "inline token",
			unit: "[Service]\nExecStart=/usr/local/bin/sync-win-agent daemon --device-token abc\n",
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := unitTokenFilePath(tc.unit); got != tc.want {
				t.Fatalf("path = %q, want %q", got, tc.want)
			}
		})
	}
}

// A unit systemd can no longer find stays active from memory until the next
// reboot. The running daemon's argv is the only copy of the credential left,
// and the root updater must use it to rebuild the unit.
func TestCredentialsFromRunningAgent(t *testing.T) {
	root := t.TempDir()
	pidDir := filepath.Join(root, "4242")
	if err := os.MkdirAll(pidDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmdline := strings.Join([]string{
		"/usr/local/bin/sync-win-agent", "daemon",
		"--server", "http://sync.local:8080",
		"--device-id", "device-9",
		"--device-token", "token-9",
	}, "\x00") + "\x00"
	if err := os.WriteFile(filepath.Join(pidDir, "cmdline"), []byte(cmdline), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "cgroup"), []byte("0::/system.slice/sync-win-agent.service\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A second process that is the updater itself, not a daemon.
	updaterDir := filepath.Join(root, "4243")
	if err := os.MkdirAll(updaterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(updaterDir, "cmdline"), []byte("/usr/local/bin/sync-win-agent\x00update\x00--device-id\x00wrong\x00--device-token\x00wrong\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(updaterDir, "cgroup"), []byte("0::/system.slice/sync-win-agent-update.service\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	original := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = original })

	id, token, server := credentialsFromRunningAgent()
	if id != "device-9" || token != "token-9" || server != "http://sync.local:8080" {
		t.Fatalf("credentials = %q/%q/%q, want the running daemon's", id, token, server)
	}
}

func TestCredentialsFromRunningAgentReadsTheTokenFile(t *testing.T) {
	root := t.TempDir()
	pidDir := filepath.Join(root, "7")
	if err := os.MkdirAll(pidDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(root, "device-token")
	if err := os.WriteFile(tokenPath, []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmdline := strings.Join([]string{
		"/usr/local/bin/sync-win-agent", "daemon",
		"--device-id", "device-7",
		"--device-token-file", tokenPath,
	}, "\x00") + "\x00"
	if err := os.WriteFile(filepath.Join(pidDir, "cmdline"), []byte(cmdline), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "cgroup"), []byte("0::/system.slice/sync-win-agent.service\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	original := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = original })

	id, token, _ := credentialsFromRunningAgent()
	if id != "device-7" || token != "file-token" {
		t.Fatalf("credentials = %q/%q, want the token file contents", id, token)
	}
}
