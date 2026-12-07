package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"sync-win/agent/collectors"
	"sync-win/agent/internal/contract"
)

var syncwinContract = contract.MustLoad()

var errAgentRestartRequested = errors.New("agent restart requested")

var (
	maxFileSizeBytes   = syncwinContract.Collection.MaxFileBytes
	maxUploadFileBytes = min(maxFileSizeBytes, syncwinContract.ServerLimitsMirrored.MaxFileBytesServer)
	maxOutputBytes     = syncwinContract.Commands.OutputCapBytes
	maxBackoff         = syncwinContract.BackoffMax()
	agentVersion       = syncwinContract.AgentVersion
)

var httpClient = &http.Client{Timeout: syncwinContract.HTTPTimeout()}

type agentState struct {
	DeviceID                string            `json:"device_id,omitempty"`
	DeviceToken             string            `json:"device_token,omitempty"`
	HardwareFingerprint     string            `json:"hardware_fingerprint,omitempty"`
	LastSyncHashes          map[string]string `json:"last_sync_hashes"`
	LastSaveSyncHashes      map[string]string `json:"last_save_sync_hashes"`
	LastWorkspaceHashes     map[string]string `json:"last_workspace_hashes"`
	LastPreferenceSync      time.Time         `json:"last_preference_sync"`
	LastAppInventorySync    time.Time         `json:"last_app_inventory_sync"`
	LastSystemInventorySync time.Time         `json:"last_system_inventory_sync"`
	LastSaveSync            time.Time         `json:"last_save_sync"`
	LastWorkspaceSync       time.Time         `json:"last_workspace_sync"`
}

type preferencePayload struct {
	Category     string `json:"category"`
	Filename     string `json:"filename"`
	RelativePath string `json:"relative_path"`
	Content      string `json:"content"`
	Encoding     string `json:"encoding,omitempty"`
}

type preferenceSyncResponse struct {
	Saved    []preferencePayload `json:"saved"`
	Rejected []struct {
		Filename string `json:"filename"`
		Reason   string `json:"reason"`
	} `json:"rejected"`
}

func (st *agentState) save() {
	saveAgentState(st)
}

func (st *agentState) pruneSyncHashes(keep map[string]bool) {
	pruneSyncHashes(st, keep)
}

func stateFilePath() string {
	return contract.StatePath()
}

func loadAgentState() *agentState {
	return loadAgentStateFrom(stateFilePath())
}

// loadAgentStateFrom reads a state file by explicit path. The root updater runs
// outside the daemon's unit, so it cannot rely on STATE_DIRECTORY being set and
// needs to name the daemon's file directly.
func loadAgentStateFrom(path string) *agentState {
	state := &agentState{LastSyncHashes: map[string]string{}, LastSaveSyncHashes: map[string]string{}, LastWorkspaceHashes: map[string]string{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	if err := json.Unmarshal(data, state); err != nil {
		log.Printf("discarding corrupt agent state %s: %v", path, err)
		return &agentState{LastSyncHashes: map[string]string{}, LastSaveSyncHashes: map[string]string{}, LastWorkspaceHashes: map[string]string{}}
	}
	if state.LastSyncHashes == nil {
		state.LastSyncHashes = map[string]string{}
	}
	if state.LastSaveSyncHashes == nil {
		state.LastSaveSyncHashes = map[string]string{}
	}
	if state.LastWorkspaceHashes == nil {
		state.LastWorkspaceHashes = map[string]string{}
	}
	return state
}

// persistCredentials keeps a durable copy of the device credential in the agent
// state.
//
// The unit and the token file it names were the only copies. When a unit was
// lost (the installer once deleted the unit after a successful install) or a
// token file was never provisioned, the credential was gone: systemd could not
// start the agent after a reboot, and the root updater could not rebuild the
// unit because it had no device id or token. StateDirectory is the one path the
// daemon and the updater can both reach, so the copy lives there.
func persistCredentials(state *agentState, deviceID, deviceToken string) {
	if state == nil || deviceID == "" || deviceToken == "" {
		return
	}
	if state.DeviceID == deviceID && state.DeviceToken == deviceToken {
		return
	}
	state.DeviceID = deviceID
	state.DeviceToken = deviceToken
	saveAgentState(state)
}

func pruneSyncHashes(st *agentState, keep map[string]bool) {
	for path := range st.LastSyncHashes {
		if !keep[path] {
			delete(st.LastSyncHashes, path)
		}
	}
}

func saveAgentState(st *agentState) {
	path := stateFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		log.Printf("failed to create state dir: %v", err)
		return
	}
	payload, err := json.Marshal(st)
	if err != nil {
		log.Printf("failed to marshal agent state: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		log.Printf("failed to write state file: %v", err)
		os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("failed to rename state file: %v", err)
		os.Remove(tmp)
	}
}

func newCommandID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "dreq-" + hex.EncodeToString(b)
}

type dockerRequest struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Target  string `json:"target"`
	Payload string `json:"payload,omitempty"`
}

type dockerResult struct {
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

func processDockerRequests(serverURL, deviceID, deviceToken string) error {
	status, payload, err := getJSON(serverURL+"/api/devices/"+deviceID+"/docker/pending", deviceToken)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("command poll returned %d", status)
	}

	var requests []dockerRequest
	json.Unmarshal(payload, &requests)

	if len(requests) == 0 {
		return nil
	}

	for _, req := range requests {
		result := executeDockerRequest(req)

		postJSON(
			serverURL+"/api/devices/"+deviceID+"/docker/result",
			deviceToken,
			map[string]string{
				"device_token": deviceToken,
				"request_id":   req.ID,
				"status":       result.Status,
				"message":      result.Message,
			},
		)
	}
	return nil
}

const (
	// Docker management gets its own cadence instead of riding the telemetry
	// cycle. It used to be polled once per telemetry interval (10s by default),
	// so a click in the dashboard could wait a full interval, and longer when a
	// slow inventory step ran before it. The pending endpoint is in-memory on
	// the server, so two seconds is cheap.
	dockerRequestPollInterval = 2 * time.Second
	dockerRequestMaxBackoff   = 30 * time.Second
)

// runDockerRequestPoller drains the server's Docker request queue on a short,
// independent loop. Docker execution checks availability per request, so a
// device without Docker still answers each queued command with a reason
// instead of leaving the dashboard waiting for a result that never comes.
func runDockerRequestPoller(ctx context.Context, serverURL, deviceID, deviceToken string) {
	wait := dockerRequestPollInterval
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		if err := processDockerRequests(serverURL, deviceID, deviceToken); err != nil {
			// The main loop already reports connection failures at its own
			// cadence; here one line per outage is enough to explain the
			// Docker screen's delay without flooding the journal.
			if failures == 0 {
				log.Printf("docker request polling failed: %v", err)
			}
			failures++
			if failures > 5 {
				failures = 5
			}
			wait = dockerRequestPollInterval * time.Duration(1<<uint(failures-1))
			if wait > dockerRequestMaxBackoff {
				wait = dockerRequestMaxBackoff
			}
			continue
		}

		if failures > 0 {
			log.Printf("docker request polling recovered")
			failures = 0
		}
		wait = dockerRequestPollInterval
	}
}

func dockerRequestAllowed(policy localPolicy, reqType string) bool {
	switch reqType {
	case "list", "inspect", "stats", "logs", "image_list", "image_inspect":
		return policy.AllowDockerRead
	case "image_pull", "image_remove":
		return policy.AllowDockerImages
	case "start", "stop", "restart", "kill", "remove", "pause", "unpause":
		return policy.AllowDockerLifecycle
	case "exec":
		return policy.AllowDockerExec
	case "prune_system", "prune_image", "prune_container", "prune_network":
		return policy.AllowDockerPrune
	case "compose_read", "compose_write", "compose_up", "compose_down", "compose_ps", "compose_logs":
		return policy.AllowDockerCompose
	default:
		return false
	}
}

// remoteAccessAllowed reports whether the device has opted in to interactive
// remote access. It is fail-closed: the zero value of the policy denies it.
func remoteAccessAllowed(policy localPolicy) bool {
	return policy.AllowRemoteAccess
}

func executeDockerRequest(req dockerRequest) dockerResult {
	policy := loadLocalPolicy()
	if !dockerRequestAllowed(policy, req.Type) {
		return dockerResult{"failed", "command disabled by local policy"}
	}
	if !collectors.DockerIsAvailable() {
		return dockerResult{"failed", "docker not available"}
	}

	switch req.Type {
	case "list":
		containers, err := collectors.DockerListContainers(true)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		data, err := json.Marshal(containers)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", string(data)}

	case "inspect":
		detail, err := collectors.DockerContainerInspect(req.Target)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		data, err := json.Marshal(detail)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", string(data)}

	case "stats":
		stats, err := collectors.DockerContainerStats(req.Target)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		data, err := json.Marshal(stats)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", string(data)}

	case "logs":
		tail := 200
		if req.Payload != "" {
			if n, err := strconv.Atoi(req.Payload); err == nil && n > 0 {
				tail = n
			}
		}
		tail = clampDockerLogTail(tail)
		logs, err := collectors.DockerContainerLogs(req.Target, tail)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", logs}

	case "start", "stop", "restart", "kill", "pause", "unpause":
		err := collectors.DockerContainerAction(req.Target, req.Type)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", ""}

	case "remove":
		err := collectors.DockerContainerRemove(req.Target, true)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", ""}

	case "exec":
		var cmd []string
		if err := json.Unmarshal([]byte(req.Payload), &cmd); err != nil {
			return dockerResult{"failed", "invalid exec command"}
		}
		execID, err := collectors.DockerExecCreate(req.Target, cmd)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		output, err := collectors.DockerExecStart(execID, syncwinContract.DockerExecTimeout())
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", output}

	case "compose_read":
		files, err := collectors.DockerComposeFiles()
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		// Marshal an empty list, never null: a device with no compose files and
		// an unreadable reply must not look the same to the dashboard.
		if files == nil {
			files = []collectors.DockerComposeFile{}
		}
		data, err := json.Marshal(files)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", string(data)}

	case "compose_write":
		err := collectors.DockerComposeWrite(req.Target, req.Payload)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", ""}

	case "compose_up":
		output, err := collectors.DockerComposeUp(req.Target)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", output}

	case "compose_down":
		output, err := collectors.DockerComposeDown(req.Target)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", output}

	case "compose_ps":
		output, err := collectors.DockerComposePs(req.Target)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", output}

	case "compose_logs":
		output, err := collectors.DockerComposeLogs(req.Target)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", output}

	case "image_list":
		images, err := collectors.DockerImages()
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		if images == nil {
			images = []collectors.DockerImage{}
		}
		data, err := json.Marshal(images)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", string(data)}

	case "image_inspect":
		detail, err := collectors.DockerImageInspect(req.Target)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", detail}

	case "image_pull":
		output, err := collectors.DockerImagePull(req.Target, syncwinContract.DockerPullTimeout())
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", output}

	case "image_remove":
		force := req.Payload == "force"
		output, err := collectors.DockerImageRemove(req.Target, force)
		if err != nil {
			return dockerResult{"failed", err.Error()}
		}
		return dockerResult{"completed", output}

	case "prune_system", "prune_image", "prune_container", "prune_network":
		switch req.Type {
		case "prune_system":
			output, err := collectors.DockerSystemPrune()
			if err != nil {
				return dockerResult{"failed", err.Error()}
			}
			return dockerResult{"completed", output}
		case "prune_image":
			output, err := collectors.DockerImagePrune()
			if err != nil {
				return dockerResult{"failed", err.Error()}
			}
			return dockerResult{"completed", output}
		case "prune_container":
			output, err := collectors.DockerContainerPrune()
			if err != nil {
				return dockerResult{"failed", err.Error()}
			}
			return dockerResult{"completed", output}
		case "prune_network":
			output, err := collectors.DockerNetworkPrune()
			if err != nil {
				return dockerResult{"failed", err.Error()}
			}
			return dockerResult{"completed", output}
		}
	}

	return dockerResult{"failed", "unknown request type"}
}

