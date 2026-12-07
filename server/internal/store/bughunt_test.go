package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// TestDeleteDeviceRemovesEveryDeviceScopedRow covers the tables a deleted
// device leaves behind. The DSN does not enable PRAGMA foreign_keys, so the
// two ON DELETE CASCADE clauses never ran, and every other device table had no
// reference at all: deleting a device removed its row while its synced save
// files and attachment blobs stayed on disk forever.
func TestDeleteDeviceRemovesEveryDeviceScopedRow(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	device, err := st.RegisterDevice("bughunt-pc", "user", "owner", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SavePreferenceBatch(device.ID, []PreferenceInput{{
		Category:     "saves",
		Filename:     "slot.sav",
		RelativePath: "Game/slot.sav",
		Content:      "c2VjcmV0",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDeviceAttachment(device.ID, "owner", "note.txt", "text/plain", "", []byte("blob")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.QueueCommand(device.ID, "lynis_audit", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendTelemetry(device.ID, []byte(`{"cpu_usage_percent":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendTelemetryDownsampled(TelemetryDownsampled{
		DeviceID: device.ID, Timestamp: timeText(now), Resolution: "1m", SampleCount: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordNetworkSample(ctx, device.ID, []NetworkIface{{Name: "eth0", Counted: true}}, now); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordProcessHistory(device.ID, ProcessHistory{
		IntervalSeconds: 60,
		Samples:         []ProcessHistorySample{{T: now.Unix(), Rows: []ProcessHistoryPoint{{PID: 1, Name: "init"}}}},
		Events:          []ProcessHistoryEvent{{T: now.Unix(), Type: "started", PID: 1, Name: "init"}},
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertStorageDaily(device.ID, []DiskPartition{{Mount: "/", TotalBytes: 100, UsedBytes: 50, FreeBytes: 50, UsedPercent: 50}}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSecurityAudit(device.ID, "owner", `{"hardening_index":70}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDeviceNote(device.ID, "owner", "note"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartRemoteSession(ctx, device.ID, "owner", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendDeviceLogs(device.ID, "owner", []DeviceLog{{
		Timestamp: timeText(now), Level: "info", Source: "test", Message: "line",
	}}); err != nil {
		t.Fatal(err)
	}

	if err := st.DeleteDevice(device.ID); err != nil {
		t.Fatalf("DeleteDevice: %v", err)
	}

	tables := []string{
		"files",
		"commands",
		"telemetry_raw",
		"telemetry_downsampled",
		"storage_daily",
		"network_history",
		"process_history",
		"process_events",
		"device_notes",
		"device_attachments",
		"security_audits",
		"remote_sessions",
		"device_logs",
	}
	for _, table := range tables {
		var count int
		if err := st.db.QueryRow("SELECT COUNT(*) FROM "+table+" WHERE device_id = ?", device.ID).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("%s still holds %d row(s) for the deleted device", table, count)
		}
	}

	var devices int
	if err := st.db.QueryRow("SELECT COUNT(*) FROM devices WHERE id = ?", device.ID).Scan(&devices); err != nil {
		t.Fatal(err)
	}
	if devices != 0 {
		t.Errorf("devices still holds the deleted device")
	}
}

// TestSeriesNetRatesHonoursCounted covers the chart and downsample paths.
// Container plumbing is reported so it can be seen, but summing it counts the
// same bytes once per veth, once per bridge and again on docker0.
func TestSeriesNetRatesHonoursCounted(t *testing.T) {
	ifaces := []NetworkIface{
		{Name: "enp3s0", Counted: true, RXRate: 1000, TXRate: 100},
		{Name: "veth1234", Counted: false, RXRate: 1000, TXRate: 100},
		{Name: "br-abc123", Counted: false, RXRate: 1000, TXRate: 100},
		{Name: "docker0", Counted: false, RXRate: 1000, TXRate: 100},
	}

	rx, tx := seriesNetRates(ifaces)
	if rx == nil || tx == nil {
		t.Fatal("seriesNetRates returned nil for a non-empty list")
	}
	if *rx != 1000 || *tx != 100 {
		t.Errorf("series rates = %v/%v, want 1000/100", *rx, *tx)
	}

	payload, err := json.Marshal(HardwareStats{NetworkIFaces: ifaces})
	if err != nil {
		t.Fatal(err)
	}
	sample := parseRawPayload(payload, time.Now())
	if sample == nil {
		t.Fatal("parseRawPayload rejected its own payload")
	}
	if sample.NetRX != 1000 || sample.NetTX != 100 {
		t.Errorf("downsampled rates = %v/%v, want 1000/100", sample.NetRX, sample.NetTX)
	}
}

// TestSeriesNetRatesKeepsLegacyPayloads checks the fallback for rows stored
// before the counted flag existed: no interface sets it, so the historical
// name filter is the only thing that can keep the chart from going blank.
func TestSeriesNetRatesKeepsLegacyPayloads(t *testing.T) {
	ifaces := []NetworkIface{
		{Name: "enp3s0", RXRate: 400, TXRate: 40},
		{Name: "docker0", RXRate: 400, TXRate: 40},
	}
	rx, _ := seriesNetRates(ifaces)
	if rx == nil || *rx != 400 {
		t.Fatalf("legacy series rate = %v, want 400", *rx)
	}
}

func TestGetDownsampledRangeKeepsTheNewestRows(t *testing.T) {
	st := newTestStore(t)
	device, err := st.RegisterDevice("history-pc", "user", "owner", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Minute)
	total := maxTelemetryRows + 1000
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < total; i++ {
		ts := now.Add(-time.Duration(total-1-i) * time.Minute)
		if _, execErr := tx.Exec(
			`INSERT INTO telemetry_downsampled
			 (device_id, timestamp, resolution, cpu_avg, cpu_min, cpu_max, mem_avg, mem_min, mem_max, net_rx_avg, net_tx_avg, temp_avg, temp_max, power_avg, sample_count)
			 VALUES (?, ?, '1m', 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1)`,
			device.ID, timeText(ts),
		); execErr != nil {
			_ = tx.Rollback()
			t.Fatal(execErr)
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}

	points, err := st.GetDownsampledRange(device.ID, "1m", now.Add(-time.Duration(total)*time.Minute), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != maxTelemetryRows {
		t.Fatalf("points = %d, want the %d-row cap", len(points), maxTelemetryRows)
	}
	newest, err := time.Parse(time.RFC3339, points[len(points)-1].Timestamp)
	if err != nil {
		t.Fatal(err)
	}
	if !newest.Equal(now) {
		t.Errorf("newest point = %s, want %s: the cap kept the oldest slice", newest, now)
	}
}

func TestGetTelemetryHistoryRawKeepsTheNewestRows(t *testing.T) {
	st := newTestStore(t)
	device, err := st.RegisterDevice("raw-pc", "user", "owner", "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	total := maxTelemetryRows + 10
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < total; i++ {
		if _, execErr := tx.Exec(
			"INSERT INTO telemetry_raw (device_id, payload, received_at) VALUES (?, '{\"cpu_usage_percent\":1}', ?)",
			device.ID, timeText(now),
		); execErr != nil {
			_ = tx.Rollback()
			t.Fatal(execErr)
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		t.Fatal(commitErr)
	}

	points, err := st.GetTelemetryHistoryRaw(device.ID, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != maxTelemetryRows {
		t.Fatalf("points = %d, want the %d-row cap", len(points), maxTelemetryRows)
	}
	last := points[len(points)-1]["received_at"]
	if last == nil {
		t.Fatal("last point has no received_at")
	}
}

func TestDuplicateFingerprintMarksTheOtherDevice(t *testing.T) {
	st := newTestStore(t)
	first, err := st.RegisterDevice("dup-a", "user", "owner", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.RegisterDevice("dup-b", "user", "owner", "")
	if err != nil {
		t.Fatal(err)
	}

	if _, markErr := st.UpdateHardwareStats(first.ID, HardwareStats{HardwareFingerprint: "fp-1"}); markErr != nil {
		t.Fatal(markErr)
	}
	if _, markErr := st.UpdateHardwareStats(second.ID, HardwareStats{HardwareFingerprint: "fp-1"}); markErr != nil {
		t.Fatal(markErr)
	}

	flagged, err := st.GetDevice(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if flagged.Status != "duplicate" {
		t.Fatalf("status = %q, want duplicate (detection was dead code: TEXT was scanned into time.Time)", flagged.Status)
	}
	if flagged.LastError == "" {
		t.Fatal("duplicate device has no explanation attached")
	}
}

func TestSecurityAuditCreatedAtIsRFC3339(t *testing.T) {
	st := newTestStore(t)
	device, err := st.RegisterDevice("audit-pc", "user", "owner", "")
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC().Add(-time.Second)
	if _, saveErr := st.SaveSecurityAudit(device.ID, "owner", `{"hardening_index":70}`); saveErr != nil {
		t.Fatal(saveErr)
	}
	audits, err := st.GetSecurityAudits(device.ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 {
		t.Fatalf("audits = %d, want 1", len(audits))
	}
	created, err := time.Parse(time.RFC3339, audits[0].CreatedAt)
	if err != nil {
		t.Fatalf("created_at %q is not RFC3339: %v", audits[0].CreatedAt, err)
	}
	if created.Before(before) || created.After(time.Now().UTC().Add(time.Second)) {
		t.Fatalf("created_at = %s, want about now", created)
	}
}
