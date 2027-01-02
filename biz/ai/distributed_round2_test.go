package ai

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oekit/pkg/errors"
)

func TestCrossReplicaSSEPubSubFanoutAndDedup(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sse_fanout.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)

	broker := NewInMemoryClusterBus()
	podA, _, _ := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())
	podB, _, _ := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())

	if podA.Status().EventBusMode != "in-memory-cluster" || podB.Status().EventBusMode != "in-memory-cluster" {
		t.Fatalf("expected event_bus_mode=in-memory-cluster: A=%+v B=%+v", podA.Status(), podB.Status())
	}

	// Open live SSE subscriber on Pod B (simulating a browser connected to Pod B).
	subB, unsubB := podB.sseHub.Subscribe()
	defer unsubB()

	// Emit events on Pod A.
	podA.publishKernelEvent("run-fanout-1", "step.started", map[string]any{"step": "collect_diff", "secret": "sk-secret12345"})
	podA.publishKernelEvent("run-fanout-1", "step.finished", map[string]any{"step": "collect_diff", "status": "succeeded"})

	// Wait for Pod B to receive both cross-replica events in monotonic order.
	received := make([]uint64, 0, 2)
	var firstData string
	deadline := time.After(2 * time.Second)
	for len(received) < 2 {
		select {
		case ev := <-subB:
			received = append(received, ev.ID)
			if len(received) == 1 {
				firstData = ev.Data
			}
		case <-deadline:
			t.Fatalf("timed out waiting for Pod B to receive Pod A's SSE events (got %d)", len(received))
		}
	}
	if received[0] == 0 || received[1] <= received[0] {
		t.Fatalf("expected strictly increasing monotonic DB cursors on Pod B, got %v", received)
	}
	if !strings.Contains(firstData, podA.replicaID) {
		t.Fatalf("expected payload to identify origin replica %q, got %s", podA.replicaID, firstData)
	}

	// Duplicate Pub/Sub delivery must be deduplicated and NOT emitted twice on Pod B.
	podB.handleRemoteSSEEvent(CrossReplicaEvent{
		OriginReplica: podA.replicaID,
		Seq:           received[0],
		RunID:         "run-fanout-1",
		EventType:     "step.started",
		Data:          firstData,
	})
	// Self-echo with podB's own replica ID must also be ignored.
	podB.handleRemoteSSEEvent(CrossReplicaEvent{
		OriginReplica: podB.replicaID,
		Seq:           received[1] + 100,
		RunID:         "run-fanout-1",
		EventType:     "self.echo",
		Data:          `{}`,
	})
	select {
	case unexpected := <-subB:
		t.Fatalf("expected duplicate/self-echo event to be deduplicated, got %+v", unexpected)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestCrossReplicaSSERedisCursorReplayAcrossRestartAndPartition(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sse_replay.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)

	broker := NewInMemoryClusterBus()
	podA, _, _ := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())

	// Simulate a Pub/Sub network partition while DB remains reachable.
	broker.SetPartitioned(true)
	subA, unsubA := podA.sseHub.Subscribe()
	defer unsubA()

	podA.publishKernelEvent("run-part-1", "step.1", map[string]any{"n": 1})
	podA.publishKernelEvent("run-part-1", "step.2", map[string]any{"n": 2})
	podA.publishKernelEvent("run-part-1", "step.3", map[string]any{"n": 3})

	// Local Pod A still received all 3 events despite broker outage.
	localIDs := make([]uint64, 0, 3)
	for i := 0; i < 3; i++ {
		select {
		case ev := <-subA:
			localIDs = append(localIDs, ev.ID)
		case <-time.After(time.Second):
			t.Fatalf("expected local emit even under PubSub partition")
		}
	}
	if len(localIDs) != 3 || localIDs[1] != localIDs[0]+1 || localIDs[2] != localIDs[1]+1 {
		t.Fatalf("unexpected local DB cursors: %v", localIDs)
	}

	// Brand-new Pod C (empty in-memory replay buffer, simulating pod failover/restart).
	podC, _, _ := buildReplicaEngine(t, openSharedSQLiteDB(t, dbPath))
	replayed := podC.replaySSEEvents(context.Background(), localIDs[0])
	if len(replayed) != 2 {
		t.Fatalf("expected 2 replayed events after cursor %d on fresh Pod C, got %d (%+v)", localIDs[0], len(replayed), replayed)
	}
	if replayed[0].ID != localIDs[1] || replayed[1].ID != localIDs[2] {
		t.Fatalf("expected exact cursor sequence [%d, %d], got [%d, %d]", localIDs[1], localIDs[2], replayed[0].ID, replayed[1].ID)
	}

	// Validate PG LISTEN/NOTIFY channel identifier guard rejects injection payloads.
	if _, err := NewPGNotifySSEEventBus("postgres://localhost/db", "rb; DROP TABLE users"); err == nil {
		t.Fatalf("expected invalid postgres channel identifier to be rejected")
	} else if errors.Is(err, nil) {
		t.Fatalf("unexpected error: %v", err)
	}
	if bus, err := NewPGNotifySSEEventBus("postgres://localhost/db", "rb_ai_events"); err != nil || bus.Mode() != "pg-listen-notify" {
		t.Fatalf("expected valid pg notify bus, got bus=%v err=%v", bus, err)
	}
}
