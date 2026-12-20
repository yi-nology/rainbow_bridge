package service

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

	goredis "github.com/redis/go-redis/v9"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/pkg/redis"
)

// miniRESPRedis is an in-process RESP2 Redis test server supporting GET/SET/DEL/SCAN/
// SUBSCRIBE/PUBLISH/PING so two real go-redis clients exercise real L1+L2 + Pub/Sub
// cross-replica eviction without requiring an external Redis daemon.
type miniRESPRedis struct {
	ln     net.Listener
	mu     sync.Mutex
	kv     map[string]string
	subs   map[string]map[net.Conn]*sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func startMiniRESPRedis(t *testing.T) *miniRESPRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mini redis: %v", err)
	}
	s := &miniRESPRedis{
		ln:   ln,
		kv:   make(map[string]string),
		subs: make(map[string]map[net.Conn]*sync.Mutex),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *miniRESPRedis) Addr() string { return s.ln.Addr().String() }

func (s *miniRESPRedis) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	_ = s.ln.Close()
	s.wg.Wait()
}

func (s *miniRESPRedis) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go s.handleConn(conn)
	}
}

func (s *miniRESPRedis) handleConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() { _ = conn.Close() }()
	wmu := &sync.Mutex{}
	r := bufio.NewReader(conn)
	var subChannels []string
	defer func() {
		s.mu.Lock()
		for _, ch := range subChannels {
			if m, ok := s.subs[ch]; ok {
				delete(m, conn)
			}
		}
		s.mu.Unlock()
	}()

	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "PING":
			writeSimple(wmu, conn, "PONG")
		case "HELLO":
			muWriteErr(wmu, conn, "ERR unknown command 'HELLO'")
		case "CLIENT", "SELECT", "SCRIPT":
			writeSimple(wmu, conn, "OK")
		case "EVAL", "EVALSHA":
			if len(args) >= 5 && args[2] == "2" {
				script := strings.ToLower(args[1])
				key := args[3]
				if strings.Contains(script, "local v") || len(args) == 5 {
					s.mu.Lock()
					v, ok := s.kv[key]
					s.mu.Unlock()
					wmu.Lock()
					if !ok {
						_, _ = fmt.Fprintf(conn, "*2\r\n$-1\r\n$-1\r\n")
					} else {
						_, _ = fmt.Fprintf(conn, "*2\r\n$%d\r\n%s\r\n$1\r\n1\r\n", len(v), v)
					}
					wmu.Unlock()
				} else {
					s.mu.Lock()
					s.kv[key] = args[5]
					s.mu.Unlock()
					writeInt(wmu, conn, 1)
				}
			} else {
				writeSimple(wmu, conn, "OK")
			}
		case "GET":
			s.mu.Lock()
			val, ok := s.kv[args[1]]
			s.mu.Unlock()
			if !ok {
				writeNullBulk(wmu, conn)
			} else {
				writeBulk(wmu, conn, val)
			}
		case "SET":
			s.mu.Lock()
			s.kv[args[1]] = args[2]
			s.mu.Unlock()
			writeSimple(wmu, conn, "OK")
		case "DEL":
			s.mu.Lock()
			var n int
			for _, k := range args[1:] {
				if _, ok := s.kv[k]; ok {
					delete(s.kv, k)
					n++
				}
			}
			s.mu.Unlock()
			writeInt(wmu, conn, n)
		case "SCAN":
			pattern := "*"
			for i := 2; i+1 < len(args); i++ {
				if strings.EqualFold(args[i], "MATCH") {
					pattern = args[i+1]
				}
			}
			prefix := strings.TrimSuffix(pattern, "*")
			s.mu.Lock()
			var keys []string
			for k := range s.kv {
				if prefix == "*" || strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
			s.mu.Unlock()
			wmu.Lock()
			_, _ = fmt.Fprintf(conn, "*2\r\n$1\r\n0\r\n*%d\r\n", len(keys))
			for _, k := range keys {
				_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(k), k)
			}
			wmu.Unlock()
		case "SUBSCRIBE":
			wmu.Lock()
			for _, ch := range args[1:] {
				s.mu.Lock()
				if s.subs[ch] == nil {
					s.subs[ch] = make(map[net.Conn]*sync.Mutex)
				}
				s.subs[ch][conn] = wmu
				s.mu.Unlock()
				subChannels = append(subChannels, ch)
				_, _ = fmt.Fprintf(conn, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, len(subChannels))
			}
			wmu.Unlock()
		case "PUBLISH":
			ch, payload := args[1], args[2]
			s.mu.Lock()
			targets := make([]*sync.Mutex, 0, len(s.subs[ch]))
			targetConns := make([]net.Conn, 0, len(s.subs[ch]))
			for c, m := range s.subs[ch] {
				targetConns = append(targetConns, c)
				targets = append(targets, m)
			}
			s.mu.Unlock()
			for i, c := range targetConns {
				m := targets[i]
				m.Lock()
				_, _ = fmt.Fprintf(c, "*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
				m.Unlock()
			}
			writeInt(wmu, conn, len(targetConns))
		case "UNSUBSCRIBE":
			writeSimple(wmu, conn, "OK")
		case "QUIT":
			return
		default:
			writeNullBulk(wmu, conn)
		}
	}
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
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
		return nil, err
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		l, err := strconv.Atoi(hdr[1:])
		if err != nil || l < 0 || l > 16<<20 {
			return nil, fmt.Errorf("invalid bulk length %q", hdr)
		}
		buf := make([]byte, l+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:l]))
	}
	return args, nil
}

