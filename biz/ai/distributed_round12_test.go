package ai

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oagentkit/queue/sqlqueue"
	"github.com/oekit/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

type miniPubSubRedis struct {
	ln     net.Listener
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	subs   map[string]map[net.Conn]*sync.Mutex
	closed bool
}

func startMiniPubSubRedis(t *testing.T) *miniPubSubRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &miniPubSubRedis{
		ln:    ln,
		conns: make(map[net.Conn]struct{}),
		subs:  make(map[string]map[net.Conn]*sync.Mutex),
	}
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				_ = c.Close()
				return
			}
			s.conns[c] = struct{}{}
			s.mu.Unlock()
			go s.serve(c)
		}
	}()
	t.Cleanup(func() {
		s.mu.Lock()
		s.closed = true
		for c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		_ = ln.Close()
	})
	return s
}

func (s *miniPubSubRedis) Addr() string { return s.ln.Addr().String() }

// DropAllConns simulates a transient Redis restart by severing all active TCP connections.
func (s *miniPubSubRedis) DropAllConns() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		_ = c.Close()
		delete(s.conns, c)
	}
	s.subs = make(map[string]map[net.Conn]*sync.Mutex)
}

func (s *miniPubSubRedis) serve(c net.Conn) {
	wmu := &sync.Mutex{}
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		for ch, m := range s.subs {
			delete(m, c)
			if len(m) == 0 {
				delete(s.subs, ch)
			}
		}
		s.mu.Unlock()
		_ = c.Close()
	}()
	r := bufio.NewReader(c)
	subCount := 0
	for {
		args, err := readMiniRESP(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			wmu.Lock()
			_, _ = fmt.Fprintf(c, "-ERR unknown command 'HELLO'\r\n")
			wmu.Unlock()
		case "PING", "CLIENT", "SELECT":
			wmu.Lock()
			_, _ = fmt.Fprintf(c, "+OK\r\n")
			wmu.Unlock()
		case "SUBSCRIBE":
			wmu.Lock()
			for _, ch := range args[1:] {
				s.mu.Lock()
				if s.subs[ch] == nil {
					s.subs[ch] = make(map[net.Conn]*sync.Mutex)
				}
				s.subs[ch][c] = wmu
				s.mu.Unlock()
				subCount++
				_, _ = fmt.Fprintf(c, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, subCount)
			}
			wmu.Unlock()
		case "PUBLISH":
			ch, payload := args[1], args[2]
			s.mu.Lock()
			conns := make([]net.Conn, 0, len(s.subs[ch]))
			mus := make([]*sync.Mutex, 0, len(s.subs[ch]))
			for tc, tm := range s.subs[ch] {
				conns = append(conns, tc)
				mus = append(mus, tm)
			}
			s.mu.Unlock()
			for i, tc := range conns {
				mus[i].Lock()
				_, _ = fmt.Fprintf(tc, "*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
				mus[i].Unlock()
			}
			wmu.Lock()
			_, _ = fmt.Fprintf(c, ":%d\r\n", len(conns))
			wmu.Unlock()
		case "QUIT":
			return
		}
	}
}

func readMiniRESP(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("bad array")
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		l, err := strconv.Atoi(strings.TrimRight(hdr, "\r\n")[1:])
		if err != nil || l < 0 || l > 16<<20 {
			return nil, fmt.Errorf("bad bulk")
		}
		buf := make([]byte, l+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:l]))
	}
	return args, nil
}