type telemetryStats struct {
	CPUUsagePercent    float64        `json:"cpu_usage_percent"`
	MemoryUsedBytes    uint64         `json:"memory_used_bytes"`
	MemoryTotalBytes   uint64         `json:"memory_total_bytes"`
	CPUTemperature     float64        `json:"cpu_temperature"`
	CPUClockMHz        float64        `json:"cpu_clock_mhz,omitempty"`
	CoreVoltageV       float64        `json:"core_voltage_v,omitempty"`
	GPUTemperature     float64        `json:"gpu_temperature_celsius,omitempty"`
	PowerWatts         float64        `json:"power_watts"`
	BatteryPercent     float64        `json:"battery_percent,omitempty"`
	BatteryStatus      string         `json:"battery_status,omitempty"`
	AgentCPUUsage      float64        `json:"agent_cpu_usage"`
	AgentMemoryBytes   uint64         `json:"agent_memory_bytes,omitempty"`
	AgentVersion       string         `json:"agent_version"`
	AgentUpdateStatus  string         `json:"agent_update_status,omitempty"`
	AgentUpdateTarget  string         `json:"agent_update_target,omitempty"`
	AgentUpdateError   string         `json:"agent_update_error,omitempty"`
	AgentUpdateAt      string         `json:"agent_update_at,omitempty"`
	OperatingSystem    string         `json:"operating_system"`
	Architecture       string         `json:"architecture"`
	CPUModel           string         `json:"cpu_model,omitempty"`
	KernelVersion      string         `json:"kernel_version"`
	DesktopEnvironment string         `json:"desktop_environment"`
	Locale             string         `json:"locale"`
	Timezone           string         `json:"timezone,omitempty"`
	BootTime           string         `json:"boot_time"`
	UptimeSeconds      int64          `json:"uptime_seconds"`
	LoadAverage        string         `json:"load_average,omitempty"`
	NetworkIFaces      []networkIface `json:"network_ifaces,omitempty"`
	NetRxRate          float64        `json:"net_rx_rate,omitempty"`
	NetTxRate          float64        `json:"net_tx_rate,omitempty"`
	// NetworkHealth is the packet-level health of the stack: TCP
	// retransmissions, the socket state breakdown, conntrack usage. It is
	// counters only, all readable from /proc without any privilege.
	NetworkHealth      *networkHealth             `json:"network_health,omitempty"`
	DiskReadBytes      uint64                     `json:"disk_read_bytes,omitempty"`
	DiskWriteBytes     uint64                     `json:"disk_write_bytes,omitempty"`
	DiskReadRate       float64                    `json:"disk_read_rate,omitempty"`
	DiskWriteRate      float64                    `json:"disk_write_rate,omitempty"`
	DiskPartitions     []diskPartition            `json:"disk_partitions,omitempty"`
	DiskDevices        []diskDevice               `json:"disk_devices,omitempty"`
	SwapUsedBytes      uint64                     `json:"swap_used_bytes,omitempty"`
	SwapTotalBytes     uint64                     `json:"swap_total_bytes,omitempty"`
	MemoryBuffersBytes uint64                     `json:"memory_buffers_bytes,omitempty"`
	MemoryCachedBytes  uint64                     `json:"memory_cached_bytes,omitempty"`
	CPUCoreUsage       []float64                  `json:"cpu_core_usage,omitempty"`
	TopCPUProcesses    []processInfo              `json:"top_cpu_processes,omitempty"`
	TopMemProcesses    []processInfo              `json:"top_mem_processes,omitempty"`
	Processes          []collectors.ProcessRow    `json:"processes,omitempty"`
	ProcessStats       *collectors.ProcessStats   `json:"process_stats,omitempty"`
	ProcessHistory     *collectors.ProcessHistory `json:"process_history,omitempty"`
	ProcessesCollected bool                       `json:"processes_collected"`
	ProcessIOAvailable bool                       `json:"process_io_available"`
	StoppedProcesses   []processInfo              `json:"stopped_processes,omitempty"`
	ZombieProcesses    []processInfo              `json:"zombie_processes,omitempty"`
	ProcessSummary     *processSummary            `json:"process_summary,omitempty"`

	DockerAvailable  bool              `json:"docker_available"`
	DockerContainers []dockerContainer `json:"docker_containers,omitempty"`
	// True only on the cycles that actually listed containers. Without it the
	// server cannot tell "not sampled this time" from "Docker has no containers"
	// and either keeps stale rows or deletes the list every cycle.
	DockerContainersSampled bool        `json:"docker_containers_sampled,omitempty"`
	DockerInfo              *dockerInfo `json:"docker_info,omitempty"`
	LynisAvailable          bool        `json:"lynis_available"`
	LynisInstallCmd         string      `json:"lynis_install_cmd,omitempty"`
	Logs                    []deviceLog `json:"logs,omitempty"`
	// LogsStatus explains a device with no logs. Without it an unreadable
	// journal and a device that genuinely has nothing to report look identical
	// on the dashboard, which is exactly the bug this field exists to prevent.
	LogsStatus          string `json:"logs_status,omitempty"`
	HardwareFingerprint string `json:"hardware_fingerprint,omitempty"`
	CollectedAt         string `json:"collected_at,omitempty"`
}

type diskPartition struct {
	Mount         string  `json:"mount"`
	Device        string  `json:"device"`
	FSType        string  `json:"fstype,omitempty"`
	Options       string  `json:"options,omitempty"`
	ReadOnly      bool    `json:"read_only,omitempty"`
	TotalBytes    uint64  `json:"total_bytes"`
	UsedBytes     uint64  `json:"used_bytes"`
	FreeBytes     uint64  `json:"free_bytes"`
	AvailBytes    uint64  `json:"avail_bytes,omitempty"`
	ReservedBytes uint64  `json:"reserved_bytes,omitempty"`
	UsedPercent   float64 `json:"used_percent"`
	InodesTotal   uint64  `json:"inodes_total,omitempty"`
	InodesUsed    uint64  `json:"inodes_used,omitempty"`
	InodesFree    uint64  `json:"inodes_free,omitempty"`
	InodesUsedPct float64 `json:"inodes_used_percent,omitempty"`
}

// diskDevice mirrors collectors.DiskDevice on the wire.
type diskDevice struct {
	Name         string                  `json:"name"`
	Model        string                  `json:"model,omitempty"`
	Serial       string                  `json:"serial,omitempty"`
	SizeBytes    uint64                  `json:"size_bytes"`
	Rotational   bool                    `json:"rotational"`
	Removable    bool                    `json:"removable,omitempty"`
	TemperatureC float64                 `json:"temperature_c,omitempty"`
	ReadBytes    uint64                  `json:"read_bytes,omitempty"`
	WriteBytes   uint64                  `json:"write_bytes,omitempty"`
	ReadRate     float64                 `json:"read_rate,omitempty"`
	WriteRate    float64                 `json:"write_rate,omitempty"`
	IOPS         float64                 `json:"iops,omitempty"`
	AwaitMs      float64                 `json:"await_ms,omitempty"`
	UtilPercent  float64                 `json:"util_percent,omitempty"`
	SMART        *collectors.SmartHealth `json:"smart,omitempty"`
}

type processInfo struct {
	PID            int     `json:"pid"`
	PPID           int     `json:"ppid,omitempty"`
	Name           string  `json:"name"`
	User           string  `json:"user,omitempty"`
	State          string  `json:"state,omitempty"`
	CPUPercent     float64 `json:"cpu_percent"`
	MemRSSBytes    uint64  `json:"mem_rss_bytes"`
	MemVirtBytes   uint64  `json:"mem_virt_bytes,omitempty"`
	Threads        int     `json:"threads,omitempty"`
	ElapsedSeconds int64   `json:"elapsed_seconds,omitempty"`
	Command        string  `json:"command,omitempty"`
}

type processSummary struct {
	Total     int `json:"total"`
	Running   int `json:"running"`
	Sleeping  int `json:"sleeping"`
	DiskSleep int `json:"disk_sleep"`
	Blocked   int `json:"blocked"`
	Idle      int `json:"idle"`
	Stopped   int `json:"stopped"`
	Zombie    int `json:"zombie"`
	Other     int `json:"other"`
	Threads   int `json:"threads"`
}

type deviceLog struct {
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Source    string `json:"source"`
	Message   string `json:"message"`
}

// toDeviceLogs converts collector log entries into the telemetry payload shape.
func toDeviceLogs(logs []collectors.DeviceLog) []deviceLog {
	if len(logs) == 0 {
		return nil
	}
	out := make([]deviceLog, 0, len(logs))
	for _, l := range logs {
		out = append(out, deviceLog{
			Timestamp: l.Timestamp,
			Level:     l.Level,
			Source:    l.Source,
			Message:   l.Message,
		})
	}
	return out
}

type networkIface struct {
	Name      string   `json:"name"`
	MAC       string   `json:"mac,omitempty"`
	MTU       int      `json:"mtu,omitempty"`
	OperState string   `json:"oper_state,omitempty"`
	SpeedMbps int      `json:"speed_mbps,omitempty"`
	Addresses []string `json:"addresses,omitempty"`
	RXBytes   uint64   `json:"rx_bytes"`
	TXBytes   uint64   `json:"tx_bytes"`
	RXRate    float64  `json:"rx_rate"`
	TXRate    float64  `json:"tx_rate"`
	RXPackets uint64   `json:"rx_packets"`
	TXPackets uint64   `json:"tx_packets"`
	RXErrors  uint64   `json:"rx_errors"`
	TXErrors  uint64   `json:"tx_errors"`
	RXDropped uint64   `json:"rx_dropped"`
	TXDropped uint64   `json:"tx_dropped"`
	Kind      string   `json:"kind,omitempty"`
	Counted   bool     `json:"counted"`
	Driver    string   `json:"driver,omitempty"`
	Duplex    string   `json:"duplex,omitempty"`

	CarrierChanges uint64 `json:"carrier_changes,omitempty"`
	RXFIFOErrors   uint64 `json:"rx_fifo_errors,omitempty"`
	TXFIFOErrors   uint64 `json:"tx_fifo_errors,omitempty"`
	RXCollisions   uint64 `json:"rx_collisions,omitempty"`
	TXCarrierErrs  uint64 `json:"tx_carrier_errors,omitempty"`
	Multicast      uint64 `json:"multicast,omitempty"`
}

// networkHealth mirrors the collector's health block. The dashboard shows
// these numbers as they are, so the shape has to survive the trip through
// the telemetry payload unchanged.
type networkHealth struct {
	TCP         collectors.TCPStats        `json:"tcp"`
	UDP         collectors.UDPStats        `json:"udp"`
	Sockets     collectors.SocketCounts    `json:"sockets"`
	Conntrack   *collectors.ConntrackState `json:"conntrack,omitempty"`
	CollectedAt string                     `json:"collected_at,omitempty"`
}

type dockerContainer struct {
	ID     string                   `json:"id"`
	Names  []string                 `json:"names,omitempty"`
	Name   string                   `json:"name"`
	Image  string                   `json:"image"`
	State  string                   `json:"state"`
	Status string                   `json:"status,omitempty"`
	Ports  []collectors.DockerPort  `json:"ports,omitempty"`
	Mounts []collectors.DockerMount `json:"mounts,omitempty"`
}

type dockerInfo struct {
	Version string `json:"version"`
	Total   int    `json:"total"`
	Running int    `json:"running"`
	Stopped int    `json:"stopped"`
	Paused  int    `json:"paused"`
	Images  int    `json:"images"`
	Driver  string `json:"driver"`
	NCPU    int    `json:"ncpu"`
}

type reconnectRequest struct {
	Fingerprint string `json:"fingerprint"`
	Hostname    string `json:"hostname"`
}

type reconnectResponse struct {
	DeviceID    string `json:"device_id"`
	DeviceToken string `json:"device_token"`
	Reconnected bool   `json:"reconnected"`
}

// tryReconnect attempts to recover device credentials from the server
// using the hardware fingerprint. Returns the device ID, token, and
// whether reconnection was successful.
func tryReconnect(serverURL, fingerprint string) (string, string, bool) {
	hostname, _ := os.Hostname()
	req := reconnectRequest{Fingerprint: fingerprint, Hostname: hostname}
	respBody, err := postJSONWithResponse(serverURL+"/api/agent/reconnect", "", req)
	if err != nil {
		log.Printf("reconnect failed: %v", err)
		return "", "", false
	}
	var resp reconnectResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		log.Printf("reconnect decode failed: %v", err)
		return "", "", false
	}
	return resp.DeviceID, resp.DeviceToken, resp.Reconnected
}

