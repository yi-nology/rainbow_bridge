package ai

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/errors"
	"github.com/redis/go-redis/v9"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
)

var pgChannelIdentRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)

// CrossReplicaEvent carries a persisted AI/Workflow SSE event across Rainbow Bridge replicas.
// Seq matches the shared ai_workflow_event.id cursor so reconnecting browsers receive
// gap-free replay regardless of which replica handles the HTTP connection.
type CrossReplicaEvent struct {
	OriginReplica string    `json:"origin_replica"`
	Seq           uint64    `json:"seq"`
	RunID         string    `json:"run_id,omitempty"`
	EventType     string    `json:"event_type"`
	Data          string    `json:"data"`
	CreatedAt     time.Time `json:"created_at"`
}

// SSEEventBus fans out persisted SSE events across replicas.
type SSEEventBus interface {
	Publish(ctx context.Context, ev CrossReplicaEvent) error
	Subscribe(ctx context.Context, handler func(CrossReplicaEvent)) error
	Mode() string
	Close() error
}

// --- Redis Pub/Sub Implementation ---

// RedisSSEEventBus distributes AI/Workflow SSE events via Redis Pub/Sub with
// automatic exponential-backoff reconnection on transient Redis restarts.
type RedisSSEEventBus struct {
	client         *redis.Client
	label          string
	subCh          string
	subscribeFn    func(ctx context.Context) *redis.PubSub
	initialBackoff time.Duration

	mu     sync.Mutex
	pubsub *redis.PubSub
	cancel context.CancelFunc
	closed bool
	done   chan struct{}
}

var _ SSEEventBus = (*RedisSSEEventBus)(nil)

// NewRedisSSEEventBus builds a Redis-backed SSE fan-out bus.
func NewRedisSSEEventBus(client *redis.Client, channel string) *RedisSSEEventBus {
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = "rb:ai:events"
	}
	return &RedisSSEEventBus{
		client:         client,
		label:          "redis-pubsub",
		subCh:          ch,
		done:           make(chan struct{}),
		initialBackoff: 200 * time.Millisecond,
	}
}

func (b *RedisSSEEventBus) Mode() string { return b.label }

func (b *RedisSSEEventBus) Publish(ctx context.Context, ev CrossReplicaEvent) error {
	if b == nil || b.client == nil {
		return nil
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return errors.Wrap(err, "marshal cross-replica sse event")
	}
	pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return b.client.Publish(pubCtx, b.subCh, raw).Err()
}

func (b *RedisSSEEventBus) openPubSub(ctx context.Context) *redis.PubSub {
	if b.subscribeFn != nil {
		return b.subscribeFn(ctx)
	}
	return b.client.Subscribe(ctx, b.subCh)
}

func (b *RedisSSEEventBus) Subscribe(ctx context.Context, handler func(CrossReplicaEvent)) error {
	if b == nil || (b.client == nil && b.subscribeFn == nil) || handler == nil {
		return nil
	}
	subCtx, cancel := context.WithCancel(ctx)
	ps := b.openPubSub(subCtx)
	if _, err := ps.Receive(subCtx); err != nil {
		cancel()
		_ = ps.Close()
		return errors.Wrap(err, "subscribe redis ai sse channel", "channel", b.subCh)
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		cancel()
		_ = ps.Close()
		return nil
	}
	b.pubsub = ps
	b.cancel = cancel
	backoff := b.initialBackoff
	b.mu.Unlock()
	if backoff <= 0 {
		backoff = 200 * time.Millisecond
	}

	async.GoSafe(func() {
		defer close(b.done)
		defer func() {
			b.mu.Lock()
			active := b.pubsub
			b.pubsub = nil
			b.mu.Unlock()
			if active != nil {
				_ = active.Close()
			}
		}()

		curPS := ps
		for {
			msgCh := curPS.Channel()
			disconnected := false
			for !disconnected {
				select {
				case <-subCtx.Done():
					return
				case msg, ok := <-msgCh:
					if !ok {
						disconnected = true
						continue
					}
					var ev CrossReplicaEvent
					if err := json.Unmarshal([]byte(msg.Payload), &ev); err != nil {
						continue
					}
					handler(ev)
				}
			}

			// Reconnect loop with bounded exponential backoff on transient Redis restart.
			_ = curPS.Close()
			logx.Delegating("ai/pubsub").Warn("redis sse channel disconnected, attempting reconnect", "channel", b.subCh)
			for {
				select {
				case <-subCtx.Done():
					return
				case <-time.After(backoff):
				}
				observability.Default().SSEReconnectsTotal.Inc()
				nextPS := b.openPubSub(subCtx)
				if _, err := nextPS.Receive(subCtx); err != nil {
					_ = nextPS.Close()
					if backoff < 3*time.Second {
						backoff *= 2
					}
					continue
				}
				b.mu.Lock()
				if b.closed {
					b.mu.Unlock()
					_ = nextPS.Close()
					return
				}
				b.pubsub = nextPS
				b.mu.Unlock()
				curPS = nextPS
				backoff = 200 * time.Millisecond
				logx.Delegating("ai/pubsub").Info("redis sse channel reconnected", "channel", b.subCh)
				break
			}
		}
	})
	return nil
}