func TestRedisSSEEventBusAutoReconnectsAfterBrokerRestart(t *testing.T) {
	_ = observability.Default()
	srv := startMiniPubSubRedis(t)

	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	defer func() { _ = client.Close() }()

	bus := NewRedisSSEEventBus(client, "rb:test:auto-reconnect")
	bus.initialBackoff = 20 * time.Millisecond
	var (
		subCount atomic.Int32
		firstPS  atomic.Pointer[redis.PubSub]
	)
	bus.subscribeFn = func(ctx context.Context) *redis.PubSub {
		n := subCount.Add(1)
		ps := client.Subscribe(ctx, bus.subCh)
		if n == 1 {
			firstPS.Store(ps)
		}
		return ps
	}
	defer func() { _ = bus.Close() }()

	var received atomic.Int32
	gotSecond := make(chan CrossReplicaEvent, 1)
	if err := bus.Subscribe(context.Background(), func(ev CrossReplicaEvent) {
		if received.Add(1) >= 2 {
			select {
			case gotSecond <- ev:
			default:
			}
		}
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	ctx := context.Background()
	if err := bus.Publish(ctx, CrossReplicaEvent{OriginReplica: "pod-a", Seq: 1, EventType: "step.1"}); err != nil {
		t.Fatalf("Publish 1: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for received.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if received.Load() < 1 {
		t.Fatalf("expected first event before simulated restart")
	}

	// Close the first PubSub right after Event 1 is delivered so the outer reconnect loop
	// must re-subscribe and increment rainbow_bridge_sse_reconnects_total before Event 2 arrives.
	if ps1 := firstPS.Load(); ps1 != nil {
		_ = ps1.Close()
	}
	time.Sleep(80 * time.Millisecond)
	if subCount.Load() < 2 {
		t.Fatalf("expected outer reconnect loop to re-subscribe (subCount>=2), got %d", subCount.Load())
	}

	// Wait for reconnected subscriber to receive Event 2.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = bus.Publish(ctx, CrossReplicaEvent{OriginReplica: "pod-a", Seq: 2, EventType: "step.after-restart"})
		select {
		case ev := <-gotSecond:
			if ev.Seq != 2 {
				t.Fatalf("expected Seq=2 after auto-reconnect, got %+v", ev)
			}
			goto verifyMetric
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for RedisSSEEventBus auto-reconnect delivery")

verifyMetric:
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	var reconn float64
	for _, f := range families {
		if f.GetName() == "rainbow_bridge_sse_reconnects_total" && len(f.GetMetric()) > 0 {
			reconn = f.GetMetric()[0].GetCounter().GetValue()
		}
	}
	if reconn < 1 {
		t.Fatalf("expected rainbow_bridge_sse_reconnects_total >= 1, got %v", reconn)
	}
}

func TestQueueHealthCheckerDetectsDeadLetterBacklog(t *testing.T) {
	dbPath := t.TempDir() + "/health.db"
	db := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, db)

	cfg := &appconfig.Config{
		Server:  appconfig.ServerConfig{Address: "127.0.0.1:0"},
		Storage: appconfig.StorageConfig{Type: "local"},
	}
	svc := service.NewService(db, nil, "", cfg)
	ledger, err := audit.NewLedger(db)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	svc.SetAuditLedger(ledger)

	eng, err := NewEngine(context.Background(), EngineDependencies{
		DB:          db,
		Service:     svc,
		AuditLedger: ledger,
		Config:      appconfig.AIConfig{Enabled: true, QueueWorkers: 1},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close(context.Background()) }()

	checker := eng.QueueHealthChecker()
	if checker == nil {
		t.Fatalf("expected non-nil QueueHealthChecker")
	}
	if err := checker(context.Background()); err != nil {
		t.Fatalf("expected healthy queue with 0 dead letters, got %v", err)
	}

	// Insert 51 dead-letter items to trip the backlog alert (> 50).
	for i := 0; i < 51; i++ {
		if err := db.Exec("INSERT INTO "+workflowQueueTable+" (task_id, status, created_at, attempts) VALUES (?, ?, 0, 6)",
			fmt.Sprintf("task-dlq-%03d", i), sqlqueue.StatusDeadLetter).Error; err != nil {
			t.Fatalf("insert dlq %d: %v", i, err)
		}
	}
	if err := checker(context.Background()); err == nil {
		t.Fatalf("expected unhealthy error when dead-letter backlog > 50")
	} else if errors.Is(err, nil) {
		t.Fatalf("unexpected err: %v", err)
	}
}