func cmdDaemon(args []string) {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	serverURL := fs.String("server", "http://localhost:8080", "server URL")
	deviceID := fs.String("device-id", "", "device ID")
	deviceToken := fs.String("device-token", "", "device token")
	deviceTokenFile := fs.String("device-token-file", "", "path to file containing the device token")
	interval := fs.Duration("interval", time.Duration(syncwinContract.Telemetry.IntervalSecondsDefault)*time.Second, "telemetry interval")
	preferenceInterval := fs.Duration("preference-interval", time.Duration(syncwinContract.PreferencesSync.IntervalSecondsDefault)*time.Second, "preference sync interval")
	appsInterval := fs.Duration("apps-interval", time.Duration(syncwinContract.AppsInventory.RefreshIntervalSeconds)*time.Second, "application inventory interval")
	systemInterval := fs.Duration("system-interval", time.Duration(syncwinContract.SystemInventory.RefreshIntervalSeconds)*time.Second, "systemd unit and listening port inventory interval")
	savesInterval := fs.Duration("saves-interval", time.Duration(syncwinContract.PreferencesSync.IntervalSecondsDefault)*time.Second, "save game sync interval")
	workspaceInterval := fs.Duration("workspace-interval", time.Duration(syncwinContract.PreferencesSync.IntervalSecondsDefault)*time.Second, "workspace config sync interval")
	if err := fs.Parse(args); err != nil {
		log.Fatal(err)
	}
	if *preferenceInterval <= 0 {
		*preferenceInterval = time.Duration(syncwinContract.PreferencesSync.IntervalSecondsDefault) * time.Second
	}
	if *appsInterval <= 0 {
		*appsInterval = time.Duration(syncwinContract.AppsInventory.RefreshIntervalSeconds) * time.Second
	}
	if *systemInterval <= 0 {
		*systemInterval = time.Duration(syncwinContract.SystemInventory.RefreshIntervalSeconds) * time.Second
	}
	if *savesInterval <= 0 {
		*savesInterval = time.Duration(syncwinContract.PreferencesSync.IntervalSecondsDefault) * time.Second
	}
	if *workspaceInterval <= 0 {
		*workspaceInterval = time.Duration(syncwinContract.PreferencesSync.IntervalSecondsDefault) * time.Second
	}

	state := loadAgentState()

	// The installer writes the token to a 0640 file and the unit points at it,
	// so the credential never sits in a world-readable unit.
	*deviceToken = resolveDeviceToken(*deviceToken, *deviceTokenFile)

	// If credentials not provided via flags, load from state file.
	if strings.TrimSpace(*deviceID) == "" {
		*deviceID = state.DeviceID
	}
	if strings.TrimSpace(*deviceToken) == "" {
		*deviceToken = state.DeviceToken
	}

	// Collect hardware fingerprint for device identification.
	hwID := collectors.CollectHardwareID()

	// Try reconnect if we have a fingerprint but no valid credentials.
	if hwID.Fingerprint != "" && (*deviceID == "" || *deviceToken == "") {
		if recoveredID, recoveredToken, ok := tryReconnect(*serverURL, hwID.Fingerprint); ok {
			log.Printf("reconnected to existing device id=%s", recoveredID)
			*deviceID = recoveredID
			*deviceToken = recoveredToken
			state.DeviceID = recoveredID
			state.DeviceToken = recoveredToken
			state.HardwareFingerprint = hwID.Fingerprint
			saveAgentState(state)
		}
	}

	if strings.TrimSpace(*deviceID) == "" || strings.TrimSpace(*deviceToken) == "" {
		log.Fatal("device-id and device-token are required (or use reconnect via fingerprint)")
	}

	// The unit or the token file it names is the usual credential source. Keep
	// a copy in the state file so a lost unit or token file can be repaired by
	// the root updater instead of leaving the device dark until a reinstall.
	persistCredentials(state, strings.TrimSpace(*deviceID), strings.TrimSpace(*deviceToken))

	// Save fingerprint as metadata only; it is not a recovery credential.
	if state.HardwareFingerprint == "" && hwID.Fingerprint != "" {
		state.HardwareFingerprint = hwID.Fingerprint
		saveAgentState(state)
	}

	// Interactive remote access runs on its own outbound connection so a slow
	// or busy tunnel never delays telemetry or command polling.
	tunnelCtx, tunnelCancel := context.WithCancel(context.Background())
	defer tunnelCancel()
	go runRemoteTunnel(tunnelCtx, *serverURL, *deviceID, *deviceToken)

	// Docker management has its own poller for the same reason: a busy
	// telemetry cycle must not delay a container action by a full interval.
	dockerCtx, dockerCancel := context.WithCancel(context.Background())
	defer dockerCancel()
	go runDockerRequestPoller(dockerCtx, *serverURL, *deviceID, *deviceToken)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	// previous carries every counter needed to turn cumulative kernel counters
	// into rates and percentages on the next cycle.
	var previous hardwareSample
	consecutiveFailures := 0
	// Logs are heavier to collect (journalctl), so sample them less often
	// than hardware telemetry: roughly every 60s at the default 10s interval.
	const logCollectCycles = 6
	// Start at the limit so the first cycle also emits the one routine line we
	// keep (the telemetry summary) instead of staying silent for a minute.
	logCycle := logCollectCycles
	// Version check cadence: ~5 minutes at the default 10s interval. Cheap
	// (one small GET) and independent of the unit the updater runs from, which
	// is the point: a device whose update timer was never installed still
	// upgrades itself from here.
	const updateCheckCycles = 30
	updateCycle := 0
	// A unit repair is requested at most once per hour. Without this an agent
	// that cannot read the journal would ask on every check, and each request
	// restarts the service.
	const unitRepairInterval = time.Hour
	lastUnitRepair := time.Time{}
	lastStateJSON := ""
	lastPreferenceAttempt := time.Time{}
	lastAppInventoryAttempt := time.Time{}
	lastPendingUpdatesAttempt := time.Time{}
	lastSystemInventoryAttempt := time.Time{}
	processSampler := collectors.NewProcessHistorySampler()
	lastSaveAttempt := time.Time{}
	lastWorkspaceAttempt := time.Time{}
	lastRemoteSignature := ""

	for {
		now := time.Now()
		hadError := false

		// Remote access is opt-in on the device, and `set ssh on` rewrites the
		// policy from a separate process. Without this, the dashboard would wait
		// up to five minutes for the next system inventory before it saw the
		// change and would keep claiming the device needs local authorization.
		// Re-report as soon as the policy signature changes.
		remotePolicy := loadLocalPolicy()
		if signature := fmt.Sprintf("%t|%s", remoteAccessAllowed(remotePolicy), remotePolicy.SSHUser); signature != lastRemoteSignature {
			lastRemoteSignature = signature
			lastSystemInventoryAttempt = time.Time{}
		}

		if lastPreferenceAttempt.IsZero() || now.Sub(lastPreferenceAttempt) >= *preferenceInterval {
			lastPreferenceAttempt = now
			if err := syncPreferences(*serverURL, *deviceID, *deviceToken, state); err != nil {
				log.Printf("preference sync failed: %v", err)
				hadError = true
			}
		}

		if lastAppInventoryAttempt.IsZero() || now.Sub(lastAppInventoryAttempt) >= *appsInterval {
			lastAppInventoryAttempt = now
			apps, err := collectors.CollectApps(syncwinContract.AppsInventory.Sources)
			if err != nil {
				log.Printf("application inventory collection failed: %v", err)
				hadError = true
			} else if err := sendAppInventory(*serverURL, *deviceID, *deviceToken, state, apps); err != nil {
				log.Printf("application inventory sync failed: %v", err)
				hadError = true
			}
		}

		updateLimits := syncwinContract.AppsInventory.PendingUpdates
		updateInterval := time.Duration(updateLimits.RefreshIntervalSeconds) * time.Second
		if updateInterval <= 0 {
			updateInterval = time.Duration(syncwinContract.AppsInventory.RefreshIntervalSeconds) * time.Second
		}
		if lastPendingUpdatesAttempt.IsZero() || now.Sub(lastPendingUpdatesAttempt) >= updateInterval {
			lastPendingUpdatesAttempt = now
			updates := collectors.CollectPendingUpdates(syncwinContract.AppsInventory.Sources,
				time.Duration(updateLimits.TimeoutSeconds)*time.Second, int(updateLimits.MaxOutputBytes))
			if err := sendPendingUpdates(*serverURL, *deviceID, *deviceToken, updates); err != nil {
				log.Printf("pending updates sync failed: %v", err)
				hadError = true
			} else if updates.Status == "error" {
				log.Printf("pending updates check failed: %s", updates.Message)
			}
		}

		includeProcessHistory := false
		if lastSystemInventoryAttempt.IsZero() || now.Sub(lastSystemInventoryAttempt) >= *systemInterval {
			lastSystemInventoryAttempt = now
			includeProcessHistory = true
			if err := syncSystemInventory(*serverURL, *deviceID, *deviceToken, state); err != nil {
				log.Printf("system inventory sync failed: %v", err)
				hadError = true
			}
		}

		if lastSaveAttempt.IsZero() || now.Sub(lastSaveAttempt) >= *savesInterval {
			lastSaveAttempt = now
			if err := syncSaves(*serverURL, *deviceID, *deviceToken, state); err != nil {
				log.Printf("save sync failed: %v", err)
				hadError = true
			}
		}

		if lastWorkspaceAttempt.IsZero() || now.Sub(lastWorkspaceAttempt) >= *workspaceInterval {
			lastWorkspaceAttempt = now
			if err := syncWorkspaceConfigs(*serverURL, *deviceID, *deviceToken, state); err != nil {
				log.Printf("workspace sync failed: %v", err)
				hadError = true
			}
		}

		if err := processCommands(*serverURL, *deviceID, *deviceToken); err != nil {
			if errors.Is(err, errAgentRestartRequested) {
				log.Printf("agent restart requested; exiting for systemd restart")
				return
			}
			log.Printf("command processing failed: %v", err)
			hadError = true
		}
		logCycle++
		sampleSlow := logCycle >= logCollectCycles
		if sampleSlow {
			logCycle = 0
		}
		stats, sample, err := collectHardwareStats(&previous, now, sampleSlow, processSampler)
		previous = sample
		if err == nil && includeProcessHistory && processSampler != nil {
			if ph := processSampler.Drain(); ph != nil {
				stats.ProcessHistory = ph
			}
		}
		if err == nil {
			if sampleSlow {
				// A journal read failure is not fatal: telemetry continues with
				// no lines. The reason travels back to the server so the Logs
				// screen can say why it is empty instead of looking broken.
				journal, jerr := collectors.CollectDeviceLogs()
				if jerr != nil {
					log.Printf("device log collection failed: %v", jerr)
					stats.LogsStatus = jerr.Error()
				} else {
					stats.Logs = toDeviceLogs(journal)
					stats.LogsStatus = ""
				}
			}
			err = sendTelemetry(*serverURL, *deviceID, *deviceToken, stats)
		}
		if err != nil {
			log.Printf("telemetry failed: %v", err)
			hadError = true
		} else if logCycle == 0 {
			// Once a minute, not every ten seconds. The agent's own journal is
			// shipped back to the server's device Logs screen, so a per-cycle
			// line turned that screen into a wall of "telemetry sent" rows.
			log.Printf("telemetry sent cpu=%.1f%% memory=%d/%d power=%.1fW agent=%.1f%% os=%q", stats.CPUUsagePercent, stats.MemoryUsedBytes, stats.MemoryTotalBytes, stats.PowerWatts, stats.AgentCPUUsage, stats.OperatingSystem)
		}
		if err == nil {
			if configured, settingsErr := fetchCollectionInterval(*serverURL, *deviceID, *deviceToken); settingsErr != nil {
				log.Printf("device settings refresh failed: %v", settingsErr)
			} else {
				*interval = configured
			}
		}
		// Drive our own upgrade. The daemon cannot replace its binary or unit,
		// so it signals the root updater instead of waiting for a timer that an
		// older install may never have created.
		if err == nil {
			updateCycle++
			if updateCycle >= updateCheckCycles {
				updateCycle = 0
				requestUpdateForCurrentVersion(*serverURL)
			}
			// A journal we cannot read is a unit problem, not a binary one. Ask
			// the root updater to reconcile the unit, at most hourly: the repair
			// restarts the service, so requesting it every cycle would loop.
			if journalAccessDenied(stats.LogsStatus) &&
				(lastUnitRepair.IsZero() || time.Since(lastUnitRepair) > unitRepairInterval) {
				lastUnitRepair = time.Now()
				requestUnitRepair(stats.LogsStatus)
			}
		}
		if serialized, err := json.Marshal(state); err == nil && string(serialized) != lastStateJSON {
			saveAgentState(state)
			lastStateJSON = string(serialized)
		}

		wait := *interval
		if hadError {
			consecutiveFailures++
			if backoff := wait << uint(min(consecutiveFailures-1, 6)); backoff < maxBackoff {
				wait = backoff
			} else {
				wait = maxBackoff
			}
			jitter := time.Duration(rand.Int63n(int64(wait.Seconds()*syncwinContract.Resilience.JitterFraction*float64(time.Second)) + 1))
			wait += jitter
			log.Printf("cycle had failures (%d consecutive), next attempt in %s", consecutiveFailures, wait)
		} else if consecutiveFailures > 0 {
			consecutiveFailures = 0
			log.Printf("connection recovered")
		}
		select {
		case <-stop:
			log.Printf("shutdown signal received, stopping daemon")
			return
		case <-time.After(wait):
		}
	}
}