func (b *RedisSSEEventBus) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	cancel := b.cancel
	ps := b.pubsub
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ps != nil {
		_ = ps.Close()
	}
	if cancel != nil {
		select {
		case <-b.done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// --- PostgreSQL LISTEN/NOTIFY Implementation ---

// PGNotifySSEEventBus distributes AI/Workflow SSE events via PostgreSQL LISTEN/NOTIFY
// so multi-replica Postgres deployments work without requiring Redis.
type PGNotifySSEEventBus struct {
	dsn     string
	channel string

	mu     sync.Mutex
	conn   *pgx.Conn
	cancel context.CancelFunc
	closed bool
	done   chan struct{}
}

var _ SSEEventBus = (*PGNotifySSEEventBus)(nil)

// NewPGNotifySSEEventBus creates a PostgreSQL LISTEN/NOTIFY bus for a validated identifier channel.
func NewPGNotifySSEEventBus(dsn, channel string) (*PGNotifySSEEventBus, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, errors.New("pg notify bus requires non-empty dsn")
	}
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = "rb_ai_events"
	}
	if !pgChannelIdentRe.MatchString(ch) {
		return nil, errors.Newf("invalid postgres notify channel identifier %q", ch)
	}
	return &PGNotifySSEEventBus{
		dsn:     dsn,
		channel: ch,
		done:    make(chan struct{}),
	}, nil
}

func (b *PGNotifySSEEventBus) Mode() string { return "pg-listen-notify" }

func (b *PGNotifySSEEventBus) Publish(ctx context.Context, ev CrossReplicaEvent) error {
	if b == nil {
		return nil
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return errors.Wrap(err, "marshal pg notify event")
	}
	pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := pgx.Connect(pubCtx, b.dsn)
	if err != nil {
		return errors.Wrap(err, "connect pg for notify")
	}
	defer func() { _ = conn.Close(context.Background()) }()
	_, err = conn.Exec(pubCtx, "SELECT pg_notify($1, $2)", b.channel, string(raw))
	return err
}

