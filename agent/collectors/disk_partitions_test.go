package collectors

import (
	"syscall"
	"testing"
)

// A stock ext4 keeps 5% of its blocks for root. Those blocks are free but not
// available, and the dashboard shows both, so counting them as used inflated
// every partition's used_percent (and made used+free+reserved exceed total).
func TestPartitionUsageSeparatesFreeFromAvailable(t *testing.T) {
	stat := syscall.Statfs_t{
		Blocks: 100,
		Bfree:  50, // 50 blocks free
		Bavail: 45, // 45 of them usable by a normal process
		Bsize:  4096,
	}
	total, used, free, avail, reserved, percent := partitionUsage(stat)

	if total != 100*4096 {
		t.Errorf("total = %d, want %d", total, 100*4096)
	}
	if used != 50*4096 {
		t.Errorf("used = %d, want %d (df's used, not total-available)", used, 50*4096)
	}
	if free != 50*4096 {
		t.Errorf("free = %d, want %d", free, 50*4096)
	}
	if avail != 45*4096 {
		t.Errorf("avail = %d, want %d", avail, 45*4096)
	}
	if reserved != 5*4096 {
		t.Errorf("reserved = %d, want %d", reserved, 5*4096)
	}
	if used+free != total {
		t.Errorf("used+free = %d, want the %d-byte total", used+free, total)
	}
	if avail+reserved != free {
		t.Errorf("avail+reserved = %d, want free %d", avail+reserved, free)
	}
	if percent != 50 {
		t.Errorf("used_percent = %v, want 50", percent)
	}
}

func TestPartitionUsageHandlesEmptyFilesystem(t *testing.T) {
	total, used, free, _, _, percent := partitionUsage(syscall.Statfs_t{Bsize: 4096})
	if total != 0 || used != 0 || free != 0 || percent != 0 {
		t.Fatalf("empty statfs = total %d used %d free %d percent %v, want zeros", total, used, free, percent)
	}
}

func TestCollectDiskPartitionsAccountsForEveryBlock(t *testing.T) {
	parts := CollectDiskPartitions()
	if len(parts) == 0 {
		t.Skip("no eligible filesystem in this environment")
	}
	for _, p := range parts {
		if p.UsedBytes+p.FreeBytes != p.TotalBytes {
			t.Errorf("mount %q: used %d + free %d != total %d", p.Mount, p.UsedBytes, p.FreeBytes, p.TotalBytes)
		}
		if p.AvailBytes+p.ReservedBytes != p.FreeBytes {
			t.Errorf("mount %q: avail %d + reserved %d != free %d", p.Mount, p.AvailBytes, p.ReservedBytes, p.FreeBytes)
		}
	}
}

// The dashboard showed one row per mount point, so an ext4 system reported the
// same device once for /, /home, /root, /srv and every other directory on it.
// Each filesystem must appear exactly once.
func TestCollectDiskPartitionsDedupesByDevice(t *testing.T) {
	parts := CollectDiskPartitions()
	if len(parts) == 0 {
		t.Skip("no eligible filesystem in this environment")
	}

	seen := map[string]string{}
	for _, p := range parts {
		if p.TotalBytes == 0 {
			t.Errorf("mount %q reported zero total bytes", p.Mount)
		}
		if p.UsedPercent < 0 || p.UsedPercent > 100 {
			t.Errorf("mount %q used_percent = %v, outside 0-100", p.Mount, p.UsedPercent)
		}
		if p.Device == "" {
			continue // btrfs subvolumes legitimately share a device
		}
		if first, dup := seen[p.Device]; dup {
			t.Errorf("device %s reported twice: mount %q and %q", p.Device, first, p.Mount)
			continue
		}
		seen[p.Device] = p.Mount
	}
}