func getJSON(url, token string) (int, []byte, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

func fetchCollectionInterval(serverURL, deviceID, deviceToken string) (time.Duration, error) {
	status, body, err := getJSON(serverURL+"/api/devices/"+deviceID+"/settings", deviceToken)
	if err != nil {
		return 0, err
	}
	if status >= http.StatusBadRequest {
		return 0, fmt.Errorf("settings request returned %d: %s", status, strings.TrimSpace(string(body)))
	}
	var settings struct {
		CollectionIntervalSeconds int `json:"collection_interval_seconds"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		return 0, fmt.Errorf("decode device settings: %w", err)
	}
	allowed := syncwinContract.Telemetry.IntervalSecondsAllowed
	for _, seconds := range allowed {
		if settings.CollectionIntervalSeconds == seconds {
			return time.Duration(seconds) * time.Second, nil
		}
	}
	// An agent built before a cadence was added cannot honor it. Falling back to
	// the closest slower interval keeps the device reporting instead of failing
	// the settings refresh on every cycle; the next agent update picks it up.
	best := 0
	for _, seconds := range allowed {
		if seconds > settings.CollectionIntervalSeconds && (best == 0 || seconds < best) {
			best = seconds
		}
	}
	if best == 0 && len(allowed) > 0 {
		best = allowed[len(allowed)-1]
	}
	if best > 0 {
		return time.Duration(best) * time.Second, nil
	}
	return 0, fmt.Errorf("server returned unsupported collection interval %d seconds", settings.CollectionIntervalSeconds)
}

func postJSON(url, token string, data any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("POST %s returned %d: %s", url, resp.StatusCode, string(respBody))
	}
	return nil
}

func postJSONWithResponse(url, token string, data any) ([]byte, error) {
	body, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("POST %s returned %d: %s", url, resp.StatusCode, string(respBody))
	}
	return respBody, err
}

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: agent <command> [args...]")
	}
	switch os.Args[1] {
	case "daemon":
		cmdDaemon(os.Args[2:])
	case "update":
		if err := cmdUpdate(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "set":
		if err := cmdSet(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "helper":
		if err := cmdHelper(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "--version", "version":
		fmt.Println(agentVersion)
	case "fingerprint":
		// Printed for the installer and for support: the fingerprint is stable
		// hardware metadata, never an authenticator.
		fmt.Println(collectors.CollectHardwareID().Fingerprint)
	default:
		log.Fatalf("unknown command: %s", os.Args[1])
	}
}

// processCommands polls the server for pending commands and executes them.
func processCommands(serverURL, deviceID, deviceToken string) error {
	status, payload, err := getJSON(serverURL+"/api/devices/"+deviceID+"/commands", deviceToken)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("command poll returned %d", status)
	}

	var commands []agentCommand
	if err := json.Unmarshal(payload, &commands); err != nil {
		return fmt.Errorf("unmarshal commands: %w", err)
	}

	for _, cmd := range commands {
		result := executeCommand(cmd, serverURL, deviceID, deviceToken)
		resultURL := serverURL + "/api/devices/" + deviceID + "/commands/" + cmd.ID
		if err := postJSON(resultURL, deviceToken, map[string]string{
			"device_token": deviceToken,
			"status":       result.Status,
			"message":      result.Message,
		}); err != nil {
			return err
		}
		if cmd.Type == "restart_agent" && result.Status == "completed" {
			return errAgentRestartRequested
		}
	}
	return nil
}

type commandResult struct {
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type agentCommand struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Path    string `json:"path"`
	Name    string `json:"name"`
	Source  string `json:"source"`
	Payload string `json:"payload"`
}

func executeCommand(cmd agentCommand, serverURL, deviceID, deviceToken string) commandResult {
	policy := loadLocalPolicy()
	switch cmd.Type {
	case "exclude_file":
		if !policy.AllowExcludeFile {
			return commandResult{"failed", "command disabled by local policy"}
		}
		if err := excludeFile(cmd.Path); err != nil {
			return commandResult{"failed", err.Error()}
		}
		return commandResult{"completed", ""}
	case "restore_saves":
		if !policy.AllowRestoreSaves {
			return commandResult{"failed", "command disabled by local policy"}
		}
		extraDirs, err := fetchSaveExtraDirs(serverURL, deviceID, deviceToken)
		if err != nil {
			return commandResult{"failed", err.Error()}
		}
		prefixes := allowedRestorePrefixes(extraDirs, agentHome())
		count, err := restoreSaves(cmd.Payload, prefixes)
		if err != nil {
			return commandResult{"failed", err.Error()}
		}
		return commandResult{"completed", fmt.Sprintf("restored %d save files", count)}
	case "lynis_audit":
		if !policy.AllowLynisAudit {
			return commandResult{"failed", "command disabled by local policy"}
		}
		timeout := syncwinContract.LynisTimeout()
		if policy.CommandTimeoutSeconds > 0 {
			policyTimeout := time.Duration(policy.CommandTimeoutSeconds) * time.Second
			if policyTimeout < timeout {
				timeout = policyTimeout
			}
		}
		return executeLynisAuditWithTimeout(timeout)
	case "restart_agent":
		if !policy.AllowRestartAgent {
			return commandResult{"failed", "command disabled by local policy"}
		}
		if os.Getenv("INVOCATION_ID") == "" {
			return commandResult{"failed", "agent restart requires a systemd-managed service"}
		}
		return commandResult{"completed", "agent will restart after this command is acknowledged"}
	case "update_packages":
		if !policy.AllowPackageUpdates {
			return commandResult{"failed", "command disabled by local policy"}
		}
		if err := applyPackageUpdates(syncwinContract.CommandTimeout(policy.CommandTimeoutSeconds)); err != nil {
			return commandResult{"failed", err.Error()}
		}
		return commandResult{"completed", "package updates applied"}
	case "reboot_device":
		if !policy.AllowRebootDevice {
			return commandResult{"failed", "command disabled by local policy"}
		}
		if err := runPrivilegedInstall("shutdown", []string{"-r", "+1"}, 10*time.Second); err != nil {
			return commandResult{"failed", fmt.Sprintf("failed to schedule reboot: %v", err)}
		}
		return commandResult{"completed", "reboot scheduled in about one minute"}
	case "install_app":
		if !policy.AllowInstallApp {
			return commandResult{"failed", "command disabled by local policy"}
		}
		if err := installApp(cmd.Source, cmd.Name, syncwinContract.CommandTimeout(policy.CommandTimeoutSeconds)); err != nil {
			return commandResult{"failed", err.Error()}
		}
		return commandResult{"completed", fmt.Sprintf("installed %s package %s", cmd.Source, cmd.Name)}
	case "process_signal", "process_renice", "process_ionice":
		return executeProcessCommand(cmd.Type, cmd.Payload, policy)
	default:
		return commandResult{"failed", "unsupported command type: " + cmd.Type}
	}
}

// lynisReport represents the structured output of a Lynis security audit.
type lynisReport struct {
	HardeningIndex   int             `json:"hardening_index"`
	TotalWarnings    int             `json:"total_warnings"`
	TotalSuggestions int             `json:"total_suggestions"`
	TotalTests       int             `json:"total_tests"`
	TestsPassed      int             `json:"tests_passed"`
	LynisVersion     string          `json:"lynis_version"`
	OS               string          `json:"os"`
	Kernel           string          `json:"kernel"`
	Warnings         []lynisFinding  `json:"warnings"`
	Suggestions      []lynisFinding  `json:"suggestions"`
	Categories       []lynisCategory `json:"categories"`
	AuditDate        string          `json:"audit_date"`
}

type lynisFinding struct {
	ID          string `json:"id"`
	Category    string `json:"category"`
	Description string `json:"description"`
	Detail      string `json:"detail,omitempty"`
	Severity    string `json:"severity,omitempty"`
}

type lynisCategory struct {
	Name        string `json:"name"`
	Tests       int    `json:"tests"`
	Passed      int    `json:"passed"`
	Warnings    int    `json:"warnings"`
	Suggestions int    `json:"suggestions"`
}

// executeLynisAudit runs Lynis with the contract timeout.
func executeLynisAudit() commandResult {
	return executeLynisAuditWithTimeout(syncwinContract.LynisTimeout())
}

func executeLynisAuditWithTimeout(timeout time.Duration) commandResult {

	// Check if Lynis is installed
	lynisPath, err := exec.LookPath("lynis")
	if err != nil {
		return commandResult{
			"failed",
			"Lynis is not installed. Install it with: sudo apt install lynis (Debian/Ubuntu) or sudo pacman -S lynis (Arch)",
		}
	}

	// Create temp files for report and log
	reportFile := "/tmp/sync-win-lynis-report.dat"
	logFile := "/tmp/sync-win-lynis.log"

	// Run Lynis audit
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, lynisPath, "audit", "system", "--cronjob", "--no-colors",
		"--report-file", reportFile, "--logfile", logFile)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard

	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return commandResult{"failed", fmt.Sprintf("Lynis audit timed out after %s", timeout)}
		}
		// Lynis may return non-zero on warnings, still try to parse report
	}

	// Read the report file
	reportData, err := os.ReadFile(reportFile)
	if err != nil {
		return commandResult{"failed", fmt.Sprintf("failed to read Lynis report: %v", err)}
	}
	if len(reportData) > syncwinContract.SecurityAudit.ReportMaxBytes {
		return commandResult{"failed", "Lynis report exceeds the configured size limit"}
	}

	report := parseLynisReport(string(reportData))

	// Get Lynis version
	if out, err := exec.Command(lynisPath, "show", "version").Output(); err == nil {
		report.LynisVersion = strings.TrimSpace(string(out))
	}

	// Get OS info
	if data, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "PRETTY_NAME=") {
				report.OS = strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), "\"")
				break
			}
		}
	}

	report.Kernel = readKernelVersion()
	report.AuditDate = time.Now().UTC().Format(time.RFC3339)

	// Marshal report to JSON
	data, err := json.Marshal(report)
	if err != nil {
		return commandResult{"failed", fmt.Sprintf("failed to marshal report: %v", err)}
	}

	// Cleanup temp files
	os.Remove(reportFile)
	os.Remove(logFile)

	return commandResult{"completed", string(data)}
}

// isArchLinux detects if the system is Arch-based.
func isArchLinux() bool {
	if data, err := os.ReadFile("/etc/os-release"); err == nil {
		content := string(data)
		if strings.Contains(strings.ToLower(content), "arch") || strings.Contains(strings.ToLower(content), "manjaro") {
			return true
		}
	}
	if _, err := os.Stat("/etc/arch-release"); err == nil {
		return true
	}
	return false
}

// parseLynisReport parses the key=value report Lynis writes with --report-file.
//
// Findings are not `suggestion[ID][]=text`. Lynis emits `suggestion[]=ID|text|detail|`
// with the control ID as the first pipe-separated field, and the tests are one
// pipe-separated list under `tests_executed`/`tests_skipped`. The previous
// parser looked for bracket-embedded IDs and `tests_total[]` lines the report
// never contains, so every finding lost its ID and category and every count
// came out zero — a screen that looked complete over data that was gutted.
func parseLynisReport(raw string) lynisReport {
	report := lynisReport{}
	warnings := map[string]*lynisFinding{}
	suggestions := map[string]*lynisFinding{}
	executed := map[string]bool{}
	skipped := 0

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)

		switch key {
		case "hardening_index":
			report.HardeningIndex, _ = strconv.Atoi(val)

		case "suggestion[]":
			if f := parseLynisFinding(val, "suggestion"); f != nil {
				if _, exists := suggestions[f.ID]; !exists {
					suggestions[f.ID] = f
				}
			}

		case "warning[]":
			if f := parseLynisFinding(val, "warning"); f != nil {
				if _, exists := warnings[f.ID]; !exists {
					warnings[f.ID] = f
				}
			}

		case "tests_executed":
			for _, id := range splitLynisList(val) {
				executed[id] = true
			}

		case "tests_skipped":
			skipped = len(splitLynisList(val))
		}
	}

	for _, w := range warnings {
		report.Warnings = append(report.Warnings, *w)
	}
	for _, s := range suggestions {
		report.Suggestions = append(report.Suggestions, *s)
	}
	sortLynisFindings(report.Warnings)
	sortLynisFindings(report.Suggestions)

	report.TotalWarnings = len(report.Warnings)
	report.TotalSuggestions = len(report.Suggestions)
	report.TotalTests = len(executed) + skipped

	// A control that raised a warning or a suggestion did not pass. Counting the
	// distinct executed controls that appear in either list is honest where
	// "executed minus findings" would double count a control that raised both.
	failed := map[string]bool{}
	for id := range warnings {
		if executed[id] {
			failed[id] = true
		}
	}
	for id := range suggestions {
		if executed[id] {
			failed[id] = true
		}
	}
	report.TestsPassed = len(executed) - len(failed)
	if report.TestsPassed < 0 {
		report.TestsPassed = 0
	}

	report.Categories = buildLynisCategories(executed, warnings, suggestions)
	return report
}

// parseLynisFinding splits one `suggestion[]=ID|text|detail|` value. The ID's
// prefix is the test group (BOOT, SSH, …); the report carries no separate
// category, so it is derived from the ID, which is how Lynis names its controls.
func parseLynisFinding(val, severity string) *lynisFinding {
	parts := strings.Split(val, "|")
	if len(parts) == 0 {
		return nil
	}
	id := strings.TrimSpace(parts[0])
	if id == "" {
		return nil
	}
	f := &lynisFinding{ID: id, Category: testGroup(id), Severity: severity}
	if len(parts) > 1 {
		f.Description = strings.TrimSpace(parts[1])
	}
	var detail []string
	for _, p := range parts[2:] {
		if p = strings.TrimSpace(p); p != "" && p != "-" {
			detail = append(detail, p)
		}
	}
	f.Detail = strings.Join(detail, " · ")
	return f
}

// splitLynisList splits a pipe-separated list, dropping the empty fields the
// report's trailing separator produces.
func splitLynisList(val string) []string {
	var out []string
	for _, id := range strings.Split(val, "|") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// testGroup returns the prefix of a Lynis control ID: "BOOT-5264" -> "BOOT".
func testGroup(id string) string {
	if i := strings.Index(id, "-"); i > 0 {
		return id[:i]
	}
	return id
}

func sortLynisFindings(f []lynisFinding) {
	sort.Slice(f, func(i, j int) bool { return f[i].ID < f[j].ID })
}

// buildLynisCategories groups the executed controls by their ID prefix and
// attributes each finding to its group. Passed is the remainder, clamped at
// zero because a group can raise more findings than it has controls when one
// control raises both a warning and a suggestion.
func buildLynisCategories(executed map[string]bool, warnings, suggestions map[string]*lynisFinding) []lynisCategory {
	cats := map[string]*lynisCategory{}
	get := func(name string) *lynisCategory {
		if name == "" {
			return nil
		}
		c, ok := cats[name]
		if !ok {
			c = &lynisCategory{Name: name}
			cats[name] = c
		}
		return c
	}
	for id := range executed {
		if c := get(testGroup(id)); c != nil {
			c.Tests++
		}
	}
	for id := range warnings {
		if c := get(testGroup(id)); c != nil {
			c.Warnings++
		}
	}
	for id := range suggestions {
		if c := get(testGroup(id)); c != nil {
			c.Suggestions++
		}
	}
	out := make([]lynisCategory, 0, len(cats))
	for _, c := range cats {
		c.Passed = c.Tests - c.Warnings - c.Suggestions
		if c.Passed < 0 {
			c.Passed = 0
		}
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// hardwareSample is the counter snapshot carried from one telemetry cycle to the
// next. Every rate and percentage the agent reports is a delta against this
// state, which is why it must be threaded through the collector.
type hardwareSample struct {
	CPU            uint64
	Idle           uint64
	DiskRead       uint64
	DiskWrite      uint64
	NetRX          map[string]uint64
	NetTX          map[string]uint64
	NetRetrans     uint64
	CPUCores       []uint64
	CPUCoresIdle   []uint64
	Processes      collectors.ProcessCPUSample
	ProcessSamples collectors.ProcessSampleMap
	AgentImpact    collectors.AgentImpact
	At             time.Time
}

// diskReader is the daemon's per-device I/O sampler: it keeps the previous
// counters, so it must be one instance for the process.
var diskReader = collectors.NewDiskDeviceReader()

// collectHardwareStats collects real hardware data from /proc, /sys, and collectors.
// Independent data sources are collected in parallel using goroutines.
// It returns the telemetry payload and the sample to feed into the next call.
func collectHardwareStats(prev *hardwareSample, now time.Time, sampleDocker bool, sampler *collectors.ProcessHistorySampler) (telemetryStats, hardwareSample, error) {
	var stats telemetryStats
	next := hardwareSample{
		At:          now,
		NetRX:       map[string]uint64{},
		NetTX:       map[string]uint64{},
		AgentImpact: prev.AgentImpact,
	}

	// CPU counters must be read first (needed for delta calculation)
	cpuTotal, idle, err := readCPUCounters()
	if err != nil {
		return stats, next, fmt.Errorf("read cpu: %w", err)
	}
	if prev.CPU > 0 && cpuTotal > prev.CPU {
		totalDelta := cpuTotal - prev.CPU
		idleDelta := idle - prev.Idle
		if totalDelta > 0 {
			stats.CPUUsagePercent = float64(totalDelta-idleDelta) / float64(totalDelta) * 100.0
		}
	}

	// Memory is fast, read synchronously
	memUsed, memTotal, memErr := readMemoryInfo()
	if memErr == nil {
		stats.MemoryUsedBytes = memUsed
		stats.MemoryTotalBytes = memTotal
	}

	// Static info (no I/O, instant)
	stats.OperatingSystem = runtime.GOOS
	stats.Architecture = runtime.GOARCH
	stats.AgentVersion = agentVersion
	// The updater runs in its own root unit and has no other channel back to
	// the dashboard. A missing file means it has never run here, which is not
	// the same as a failed attempt.
	applyUpdateStateToStats(&stats)
	stats.CollectedAt = now.Format(time.RFC3339)

	// Parallel collectors for heavier I/O operations
	var wg sync.WaitGroup

	// CPU cores + core usage
	var newCPUCores, newCPUCoresIdle []uint64
	var corePercents []float64
	wg.Add(1)
	go func() {
		defer wg.Done()
		newCPUCores, newCPUCoresIdle, corePercents = collectors.CollectCPUCores(prev.CPUCores, prev.CPUCoresIdle)
	}()

	// CPU temperature
	var temp float64
	wg.Add(1)
	go func() {
		defer wg.Done()
		temp = collectors.CollectCPUTemperature()
	}()

	// GPU temperature
	var gpuTemp float64
	wg.Add(1)
	go func() {
		defer wg.Done()
		gpuTemp = collectors.CollectGPUTemperature()
	}()

	// Current CPU clock (average across logical CPUs)
	var clockMHz float64
	wg.Add(1)
	go func() {
		defer wg.Done()
		clockMHz = collectors.CollectCPUClockMHz()
	}()

	// CPU core voltage from hwmon; 0 when the host exposes no CPU rail
	var coreVoltage float64
	wg.Add(1)
	go func() {
		defer wg.Done()
		coreVoltage = collectors.CollectCoreVoltageV()
	}()

	// Battery (percent + status)
	var batteryPercent float64
	var batteryStatus string
	wg.Add(1)
	go func() {
		defer wg.Done()
		batteryPercent, batteryStatus = collectors.CollectBattery()
	}()

	// Instantaneous power draw (watts), independent from battery percentage
	var powerWatts float64
	wg.Add(1)
	go func() {
		defer wg.Done()
		powerWatts = collectors.CollectPowerWatts()
	}()

	// Agent impact
	var newImpact collectors.AgentImpact
	wg.Add(1)
	go func() {
		defer wg.Done()
		newImpact = collectors.CollectAgentImpact(prev.AgentImpact)
	}()

	// Network
	var interfaces []collectors.NetworkInterface
	var newNetRX, newNetTX map[string]uint64
	wg.Add(1)
	go func() {
		defer wg.Done()
		interfaces = collectors.CollectNetwork()
		newNetRX = map[string]uint64{}
		newNetTX = map[string]uint64{}
		for _, iface := range interfaces {
			newNetRX[iface.Name] = iface.RXBytes
			newNetTX[iface.Name] = iface.TXBytes
		}
	}()

	// Disk I/O
	var diskRead, diskWrite uint64
	wg.Add(1)
	go func() {
		defer wg.Done()
		diskRead, diskWrite, _ = readDiskIO()
	}()

	// Disk partitions
	var diskParts []collectors.DiskPartition
	wg.Add(1)
	go func() {
		defer wg.Done()
		diskParts = collectors.CollectDiskPartitions()
	}()

	// Block devices: per-disk throughput, latency and SMART
	var diskDevices []collectors.DiskDevice
	wg.Add(1)
	go func() {
		defer wg.Done()
		diskDevices = diskReader.Collect(now)
	}()

	// Memory expanded (swap, buffers, cached)
	var memExpanded collectors.MemoryExpanded
	wg.Add(1)
	go func() {
		defer wg.Done()
		memExpanded = collectors.CollectMemoryExpanded()
	}()

	// Processes. CPU percentages are deltas against the previous sample, so the
	// previous jiffies and the elapsed wall time are required. The collector
	// reads one /proc/<pid>/stat per process and enriches only the reported
	// rows, so the richer snapshot is not a heavier cycle.
	var procSnapshot collectors.ProcessSnapshot
	var newProcSample collectors.ProcessCPUSample
	procElapsed := now.Sub(prev.At)
	if prev.At.IsZero() {
		procElapsed = 0
	}
	topLimit, problemLimit, cmdlineChars := syncwinContract.ProcessLimits()
	wg.Add(1)
	go func() {
		defer wg.Done()
		procSnapshot, newProcSample = collectors.CollectProcessSnapshot(topLimit, problemLimit, cmdlineChars, runtime.NumCPU(), prev.Processes, procElapsed)
	}()

	// Processes: full process table. CPU percentages are deltas against the
	// previous sample, so the previous sample map and elapsed wall time are
	// required (same rule as the top-process collector above).
	var procRows []collectors.ProcessRow
	var procStats collectors.ProcessStats
	var procSampleMap collectors.ProcessSampleMap
	var procIOAvailable bool
	var procCollected bool
	procLimit := syncwinContract.MaxProcessRows()
	wg.Add(1)
	go func() {
		defer wg.Done()
		rows, stats, next, err := collectors.CollectProcesses("/proc", procLimit, runtime.NumCPU(), prev.ProcessSamples, procElapsed, now)
		if err != nil {
			log.Printf("process collection failed: %v", err)
			return
		}
		procRows = rows
		procStats = stats
		procSampleMap = next
		procIOAvailable = stats.IOAvailable
		procCollected = true
	}()

	// System info (file reads)
	var kernel, desktop, locale, bootTime, cpuModel, loadAvg, tz string
	var uptime float64
	wg.Add(1)
	go func() {
		defer wg.Done()
		kernel = readKernelVersion()
		desktop = detectDesktopEnvironment()
		locale = readLocale()
		uptime, bootTime = readUptime()
		cpuModel = readCPUModel()
		loadAvg = readLoadAverage()
		tz = readTimezone()
	}()

	// Agent memory
	var agentMem uint64
	wg.Add(1)
	go func() {
		defer wg.Done()
		agentMem = readAgentMemory()
	}()

	// Docker (potentially slow socket communication). The container list is the
	// single largest part of the payload and the Docker screen reads it from the
	// server's cached state, so it is sampled on the same slow cycle as the
	// journal rather than every ten seconds. Availability and the engine info
	// stay on the fast cycle: they are tiny and the header uses them.
	var dockerAvailable bool
	var dockerContainers []dockerContainer
	var dockerContainersSampled bool
	var dockerInf *dockerInfo
	wg.Add(1)
	go func() {
		defer wg.Done()
		dockerAvailable = collectors.DockerIsAvailable()
		if sampleDocker {
			dockerContainersSampled = true
		}
		if dockerAvailable {
			if sampleDocker {
				if containers, err := collectors.DockerListContainers(false); err == nil {
					var dc []dockerContainer
					for _, c := range containers {
						name := ""
						if len(c.Names) > 0 {
							name = strings.TrimPrefix(c.Names[0], "/")
						}
						dc = append(dc, dockerContainer{
							ID:     c.ID,
							Names:  c.Names,
							Name:   name,
							Image:  c.Image,
							State:  c.State,
							Status: c.Status,
							Ports:  c.Ports,
							Mounts: c.Mounts,
						})
					}
					dockerContainers = dc
				}
			}
			if info, err := collectors.GetDockerInfo(); err == nil {
				dockerInf = &dockerInfo{
					Version: info.ServerVersion,
					Total:   info.ContainersTotal,
					Running: info.ContainersRunning,
					Stopped: info.ContainersStopped,
					Paused:  info.ContainersPaused,
					Images:  info.ImagesCount,
					Driver:  info.Driver,
					NCPU:    info.NCPU,
				}
			}
		}
	}()

	// Hardware fingerprint (stable identifiers for device deduplication)
	var hwID collectors.HardwareID
	wg.Add(1)
	go func() {
		defer wg.Done()
		hwID = collectors.CollectHardwareID()
	}()

	wg.Wait()

	// Merge results
	stats.CPUTemperature = temp
	stats.CPUClockMHz = clockMHz
	stats.CoreVoltageV = coreVoltage
	stats.GPUTemperature = gpuTemp
	stats.PowerWatts = powerWatts
	stats.BatteryPercent = batteryPercent
	stats.BatteryStatus = batteryStatus
	stats.AgentCPUUsage = newImpact.CPUPercent
	stats.AgentMemoryBytes = agentMem
	stats.KernelVersion = kernel
	stats.DesktopEnvironment = desktop
	stats.Locale = locale
	stats.Timezone = tz
	stats.UptimeSeconds = int64(uptime)
	stats.BootTime = bootTime
	stats.LoadAverage = loadAvg
	stats.CPUModel = cpuModel
	stats.CPUCoreUsage = corePercents
	stats.DockerAvailable = dockerAvailable
	stats.DockerContainers = dockerContainers
	stats.DockerContainersSampled = dockerContainersSampled
	stats.DockerInfo = dockerInf
	stats.HardwareFingerprint = hwID.Fingerprint

	// Lynis availability. Detection is cheap, but the answer almost never
	// changes, so log it only on a transition: the agent's journal is shipped
	// to the device Logs screen, and a per-cycle "lynis found" made that screen
	// a wall of the same line.
	lynisPath, lynisAvailable := findLynis()
	stats.LynisAvailable = lynisAvailable
	if lynisAvailable {
		stats.LynisInstallCmd = ""
	} else if isArchLinux() {
		stats.LynisInstallCmd = "sudo pacman -S lynis"
	} else {
		stats.LynisInstallCmd = "sudo apt install lynis"
	}
	if lynisDetection.update(lynisAvailable, lynisPath) {
		if lynisAvailable {
			log.Printf("lynis found at %s", lynisPath)
		} else {
			log.Printf("lynis not found, install_cmd=%s", stats.LynisInstallCmd)
		}
	}

	// Memory expanded
	stats.SwapUsedBytes = memExpanded.SwapUsedBytes
	stats.SwapTotalBytes = memExpanded.SwapTotalBytes
	stats.MemoryBuffersBytes = memExpanded.BuffersBytes
	stats.MemoryCachedBytes = memExpanded.CachedBytes

	// Disk I/O rates
	stats.DiskReadBytes = diskRead
	stats.DiskWriteBytes = diskWrite
	if prev.DiskRead > 0 && diskRead > prev.DiskRead {
		elapsed := now.Sub(prev.At).Seconds()
		if elapsed > 0 && diskWrite > prev.DiskWrite {
			stats.DiskReadRate = float64(diskRead-prev.DiskRead) / elapsed
			stats.DiskWriteRate = float64(diskWrite-prev.DiskWrite) / elapsed
		}
	}

	// Disk partitions
	for _, p := range diskParts {
		stats.DiskPartitions = append(stats.DiskPartitions, diskPartition{
			Mount:         p.Mount,
			Device:        p.Device,
			FSType:        p.FSType,
			Options:       p.Options,
			ReadOnly:      p.ReadOnly,
			TotalBytes:    p.TotalBytes,
			UsedBytes:     p.UsedBytes,
			FreeBytes:     p.FreeBytes,
			AvailBytes:    p.AvailBytes,
			ReservedBytes: p.ReservedBytes,
			UsedPercent:   p.UsedPercent,
			InodesTotal:   p.InodesTotal,
			InodesUsed:    p.InodesUsed,
			InodesFree:    p.InodesFree,
			InodesUsedPct: p.InodesUsedPct,
		})
	}
	for _, d := range diskDevices {
		stats.DiskDevices = append(stats.DiskDevices, diskDevice{
			Name:         d.Name,
			Model:        d.Model,
			Serial:       d.Serial,
			SizeBytes:    d.SizeBytes,
			Rotational:   d.Rotational,
			Removable:    d.Removable,
			TemperatureC: d.TemperatureC,
			ReadBytes:    d.ReadBytes,
			WriteBytes:   d.WriteBytes,
			ReadRate:     d.ReadRate,
			WriteRate:    d.WriteRate,
			IOPS:         d.IOPS,
			AwaitMs:      d.AwaitMs,
			UtilPercent:  d.UtilPercent,
			SMART:        d.SMART,
		})
	}

	// Processes: top consumers plus the problem states, with the full state
	// tally so the tab never presents a sample as the whole machine.
	toProcessInfo := func(p collectors.ProcessInfo) processInfo {
		return processInfo{
			PID:            p.PID,
			PPID:           p.PPID,
			Name:           p.Name,
			User:           p.User,
			State:          p.State,
			CPUPercent:     p.CPUPercent,
			MemRSSBytes:    p.MemRSS,
			MemVirtBytes:   p.MemVirt,
			Threads:        p.Threads,
			ElapsedSeconds: p.ElapsedSeconds,
			Command:        p.Command,
		}
	}
	for _, p := range procSnapshot.ByCPU {
		stats.TopCPUProcesses = append(stats.TopCPUProcesses, toProcessInfo(p))
	}
	for _, p := range procSnapshot.ByMem {
		stats.TopMemProcesses = append(stats.TopMemProcesses, toProcessInfo(p))
	}
	for _, p := range procSnapshot.Stopped {
		stats.StoppedProcesses = append(stats.StoppedProcesses, toProcessInfo(p))
	}
	for _, p := range procSnapshot.Zombies {
		stats.ZombieProcesses = append(stats.ZombieProcesses, toProcessInfo(p))
	}
	stats.ProcessSummary = &processSummary{
		Total:     procSnapshot.Summary.Total,
		Running:   procSnapshot.Summary.Running,
		Sleeping:  procSnapshot.Summary.Sleeping,
		DiskSleep: procSnapshot.Summary.DiskSleep,
		Blocked:   procSnapshot.Summary.Blocked,
		Idle:      procSnapshot.Summary.Idle,
		Stopped:   procSnapshot.Summary.Stopped,
		Zombie:    procSnapshot.Summary.Zombie,
		Other:     procSnapshot.Summary.Other,
		Threads:   procSnapshot.Summary.Threads,
	}

	// Full process table for the Processes tab.
	if procCollected {
		stats.Processes = procRows
		stats.ProcessStats = &procStats
		stats.ProcessesCollected = true
		stats.ProcessIOAvailable = procIOAvailable
		if sampler != nil {
			sampler.Observe(procRows, now)
		}
	} else {
		stats.ProcessesCollected = false
	}

	// Compute network rates (needs previous state) and the totals the dashboard
	// renders. Totalling here rather than in the browser keeps the three
	// frontend call sites from having to reimplement (and get wrong) the sum.
	elapsed := now.Sub(prev.At).Seconds()
	var netIfaces []networkIface
	for _, iface := range interfaces {
		rxRate := 0.0
		txRate := 0.0
		if prev.NetRX != nil && elapsed > 0 {
			if before, ok := prev.NetRX[iface.Name]; ok && iface.RXBytes > before {
				rxRate = float64(iface.RXBytes-before) / elapsed
			}
			if before, ok := prev.NetTX[iface.Name]; ok && iface.TXBytes > before {
				txRate = float64(iface.TXBytes-before) / elapsed
			}
		}
		next.NetRX[iface.Name] = iface.RXBytes
		next.NetTX[iface.Name] = iface.TXBytes
		// The totals cover the counted interfaces only. Container and VM
		// plumbing is reported so the dashboard can show it, but summing it
		// would count the same bytes once per veth, once per bridge and again
		// on docker0.
		if iface.Counted {
			stats.NetRxRate += rxRate
			stats.NetTxRate += txRate
		}
		netIfaces = append(netIfaces, networkIface{
			Name:           iface.Name,
			MAC:            iface.MAC,
			MTU:            iface.MTU,
			OperState:      iface.OperState,
			SpeedMbps:      iface.SpeedMbps,
			Addresses:      iface.Addresses,
			RXBytes:        iface.RXBytes,
			TXBytes:        iface.TXBytes,
			RXRate:         rxRate,
			TXRate:         txRate,
			RXPackets:      iface.RXPackets,
			TXPackets:      iface.TXPackets,
			RXErrors:       iface.RXErrors,
			TXErrors:       iface.TXErrors,
			RXDropped:      iface.RXDropped,
			TXDropped:      iface.TXDropped,
			Kind:           iface.Kind,
			Counted:        iface.Counted,
			Driver:         iface.Driver,
			Duplex:         iface.Duplex,
			CarrierChanges: iface.CarrierChanges,
			RXFIFOErrors:   iface.RXFIFOErrors,
			TXFIFOErrors:   iface.TXFIFOErrors,
			RXCollisions:   iface.RXCollisions,
			TXCarrierErrs:  iface.TXCarrierErrors,
			Multicast:      iface.Multicast,
		})
	}
	stats.NetworkIFaces = netIfaces

	// Packet-level health. The retransmission rate is a delta against the
	// previous cycle: the cumulative counter alone cannot tell a link that
	// lost three packets since boot from one that loses three a second.
	health := collectors.CollectNetworkHealth()
	if prev.NetRetrans > 0 && health.TCP.RetransSegs > prev.NetRetrans && elapsed > 0 {
		health.TCP.RetransPerSec = float64(health.TCP.RetransSegs-prev.NetRetrans) / elapsed
	}
	next.NetRetrans = health.TCP.RetransSegs
	health.CollectedAt = now.UTC().Format(time.RFC3339)
	stats.NetworkHealth = &networkHealth{
		TCP:         health.TCP,
		UDP:         health.UDP,
		Sockets:     health.Sockets,
		Conntrack:   health.Conntrack,
		CollectedAt: health.CollectedAt,
	}

	next.CPU, next.Idle = cpuTotal, idle
	next.DiskRead, next.DiskWrite = diskRead, diskWrite
	next.CPUCores, next.CPUCoresIdle, next.Processes, next.AgentImpact = newCPUCores, newCPUCoresIdle, newProcSample, newImpact
	next.ProcessSamples = procSampleMap

	return stats, next, nil
}

// sendTelemetry sends collected hardware stats to the server.
func sendTelemetry(serverURL, deviceID, deviceToken string, stats telemetryStats) error {
	stats.AgentVersion = agentVersion
	url := serverURL + "/api/devices/" + deviceID + "/telemetry"
	data := map[string]any{
		"device_token": deviceToken,
		"hardware":     stats,
	}
	body, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal telemetry: %w", err)
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+deviceToken)
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("send telemetry: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusUnauthorized {
		// A 401 is not transient: the server no longer recognises this device's
		// token. Retrying forever at the backoff ceiling is what left agents
		// silently dark for weeks; say what the operator has to do.
		return fmt.Errorf("telemetry: the server rejected this device's token (401). The device record may have been removed; reinstall the agent to enroll again")
	}
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("telemetry returned %d: %s", resp.StatusCode, string(respBody))
	}
	return nil
}

// readCPUCounters reads aggregate CPU counters from /proc/stat.
// Returns total and idle ticks.
func readCPUCounters() (total, idle uint64, err error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "cpu ") {
			fields := strings.Fields(line)
			if len(fields) < 5 {
				continue
			}
			for i, f := range fields[1:] {
				v, _ := strconv.ParseUint(f, 10, 64)
				total += v
				if i == 3 { // idle is the 4th field
					idle = v
				}
			}
			return
		}
	}
	return 0, 0, fmt.Errorf("cpu line not found")
}

// readMemoryInfo reads memory usage from /proc/meminfo.
func readMemoryInfo() (used, total uint64, err error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	values := map[string]uint64{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			key := strings.TrimSuffix(fields[0], ":")
			val, _ := strconv.ParseUint(fields[1], 10, 64)
			values[key] = val * 1024 // kB to bytes
		}
	}
	total = values["MemTotal"]
	free := values["MemFree"]
	buffers := values["Buffers"]
	cached := values["Cached"]
	reclaimable := values["SReclaimable"]
	used = total - free - buffers - cached
	if reclaimable <= used {
		used -= reclaimable
	}
	return
}

// readDiskIO reads disk I/O counters from /proc/diskstats, summing whole disks
// only. Partition entries (sda1, nvme0n1p2, …) duplicate their parent's
// counters, so counting both inflated the totals.
func readDiskIO() (readBytes, writeBytes uint64, err error) {
	data, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return 0, 0, err
	}
	readBytes, writeBytes = parseDiskIO(string(data), isWholeDisk)
	return
}

// parseDiskIO sums sector counters for whole disks. isWholeDisk filters out
// partitions and virtual devices; it is a parameter so the parsing can be
// tested without /sys.
func parseDiskIO(data string, isWholeDisk func(string) bool) (readBytes, writeBytes uint64) {
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 14 {
			continue
		}
		if !isWholeDisk(fields[2]) {
			continue
		}
		// fields[5] = sectors_read, fields[9] = sectors_written
		sectorsRead, _ := strconv.ParseUint(fields[5], 10, 64)
		sectorsWritten, _ := strconv.ParseUint(fields[9], 10, 64)
		readBytes += sectorsRead * 512
		writeBytes += sectorsWritten * 512
	}
	return
}

// isWholeDisk reports whether a /proc/diskstats name is a whole block device
// (present in /sys/block) rather than a partition or a virtual device.
func isWholeDisk(name string) bool {
	if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "dm-") {
		return false
	}
	_, err := os.Stat(filepath.Join("/sys/block", name))
	return err == nil
}

// readKernelVersion reads the kernel version from /proc/version.
func readKernelVersion() string {
	data, err := os.ReadFile("/proc/version")
	if err != nil {
		return "unknown"
	}
	fields := strings.Fields(string(data))
	if len(fields) >= 3 {
		return fields[2]
	}
	return "unknown"
}

// readUptime reads uptime from /proc/uptime and computes boot time.
func readUptime() (uptimeSeconds float64, bootTime string) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, ""
	}
	fields := strings.Fields(string(data))
	if len(fields) < 1 {
		return 0, ""
	}
	uptimeSeconds, _ = strconv.ParseFloat(fields[0], 64)
	boot := time.Now().Add(-time.Duration(uptimeSeconds * float64(time.Second)))
	return uptimeSeconds, boot.Format(time.RFC3339)
}

// readCmd reads a command and returns its output as a string.
func readCmd(name string, args ...string) string {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// detectDesktopEnvironment detects the current desktop environment.
func detectDesktopEnvironment() string {
	desktop := os.Getenv("XDG_CURRENT_DESKTOP")
	if desktop != "" {
		return strings.ToLower(desktop)
	}
	// Check config files before DESKTOP_SESSION (which may be set to something else)
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		configDir := filepath.Join(home, ".config")
		entries, err := os.ReadDir(configDir)
		if err == nil {
			for _, e := range entries {
				name := strings.ToLower(e.Name())
				if name == "kdeglobals" || strings.HasPrefix(name, "kde") {
					return "kde"
				}
				if name == "gtk-3.0" || name == "gtk-4.0" {
					return "gtk"
				}
			}
		}
	}
	session := os.Getenv("DESKTOP_SESSION")
	if session != "" {
		return strings.ToLower(session)
	}
	return ""
}

// readLocale reads the system locale, stripping encoding.
func readLocale() string {
	locale := os.Getenv("LANG")
	if locale == "" {
		locale = os.Getenv("LC_ALL")
	}
	if locale == "" {
		return ""
	}
	// Strip encoding (e.g., "pt_BR.UTF-8" -> "pt_BR")
	if idx := strings.Index(locale, "."); idx > 0 {
		locale = locale[:idx]
	}
	return locale
}

func readCPUModel() string {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "model name") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				return strings.TrimSpace(parts[1])
			}
		}
	}
	return ""
}

func readLoadAverage() string {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(data))
	if len(fields) >= 3 {
		return fields[0] + " " + fields[1] + " " + fields[2]
	}
	return ""
}

func readTimezone() string {
	tz, err := os.ReadFile("/etc/timezone")
	if err == nil {
		return strings.TrimSpace(string(tz))
	}
	out, err := exec.Command("timedatectl", "show", "--property=Timezone", "--value").Output()
	if err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func readAgentMemory() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, _ := strconv.ParseUint(fields[1], 10, 64)
				return kb * 1024
			}
		}
	}
	return 0
}

// localPolicy controls which command types the agent is allowed to execute.
type localPolicy struct {
	AllowInstallApp       bool   `json:"allow_install_app"`
	AllowExcludeFile      bool   `json:"allow_exclude_file"`
	AllowRestoreSaves     bool   `json:"allow_restore_saves"`
	AllowLynisAudit       bool   `json:"allow_lynis_audit"`
	AllowRestartAgent     bool   `json:"allow_restart_agent"`
	AllowPackageUpdates   bool   `json:"allow_package_updates"`
	AllowRebootDevice     bool   `json:"allow_reboot_device"`
	AllowDockerRead       bool   `json:"allow_docker_read"`
	AllowDockerLifecycle  bool   `json:"allow_docker_lifecycle"`
	AllowDockerExec       bool   `json:"allow_docker_exec"`
	AllowDockerPrune      bool   `json:"allow_docker_prune"`
	AllowDockerCompose    bool   `json:"allow_docker_compose"`
	AllowDockerImages     bool   `json:"allow_docker_images"`
	AllowRemoteAccess     bool   `json:"allow_remote_access"`
	AllowProcessSignals   bool   `json:"allow_process_signals"`
	SSHUser               string `json:"ssh_user,omitempty"`
	CommandTimeoutSeconds int    `json:"command_timeout_seconds"`
}

// loadLocalPolicy reads the local policy file, falling back to safe defaults.
func loadLocalPolicy() localPolicy {
	defaults := syncwinContract.Commands.PolicyDefaults
	policy := localPolicy{
		AllowInstallApp:       defaults.AllowInstallApp,
		AllowExcludeFile:      defaults.AllowExcludeFile,
		AllowRestoreSaves:     defaults.AllowRestoreSaves,
		AllowLynisAudit:       defaults.AllowLynisAudit,
		AllowRestartAgent:     defaults.AllowRestartAgent,
		AllowPackageUpdates:   defaults.AllowPackageUpdates,
		AllowRebootDevice:     defaults.AllowRebootDevice,
		AllowDockerRead:       defaults.AllowDockerRead,
		AllowDockerLifecycle:  defaults.AllowDockerLifecycle,
		AllowDockerExec:       defaults.AllowDockerExec,
		AllowDockerPrune:      defaults.AllowDockerPrune,
		AllowDockerCompose:    defaults.AllowDockerCompose,
		AllowDockerImages:     defaults.AllowDockerImages,
		AllowRemoteAccess:     defaults.AllowRemoteAccess,
		AllowProcessSignals:   defaults.AllowProcessSignals,
		CommandTimeoutSeconds: defaults.CommandTimeoutSeconds,
	}
	if policy.CommandTimeoutSeconds <= 0 {
		policy.CommandTimeoutSeconds = syncwinContract.Commands.TimeoutSecondsDefault
	}
	path := resolvePolicyPath()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		return policy
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return policy
	}
	var filePolicy localPolicy
	if err := json.Unmarshal(data, &filePolicy); err != nil {
		return policy
	}
	if filePolicy.CommandTimeoutSeconds <= 0 || filePolicy.CommandTimeoutSeconds > 86400 {
		filePolicy.CommandTimeoutSeconds = policy.CommandTimeoutSeconds
	}
	return filePolicy
}

// policyFilePath returns the configured policy location. SYNCWIN_POLICY_PATH
// overrides it for tests and non-standard deployments.
func policyFilePath() string {
	if p := strings.TrimSpace(os.Getenv("SYNCWIN_POLICY_PATH")); p != "" {
		return p
	}
	return syncwinContract.Commands.PolicyPath
}

// resolvePolicyPath returns the file the agent should read: the canonical path
// when present, otherwise the legacy ~/.config location for devices that were
// configured before the policy moved under /etc.
func resolvePolicyPath() string {
	canonical := policyFilePath()
	if _, err := os.Stat(canonical); err == nil {
		return canonical
	}
	if legacy := strings.TrimSpace(syncwinContract.Commands.LegacyPolicyPath); legacy != "" {
		if expanded := contract.ExpandPath(legacy); expanded != "" {
			if _, err := os.Stat(expanded); err == nil {
				return expanded
			}
		}
	}
	return canonical
}

// chownPolicyFile hands the policy to the agent's service user when running as
// root. loadLocalPolicy requires mode 0600 and the service must be able to read
// the file, so a root-owned policy would be silently ignored.
func chownPolicyFile(path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	u, err := user.Lookup("sync-win")
	if err != nil {
		return nil // service user absent (e.g. tests); leave ownership as-is
	}
	uid, uidErr := strconv.Atoi(u.Uid)
	gid, gidErr := strconv.Atoi(u.Gid)
	if uidErr != nil || gidErr != nil {
		return nil
	}
	return os.Chown(path, uid, gid)
}

// policyDefaultsMap returns the full fail-closed policy as a raw map. A `set`
// starts from these so that writing a capability never silently zeroes the
// others: loadLocalPolicy treats a present file as authoritative, so a partial
// file would otherwise disable Docker read and Lynis audit.
func policyDefaultsMap() map[string]any {
	d := syncwinContract.Commands.PolicyDefaults
	return map[string]any{
		"allow_install_app":       d.AllowInstallApp,
		"allow_exclude_file":      d.AllowExcludeFile,
		"allow_restore_saves":     d.AllowRestoreSaves,
		"allow_lynis_audit":       d.AllowLynisAudit,
		"allow_restart_agent":     d.AllowRestartAgent,
		"allow_package_updates":   d.AllowPackageUpdates,
		"allow_reboot_device":     d.AllowRebootDevice,
		"allow_docker_read":       d.AllowDockerRead,
		"allow_docker_lifecycle":  d.AllowDockerLifecycle,
		"allow_docker_exec":       d.AllowDockerExec,
		"allow_docker_prune":      d.AllowDockerPrune,
		"allow_docker_compose":    d.AllowDockerCompose,
		"allow_docker_images":     d.AllowDockerImages,
		"allow_remote_access":     d.AllowRemoteAccess,
		"allow_process_signals":   d.AllowProcessSignals,
		"command_timeout_seconds": d.CommandTimeoutSeconds,
	}
}

// cmdSet turns a locally-gated capability on or off, Tailscale-`set` style.
//
// Nothing here is driven by the server: the device owner runs this on the
// machine, and the server only reflects the resulting state. Remote access is
// the motivating capability and is off until this runs. `ssh-user` records the
// Linux account the ephemeral key will target.
func cmdSet(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: sync-win-agent set <ssh|ssh-user|update|lynis> <on|off|username>")
	}
	key := strings.TrimSpace(args[0])
	value := strings.TrimSpace(args[1])

	path := policyFilePath()
	policy := readPolicyMap(path)

	switch key {
	case "ssh":
		enabled, err := parseOnOff(value)
		if err != nil {
			return err
		}
		policy["allow_remote_access"] = enabled
	case "ssh-user":
		if !validSSHUser(value) {
			return fmt.Errorf("invalid user name: %q", value)
		}
		policy["ssh_user"] = value
	case "update":
		enabled, err := parseOnOff(value)
		if err != nil {
			return err
		}
		// Automatic updates are systemd units, not a policy key.
		return cmdSetUpdate(enabled)
	case "signals":
		enabled, err := parseOnOff(value)
		if err != nil {
			return err
		}
		// Kill/renice from the dashboard. The server has its own gate
		// (SYNCWIN_ENABLE_REMOTE_MUTATIONS); both must be on.
		policy["allow_process_signals"] = enabled
	case "lynis":
		enabled, err := parseOnOff(value)
		if err != nil {
			return err
		}
		policy["allow_lynis_audit"] = enabled
	default:
		return fmt.Errorf("unknown setting %q (supported: ssh, ssh-user, update, lynis)", key)
	}

	if err := writePolicyMap(path, policy); err != nil {
		return err
	}
	if err := chownPolicyFile(path); err != nil {
		return fmt.Errorf("set ownership on %s: %w", path, err)
	}
	fmt.Printf("ok: %s = %s (%s)\n", key, value, path)
	return nil
}

func parseOnOff(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "on", "true", "yes", "1", "enable", "enabled":
		return true, nil
	case "off", "false", "no", "0", "disable", "disabled":
		return false, nil
	default:
		return false, fmt.Errorf("expected on or off, got %q", v)
	}
}

// readPolicyMap reads the existing policy over the fail-closed defaults so
// unknown fields survive and a missing file does not shrink the policy.
func readPolicyMap(path string) map[string]any {
	policy := policyDefaultsMap()
	data, err := os.ReadFile(path)
	if err != nil {
		return policy
	}
	var filePolicy map[string]any
	if err := json.Unmarshal(data, &filePolicy); err != nil {
		return policy
	}
	for k, v := range filePolicy {
		policy[k] = v
	}
	return policy
}

// writePolicyMap writes the policy atomically with 0600. loadLocalPolicy
// refuses a file that is group- or world-readable, so the mode is load-bearing.
func writePolicyMap(path string, policy map[string]any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".policy-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

func validSSHUser(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9', r == '_', r == '-':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// installApp installs one explicitly named package using a fixed command per source.
func installApp(source, name string, timeout time.Duration) error {
	safeName := strings.TrimSpace(name)
	if safeName == "" {
		return fmt.Errorf("package name is required")
	}
	if !validPackageName(safeName) {
		return fmt.Errorf("unsafe package name: %q", safeName)
	}

	switch source {
	case "apt":
		return runPrivilegedInstall("apt-get", []string{"install", "-y", safeName}, timeout)
	case "pacman":
		return runPrivilegedInstall("pacman", []string{"-S", "--needed", "--noconfirm", safeName}, timeout)
	case "flatpak":
		return runInstallCommand("flatpak", []string{"install", "--user", "--assumeyes", safeName}, timeout)
	case "aur":
		for _, helper := range []string{"paru", "yay"} {
			if _, err := exec.LookPath(helper); err == nil {
				return runInstallCommand(helper, []string{"-S", "--needed", "--noconfirm", safeName}, timeout)
			}
		}
		return fmt.Errorf("neither paru nor yay is installed")
	case "appimage":
		return fmt.Errorf("AppImages are local files; reinstall requires the original file")
	default:
		return fmt.Errorf("unsupported app source: %s", source)
	}
}

type packageUpdateCommand struct {
	program    string
	args       []string
	privileged bool
}

func packageUpdatePlan(lookPath func(string) (string, error)) ([]packageUpdateCommand, error) {
	var plan []packageUpdateCommand
	if _, err := lookPath("apt-get"); err == nil {
		plan = append(plan,
			packageUpdateCommand{"apt-get", []string{"update"}, true},
			packageUpdateCommand{"apt-get", []string{"upgrade", "-y"}, true},
		)
	}
	if _, err := lookPath("flatpak"); err == nil {
		plan = append(plan,
			packageUpdateCommand{"flatpak", []string{"update", "--user", "--noninteractive", "--assumeyes"}, false},
			packageUpdateCommand{"flatpak", []string{"update", "--system", "--noninteractive", "--assumeyes"}, true},
		)
	}
	archManager := ""
	for _, candidate := range []string{"paru", "yay"} {
		if _, err := lookPath(candidate); err == nil {
			archManager = candidate
			break
		}
	}
	if archManager != "" {
		plan = append(plan, packageUpdateCommand{archManager, []string{"-Syu", "--noconfirm"}, false})
	} else if _, err := lookPath("pacman"); err == nil {
		plan = append(plan, packageUpdateCommand{"pacman", []string{"-Syu", "--noconfirm"}, true})
	}
	if len(plan) == 0 {
		return nil, errors.New("no supported package manager is installed")
	}
	return plan, nil
}

func applyPackageUpdates(timeout time.Duration) error {
	plan, err := packageUpdatePlan(exec.LookPath)
	if err != nil {
		return err
	}
	for _, command := range plan {
		if command.privileged {
			err = runPrivilegedInstall(command.program, command.args, timeout)
		} else {
			err = runInstallCommand(command.program, command.args, timeout)
		}
		if err != nil {
			return fmt.Errorf("%s update failed: %w", command.program, err)
		}
	}
	return nil
}

func validPackageName(name string) bool {
	if name == "" || len(name) > 200 || strings.HasPrefix(name, "-") || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		if strings.ContainsRune("+._:@-", r) {
			continue
		}
		return false
	}
	return true
}

func runPrivilegedInstall(name string, args []string, timeout time.Duration) error {
	if os.Geteuid() == 0 {
		return runInstallCommand(name, args, timeout)
	}
	if _, err := exec.LookPath("sudo"); err != nil {
		return fmt.Errorf("%s requires root or passwordless sudo", name)
	}
	return runInstallCommand("sudo", append([]string{"-n", name}, args...), timeout)
}

func runInstallCommand(name string, args []string, timeout time.Duration) error {
	output, err := runCommandWithLimits(name, args, timeout)
	if err == nil {
		return nil
	}
	message := strings.TrimSpace(output)
	if message == "" {
		return fmt.Errorf("%s failed: %w", name, err)
	}
	return fmt.Errorf("%s failed: %w: %s", name, err, message)
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	original := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if remaining > len(p) {
			remaining = len(p)
		}
		_, _ = b.buf.Write(p[:remaining])
	}
	return original, nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }

// runCommandWithLimits executes a command with a timeout and output cap.
func runCommandWithLimits(name string, args []string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var buf cappedBuffer
	buf.limit = int(maxOutputBytes)
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	output := buf.String()
	if ctx.Err() == context.DeadlineExceeded {
		return output, fmt.Errorf("command timed out after %s", timeout)
	}
	return output, err
}

// clampDockerLogTail bounds how many container log lines a logs request can
// fetch, so a compromised server cannot make Docker stream a huge tail.
func clampDockerLogTail(tail int) int {
	if tail <= 0 {
		return 200
	}
	if max := syncwinContract.DockerLogsMaxTail(); max > 0 && tail > max {
		return max
	}
	return tail
}

// exclusionsPath returns the path to the excluded files list.
func exclusionsPath() string {
	return contract.ExpandPath(syncwinContract.Collection.ExcludedFilesPath)
}

// excludeFile adds a path to the excluded files list.
func excludeFile(path string) error {
	// Reject traversal paths and absolute paths
	if strings.Contains(path, "..") {
		return fmt.Errorf("path traversal not allowed: %q", path)
	}
	if filepath.IsAbs(path) {
		return fmt.Errorf("absolute path not allowed: %q", path)
	}
	excludedPath := exclusionsPath()
	if err := os.MkdirAll(filepath.Dir(excludedPath), 0o700); err != nil {
		return err
	}
	data, err := os.ReadFile(excludedPath)
	if err != nil {
		data = []byte{}
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, line := range lines {
		if strings.TrimSpace(line) == path {
			return nil // already excluded
		}
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	data = append(data, path...)
	data = append(data, '\n')
	return os.WriteFile(excludedPath, data, 0o644)
}

// categorizePath determines the preference category for a file path.
func categorizePath(path string) string {
	lower := strings.ToLower(path)
	if strings.Contains(lower, "kde") || strings.Contains(lower, ".kde") {
		return "kde"
	}
	if strings.Contains(lower, "gtk-3.0") || strings.Contains(lower, "gtk-4.0") {
		return "desktop"
	}
	if strings.Contains(lower, ".bashrc") || strings.Contains(lower, ".zshrc") || strings.Contains(lower, ".profile") {
		return "shell"
	}
	if strings.Contains(lower, "code") && strings.Contains(lower, "settings.json") {
		return "app"
	}
	return "general"
}

// relativeToHome computes a relative path from home.
func relativeToHome(home, path string) string {
	if rel, err := filepath.Rel(home, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return filepath.Base(path)
}

func agentHome() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return os.Getenv("HOME")
}

func safePreferencePath(home, path string) bool {
	if home == "" || !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(home, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func sensitivePreferencePath(path string) bool {
	name := strings.ToLower(filepath.Base(path))
	for _, pattern := range syncwinContract.Collection.RejectedContentRules.SensitiveFilenames {
		if ok, err := filepath.Match(strings.ToLower(pattern), name); err == nil && ok {
			return true
		}
	}
	switch name {
	case ".netrc", ".pgpass", ".my.cnf":
		return true
	}
	return false
}

// secretSignatures maps the contract's secret pattern names to a detectable
// substring.
var secretSignatures = map[string]string{
	"aws_access_key_id": "AKIA",
	"github_token":      "ghp_",
	"slack_token":       "xoxb-",
	"stripe_live_key":   "sk_live_",
	"google_api_key":    "AIza",
	"pem_private_key":   "PRIVATE KEY",
}

// findSecret scans content for the secret patterns declared by the contract, in
// the contract's order, and returns the reason for the first match.
func findSecret(content string) string {
	for _, pattern := range syncwinContract.Collection.RejectedContentRules.SecretPatterns {
		signature, ok := secretSignatures[pattern]
		if !ok {
			continue
		}
		if strings.Contains(content, signature) {
			return pattern
		}
	}
	return ""
}

// hashContent computes a simple hash for change detection.
func hashContent(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}

// buildPreference reads a file and builds a preference payload.
func buildPreference(home, path, categoryOverride string) (preferencePayload, error) {
	if sensitivePreferencePath(path) {
		return preferencePayload{}, fmt.Errorf("sensitive filename rejected")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return preferencePayload{}, fmt.Errorf("stat file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return preferencePayload{}, fmt.Errorf("preference path is not a regular file")
	}
	if info.Size() > maxUploadFileBytes {
		return preferencePayload{}, fmt.Errorf("file exceeds size limit (%d > %d bytes)", info.Size(), maxUploadFileBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return preferencePayload{}, fmt.Errorf("read file: %w", err)
	}
	if len(data) == 0 {
		return preferencePayload{}, fmt.Errorf("empty file rejected")
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return preferencePayload{}, fmt.Errorf("binary file rejected")
	}
	content := string(data)
	if reason := findSecret(content); reason != "" {
		return preferencePayload{}, fmt.Errorf("secret detected: %s", reason)
	}
	category := categoryOverride
	if category == "" {
		category = categorizePath(path)
	}
	return preferencePayload{
		Category:     category,
		Filename:     filepath.Base(path),
		RelativePath: relativeToHome(home, path),
		Content:      content,
	}, nil
}

// scanPreferences returns changed payloads and hashes for all readable,
// explicitly selected files. It never mutates the state before upload succeeds.
func scanPreferences(paths []string, st *agentState) ([]preferencePayload, map[string]string) {
	home := agentHome()
	hashes := make(map[string]string)
	payloads := make([]preferencePayload, 0, len(paths))
	seen := make(map[string]bool)
	for _, path := range paths {
		payload, err := buildPreference(home, path, "")
		if err != nil || seen[payload.RelativePath] {
			continue
		}
		seen[payload.RelativePath] = true
		hash := hashContent(payload.Content)
		hashes[payload.RelativePath] = hash
		if st != nil && st.LastSyncHashes[payload.RelativePath] == hash {
			continue
		}
		payloads = append(payloads, payload)
	}
	return payloads, hashes
}

// collectPreferences collects preference files, skipping unchanged ones.
// The caller must commit hashes to state only after a successful server sync.
func collectPreferences(paths []string, st *agentState) []preferencePayload {
	payloads, _ := scanPreferences(paths, st)
	return payloads
}

func preferencePaths() []string {
	home := agentHome()
	candidates := append([]string(nil), syncwinContract.Collection.DefaultFiles...)
	if data, err := os.ReadFile(contract.ExpandPath(syncwinContract.Collection.ExtraAllowlistPath)); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			candidates = append(candidates, line)
		}
	}

	excluded := excludedPreferencePaths(home)
	paths := make([]string, 0, len(candidates))
	seen := make(map[string]bool)
	for _, candidate := range candidates {
		path := contract.ExpandPath(candidate)
		if !filepath.IsAbs(path) && home != "" {
			path = filepath.Join(home, path)
		}
		path = filepath.Clean(path)
		if !safePreferencePath(home, path) || seen[path] {
			continue
		}
		// Honor the excluded-files list written by the exclude_file command.
		// Without this the command reported success while the file kept syncing.
		if preferenceExcluded(relativeToHome(home, path), excluded) {
			continue
		}
		seen[path] = true
		paths = append(paths, path)
	}
	return paths
}

// excludedPreferencePaths reads the excluded-files list. Entries are
// home-relative and match either a file exactly or a directory prefix.
func excludedPreferencePaths(home string) []string {
	data, err := os.ReadFile(contract.ExpandPath(syncwinContract.Collection.ExcludedFilesPath))
	if err != nil {
		return nil
	}
	entries := make([]string, 0)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		entries = append(entries, filepath.ToSlash(filepath.Clean(line)))
	}
	return entries
}

func preferenceExcluded(rel string, excluded []string) bool {
	if rel == "" || rel == "." {
		return false
	}
	for _, entry := range excluded {
		if entry == "" || entry == "." {
			continue
		}
		if rel == entry || strings.HasPrefix(rel, entry+"/") {
			return true
		}
	}
	return false
}

func syncPreferences(serverURL, deviceID, deviceToken string, st *agentState) error {
	payloads, hashes := scanPreferences(preferencePaths(), st)
	if len(payloads) == 0 {
		keep := make(map[string]bool, len(hashes))
		for path := range hashes {
			keep[path] = true
		}
		st.pruneSyncHashes(keep)
		st.LastPreferenceSync = time.Now().UTC()
		st.save()
		return nil
	}

	responseBody, err := postJSONWithResponse(serverURL+"/api/devices/"+deviceID+"/sync", deviceToken, map[string]any{
		"device_token": deviceToken,
		"preferences":  payloads,
	})
	if err != nil {
		return err
	}
	var response preferenceSyncResponse
	if err := json.Unmarshal(responseBody, &response); err != nil {
		return fmt.Errorf("decode preference sync response: %w", err)
	}

	// Only files explicitly returned as saved may advance the local hash.
	keep := make(map[string]bool, len(hashes))
	for path := range hashes {
		keep[path] = true
	}
	st.pruneSyncHashes(keep)
	for _, saved := range response.Saved {
		if hash, ok := hashes[saved.RelativePath]; ok {
			st.LastSyncHashes[saved.RelativePath] = hash
		}
	}
	st.LastPreferenceSync = time.Now().UTC()
	st.save()
	log.Printf("preference sync completed candidates=%d saved=%d rejected=%d", len(payloads), len(response.Saved), len(response.Rejected))
	return nil
}

// systemInventoryRequest mirrors the server payload. A section that could not be
// collected is omitted entirely rather than sent empty, so a broken systemctl
// never erases the inventory the dashboard is currently showing.
type systemInventoryRequest struct {
	DeviceToken string                   `json:"device_token,omitempty"`
	Services    []collectors.ServiceUnit `json:"services,omitempty"`
	Ports       []collectors.OpenPort    `json:"ports,omitempty"`
	Users       *loginUsersSection       `json:"users,omitempty"`
	Network     *networkSection          `json:"network,omitempty"`
}

// networkSection is the slow-changing half of the network view: how the
// device reaches the network and who else is on the segment. The fast
// counters travel with the telemetry instead.
type networkSection struct {
	Topology collectors.NetworkTopology `json:"topology"`
	Firewall firewallState              `json:"firewall"`
}

// firewallState reports whether the host firewall is installed and running.
//
// The agent runs unprivileged, so the rules themselves are out of reach; the
// state of the unit is not, and "ufw is not running" is the fact an operator
// needs before asking why a port is exposed. A firewall that is not installed
// says so explicitly instead of looking like one that is idle.
type firewallState struct {
	UFW       string `json:"ufw"`
	Firewalld string `json:"firewalld"`
	Nftables  string `json:"nftables"`
}

// loginUsersSection is the remote-access view: the accounts a session may target
// plus whether access is enabled locally and which account is the default.
type loginUsersSection struct {
	Enabled     bool     `json:"enabled"`
	DefaultUser string   `json:"default_user,omitempty"`
	Logins      []string `json:"logins"`
}

// firewallFromServices reads the firewall state out of the unit list that was
// just collected. Reading the units is enough: the rules need root, the
// state does not, and a unit that is not in the list was never installed.
func firewallFromServices(services []collectors.ServiceUnit) firewallState {
	state := firewallState{UFW: "not installed", Firewalld: "not installed", Nftables: "not installed"}
	for _, unit := range services {
		switch unit.Name {
		case "ufw.service":
			state.UFW = firewallUnitState(unit)
		case "firewalld.service":
			state.Firewalld = firewallUnitState(unit)
		case "nftables.service":
			state.Nftables = firewallUnitState(unit)
		}
	}
	return state
}

// firewallUnitState turns a unit's active state into the three words the
// dashboard shows: active, inactive or failed.
func firewallUnitState(unit collectors.ServiceUnit) string {
	switch strings.ToLower(unit.ActiveState) {
	case "active":
		return "active"
	case "failed":
		return "failed"
	case "inactive", "":
		return "inactive"
	default:
		return strings.ToLower(unit.ActiveState)
	}
}

// syncSystemInventory collects and uploads the systemd unit list and the
// listening sockets. The two sections are collected independently: one failing
// tool must not cost the other section's upload.
func syncSystemInventory(serverURL, deviceID, deviceToken string, st *agentState) error {
	inventory := syncwinContract.SystemInventory
	req := systemInventoryRequest{DeviceToken: deviceToken}

	// A missing tool yields an empty slice with no error, which the server reads
	// as "this device reports no services". Only a real failure is an error.
	services, err := collectors.CollectServices(
		inventory.Services.States,
		inventory.Services.EnabledStates,
		syncwinContract.MaxServiceUnits(),
		syncwinContract.ServicesTimeout(),
	)
	if err != nil {
		log.Printf("systemd unit collection failed, keeping last inventory: %v", err)
	} else {
		req.Services = services
	}

	ports, err := collectors.CollectOpenPorts(
		inventory.Ports.ListeningStates,
		syncwinContract.MaxOpenPorts(),
		syncwinContract.PortsTimeout(),
	)
	if err != nil {
		log.Printf("listening port collection failed, keeping last inventory: %v", err)
	} else {
		req.Ports = ports
	}

	// The target-account list is reported even when access is disabled, so the
	// dashboard can show who could be chosen before the operator enables it.
	policy := loadLocalPolicy()
	logins := collectors.CollectLoginUsers(inventory.Users.MinUID, syncwinContract.MaxLoginUsers())
	names := make([]string, 0, len(logins))
	for _, u := range logins {
		names = append(names, u.Name)
	}
	req.Users = &loginUsersSection{
		Enabled:     remoteAccessAllowed(policy),
		DefaultUser: strings.TrimSpace(policy.SSHUser),
		Logins:      names,
	}

	// The network topology: gateway, resolvers, routes, neighbors, radio
	// quality and tunnels. It is read here, on the slow cadence, because it
	// changes on the order of minutes.
	ifaces := collectors.CollectNetwork()
	topology := collectors.CollectNetworkTopology(ifaces, collectors.TopologyLimits{
		MaxRoutes:    syncwinContract.MaxNetworkRoutes(),
		MaxNeighbors: syncwinContract.MaxNetworkNeighbors(),
		MaxWireless:  syncwinContract.MaxWirelessLinks(),
		MaxTunnels:   syncwinContract.MaxTunnelLinks(),
	})
	// Overlays are read after the LAN view because a failed overlay must not
	// cost the neighbors. Tailscale's local API is the only overlay an
	// unprivileged agent can describe today.
	topology.Overlays = collectors.CollectNetworkOverlays(ifaces, collectors.OverlayLimits{
		MaxNetworks: syncwinContract.MaxOverlayNetworks(),
		MaxPeers:    syncwinContract.MaxOverlayPeers(),
	})
	topology.CollectedAt = time.Now().UTC().Format(time.RFC3339)
	req.Network = &networkSection{
		Topology: topology,
		Firewall: firewallFromServices(services),
	}

	if req.Services == nil && req.Ports == nil && req.Users == nil && req.Network == nil {
		return fmt.Errorf("no system inventory section could be collected")
	}
	if err := postJSON(serverURL+"/api/devices/"+deviceID+"/system-inventory", deviceToken, req); err != nil {
		return err
	}
	st.LastSystemInventorySync = time.Now().UTC()
	st.save()
	log.Printf("system inventory sync completed services=%d ports=%d users=%d", len(req.Services), len(req.Ports), len(names))
	return nil
}

func sendAppInventory(serverURL, deviceID, deviceToken string, st *agentState, apps []collectors.AppInfo) error {
	if apps == nil {
		apps = []collectors.AppInfo{}
	}
	if err := postJSON(serverURL+"/api/devices/"+deviceID+"/apps", deviceToken, map[string]any{
		"device_token": deviceToken,
		"apps":         apps,
	}); err != nil {
		return err
	}
	st.LastAppInventorySync = time.Now().UTC()
	st.save()
	log.Printf("application inventory sync completed apps=%d", len(apps))
	return nil
}

func sendPendingUpdates(serverURL, deviceID, deviceToken string, report collectors.UpdateInventory) error {
	return postJSON(serverURL+"/api/devices/"+deviceID+"/updates", deviceToken, map[string]any{
		"device_token": deviceToken,
		"status":       report.Status,
		"checked_at":   report.CheckedAt,
		"message":      report.Message,
		"updates":      report.Updates,
	})
}
