package docker

import (
	"testing"
	"time"
)

func TestQueueScopesResultsToDevice(t *testing.T) {
	q := NewQueue(time.Minute)
	id := q.EnqueueForDevice("device-a", "list", "", "")

	q.StoreResult(&Response{DeviceID: "device-b", RequestID: id, Status: "completed"})
	if got := q.GetAndConsumeResult("device-a", id); got != nil {
		t.Fatalf("result from another device was accepted: %#v", got)
	}

	q.StoreResult(&Response{DeviceID: "device-a", RequestID: id, Status: "completed"})
	if got := q.GetAndConsumeResult("device-b", id); got != nil {
		t.Fatalf("result was visible to another device: %#v", got)
	}
	if got := q.GetAndConsumeResult("device-a", id); got == nil || got.Status != "completed" {
		t.Fatalf("expected result for owning device, got %#v", got)
	}
}

// The result handler needs to know whether a completed result is a container
// list before it can refresh the cached snapshot. The type must therefore
// survive from enqueue until the result is consumed.
func TestQueueRemembersRequestType(t *testing.T) {
	q := NewQueue(time.Minute)
	id := q.EnqueueForDevice("device-a", "list", "", "")

	if got := q.RequestType(id); got != "list" {
		t.Fatalf("type before result = %q, want list", got)
	}

	q.StoreResult(&Response{DeviceID: "device-a", RequestID: id, Status: "completed"})
	if got := q.RequestType(id); got != "list" {
		t.Fatalf("type after result but before consumption = %q, want list", got)
	}

	q.GetAndConsumeResult("device-a", id)
	if got := q.RequestType(id); got != "" {
		t.Fatalf("type after consumption = %q, want empty", got)
	}
}

// A slow docker operation outlives the pending-request TTL. The queue used to
// sweep the owner/type metadata at 2*ttl (60s by default), after which
// StoreResult silently discarded the agent's answer and the dashboard polled a
// completed image pull until its deadline and reported a failure.
func TestQueueAcceptsResultsAfterThePendingTTL(t *testing.T) {
	q := NewQueue(10 * time.Millisecond)
	id := q.EnqueueForDevice("device-a", "image_pull", "nginx:latest", "")
	q.DequeueAll("device-a") // the agent picked the request up

	time.Sleep(50 * time.Millisecond) // five pending TTLs later, well past 2*ttl
	q.Cleanup()

	q.StoreResult(&Response{DeviceID: "device-a", RequestID: id, Status: "completed", Message: "pulled"})
	got := q.GetAndConsumeResult("device-a", id)
	if got == nil {
		t.Fatal("a result that arrived after the pending TTL was dropped")
	}
	if got.Status != "completed" || got.Message != "pulled" {
		t.Fatalf("result = %#v, want the agent's completed answer", got)
	}
	if q.RequestType(id) != "" {
		t.Fatal("consuming a late result must still release its metadata")
	}
}