func writeSimple(mu *sync.Mutex, c net.Conn, s string) {
	mu.Lock()
	defer mu.Unlock()
	_, _ = fmt.Fprintf(c, "+%s\r\n", s)
}
func writeBulk(mu *sync.Mutex, c net.Conn, s string) {
	mu.Lock()
	defer mu.Unlock()
	_, _ = fmt.Fprintf(c, "$%d\r\n%s\r\n", len(s), s)
}
func writeNullBulk(mu *sync.Mutex, c net.Conn) {
	mu.Lock()
	defer mu.Unlock()
	_, _ = fmt.Fprintf(c, "$-1\r\n")
}
func writeInt(mu *sync.Mutex, c net.Conn, n int) {
	mu.Lock()
	defer mu.Unlock()
	_, _ = fmt.Fprintf(c, ":%d\r\n", n)
}
func muWriteErr(mu *sync.Mutex, c net.Conn, msg string) {
	mu.Lock()
	defer mu.Unlock()
	_, _ = fmt.Fprintf(c, "-%s\r\n", msg)
}

func TestTwoLevelConfigCacheL1HitCloneOnReadAndCrossReplicaPubSubEviction(t *testing.T) {
	srv := startMiniRESPRedis(t)

	newClient := func() *goredis.Client {
		return goredis.NewClient(&goredis.Options{Addr: srv.Addr()})
	}

	clientA := newClient()
	clientB := newClient()
	const channel = "rb:test:cache:evict:config"

	cacheA, err := NewTwoLevelConfigCache(context.Background(), clientA, channel)
	if err != nil {
		t.Fatalf("NewTwoLevelConfigCache A: %v", err)
	}
	cacheB, err := NewTwoLevelConfigCache(context.Background(), clientB, channel)
	if err != nil {
		t.Fatalf("NewTwoLevelConfigCache B: %v", err)
	}

	// Strict close order: close caches BEFORE closing Redis clients!
	defer func() {
		_ = cacheA.Close(context.Background())
		_ = cacheB.Close(context.Background())
		_ = clientA.Close()
		_ = clientB.Close()
	}()

	ctx := context.Background()
	scopeID := "scope-dev-web-1"
	entryKey := redis.GenerateScopedConfigKey(scopeID, "hero.title")
	listKey := fmt.Sprintf("%s::::false", redis.GenerateScopedConfigListPrefix(scopeID))
	mapKey := redis.GenerateScopedConfigMapKey(scopeID)

	// 1. Pod A populates entry + list + map; Pod B loads from L2 (Redis) into its own L1.
	orig := model.Config{
		EditRevision:   "11111111-1111-1111-1111-111111111111",
		ScopeID:        scopeID,
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ResourceKey:    "hero.title",
		Alias:          "hero.title",
		Content:        "v1",
	}
	if err := cacheA.PutEntry(ctx, entryKey, &orig, time.Minute); err != nil {
		t.Fatalf("PutEntry: %v", err)
	}
	if err := cacheA.PutList(ctx, cacheA.listL1, listKey, []model.Config{orig}, time.Minute); err != nil {
		t.Fatalf("PutList: %v", err)
	}
	if err := cacheA.PutList(ctx, cacheA.mapL1, mapKey, []model.Config{orig}, time.Minute); err != nil {
		t.Fatalf("PutList map: %v", err)
	}

	// Pod B reads from L2 and backfills L1.
	gotB, ok := cacheB.GetEntry(ctx, entryKey)
	if !ok || gotB.Content != "v1" || cacheB.Stats().L2Hits == 0 {
		t.Fatalf("expected Pod B L2 hit, got ok=%v cfg=%+v stats=%+v", ok, gotB, cacheB.Stats())
	}
	// Second read on Pod B MUST hit L1 directly.
	gotB2, ok := cacheB.GetEntry(ctx, entryKey)
	if !ok || cacheB.Stats().L1Hits == 0 {
		t.Fatalf("expected Pod B L1 hit, got ok=%v stats=%+v", ok, cacheB.Stats())
	}
	// CloneOnRead invariant: mutating returned entry or slice must NOT poison L1.
	gotB2.Content = "poisoned-local-mutation"
	gotB3, ok := cacheB.GetEntry(ctx, entryKey)
	if !ok || gotB3.Content != "v1" {
		t.Fatalf("CloneOnRead violated on entry: got %q, want v1", gotB3.Content)
	}

	listB, ok := cacheB.GetList(ctx, cacheB.listL1, listKey)
	if !ok || len(listB) != 1 {
		t.Fatalf("expected list hit on Pod B, got ok=%v len=%d", ok, len(listB))
	}
	listB[0].Content = "poisoned-slice"
	listB2, ok := cacheB.GetList(ctx, cacheB.listL1, listKey)
	if !ok || listB2[0].Content != "v1" {
		t.Fatalf("CloneOnRead violated on list: got %q, want v1", listB2[0].Content)
	}
	if _, ok := cacheB.GetList(ctx, cacheB.mapL1, mapKey); !ok {
		t.Fatalf("expected map list hit on Pod B")
	}

	// 2. Pod A invalidates after write -> Pub/Sub broadcasts eviction to Pod B's L1!
	cacheA.Invalidate(
		ctx,
		[]string{entryKey, mapKey},
		[]string{redis.GenerateScopedConfigListPrefix(scopeID) + ":*"},
		[]string{entryKey, mapKey},
		[]string{redis.GenerateScopedConfigListPrefix(scopeID) + ":", mapKey},
	)

	// Poll briefly (up to 1s) for Pub/Sub broadcast delivery to evict Pod B's L1 caches.
	var evicted atomic.Bool
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, hasEntry, _ := cacheB.entryL1.Peek(ctx, entryKey)
		_, hasList := cacheB.listL1.Get(ctx, listKey)
		_, hasMap := cacheB.mapL1.Get(ctx, mapKey)
		if !hasEntry && !hasList && !hasMap {
			evicted.Store(true)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !evicted.Load() {
		t.Fatalf("expected Pod B L1 entry, list, and map caches to be evicted via Pub/Sub broadcast; statsB=%+v", cacheB.Stats())
	}
	if cacheA.Stats().BroadcastsSent == 0 || cacheB.Stats().BroadcastsRecv == 0 || cacheB.Stats().Evictions == 0 {
		t.Fatalf("expected non-zero broadcast/eviction counters: statsA=%+v statsB=%+v", cacheA.Stats(), cacheB.Stats())
	}
}