func (b *PGNotifySSEEventBus) Subscribe(ctx context.Context, handler func(CrossReplicaEvent)) error {
	if b == nil || handler == nil {
		return nil
	}
	subCtx, cancel := context.WithCancel(ctx)
	conn, err := pgx.Connect(subCtx, b.dsn)
	if err != nil {
		cancel()
		return errors.Wrap(err, "connect pg for listen")
	}
	// Channel name is strictly validated against pgChannelIdentRe in NewPGNotifySSEEventBus.
	if _, err := conn.Exec(subCtx, "LISTEN "+b.channel); err != nil {
		_ = conn.Close(context.Background())
		cancel()
		return errors.Wrap(err, "exec pg listen", "channel", b.channel)
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = conn.Close(context.Background())
		cancel()
		return nil
	}
	b.conn = conn
	b.cancel = cancel
	b.mu.Unlock()

	async.GoSafe(func() {
		defer close(b.done)
		defer func() { _ = conn.Close(context.Background()) }()
		backoff := 200 * time.Millisecond
		for {
			n, waitErr := conn.WaitForNotification(subCtx)
			if waitErr != nil {
				if subCtx.Err() != nil {
					return
				}
				// Reconnect loop on transient PG disconnect.
				select {
				case <-subCtx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 3*time.Second {
					backoff *= 2
				}
				newConn, reconnErr := pgx.Connect(subCtx, b.dsn)
				if reconnErr != nil {
					continue
				}
				if _, listenErr := newConn.Exec(subCtx, "LISTEN "+b.channel); listenErr != nil {
					_ = newConn.Close(context.Background())
					continue
				}
				_ = conn.Close(context.Background())
				conn = newConn
				backoff = 200 * time.Millisecond
				b.mu.Lock()
				if !b.closed {
					b.conn = conn
				}
				b.mu.Unlock()
				continue
			}
			backoff = 200 * time.Millisecond
			var ev CrossReplicaEvent
			if err := json.Unmarshal([]byte(n.Payload), &ev); err != nil {
				continue
			}
			handler(ev)
		}
	})
	return nil
}

func (b *PGNotifySSEEventBus) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	cancel := b.cancel
	conn := b.conn
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.Close(context.Background())
	}
	if cancel != nil {
		select {
		case <-b.done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// --- In-Memory Cluster Bus (Deterministic Multi-Replica Tests & Chaos Injection) ---

// InMemoryClusterBus simulates a cross-replica Pub/Sub broker for deterministic tests
// and network-partition chaos scenarios (e.g. testing DB cursor replay recovery).
type InMemoryClusterBus struct {
	mu          sync.RWMutex
	subs        map[uint64]func(CrossReplicaEvent)
	nextSubID   uint64
	partitioned bool
	closed      bool
}

var _ SSEEventBus = (*InMemoryClusterBus)(nil)

func NewInMemoryClusterBus() *InMemoryClusterBus {
	return &InMemoryClusterBus{
		subs: make(map[uint64]func(CrossReplicaEvent)),
	}
}

func (b *InMemoryClusterBus) Mode() string { return "in-memory-cluster" }

// SetPartitioned simulates a Pub/Sub network partition (Publish returns an error and drops delivery).
func (b *InMemoryClusterBus) SetPartitioned(partitioned bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.partitioned = partitioned
}

func (b *InMemoryClusterBus) Publish(_ context.Context, ev CrossReplicaEvent) error {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return nil
	}
	if b.partitioned {
		b.mu.RUnlock()
		return errors.New("in-memory cluster bus partitioned")
	}
	handlers := make([]func(CrossReplicaEvent), 0, len(b.subs))
	for _, h := range b.subs {
		handlers = append(handlers, h)
	}
	b.mu.RUnlock()

	for _, h := range handlers {
		h(ev)
	}
	return nil
}

func (b *InMemoryClusterBus) Subscribe(_ context.Context, handler func(CrossReplicaEvent)) error {
	if b == nil || handler == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.nextSubID++
	id := b.nextSubID
	b.subs[id] = handler
	return nil
}

// Replica returns a lightweight handle bound to b whose Close() unsubscribes only that replica,
// matching real Redis Pub/Sub lifecycle when individual pods shut down.
func (b *InMemoryClusterBus) Replica() SSEEventBus {
	return &inMemoryReplicaHandle{parent: b}
}

func (b *InMemoryClusterBus) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.subs = make(map[uint64]func(CrossReplicaEvent))
	return nil
}

type inMemoryReplicaHandle struct {
	parent *InMemoryClusterBus
	mu     sync.Mutex
	subID  uint64
	closed bool
}

func (h *inMemoryReplicaHandle) Mode() string { return h.parent.Mode() }

func (h *inMemoryReplicaHandle) Publish(ctx context.Context, ev CrossReplicaEvent) error {
	return h.parent.Publish(ctx, ev)
}

func (h *inMemoryReplicaHandle) Subscribe(_ context.Context, handler func(CrossReplicaEvent)) error {
	if handler == nil {
		return nil
	}
	h.parent.mu.Lock()
	defer h.parent.mu.Unlock()
	if h.parent.closed {
		return nil
	}
	h.parent.nextSubID++
	id := h.parent.nextSubID
	h.parent.subs[id] = handler
	h.mu.Lock()
	h.subID = id
	h.mu.Unlock()
	return nil
}

func (h *inMemoryReplicaHandle) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	id := h.subID
	h.mu.Unlock()
	if id != 0 {
		h.parent.mu.Lock()
		delete(h.parent.subs, id)
		h.parent.mu.Unlock()
	}
	return nil
}
