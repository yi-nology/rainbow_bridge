package ai

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex"
	"github.com/oekit/pkg/urlguard"
	"github.com/yi-nology/goagent-runtime/chat"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

const (
	defaultBreakerConsecutiveFailures = 3
	defaultBreakerCooldown            = 30 * time.Second
	defaultBreakerProbeTimeout        = 15 * time.Second
	defaultSSRFDialTimeout            = 10 * time.Second
)

// NewSSRFSafeHTTPClient constructs an *http.Client whose DialContext is guarded by
// oekit/pkg/urlguard, blocking private/loopback/link-local/metadata ranges and closing
// DNS-rebinding TOCTOU via post-connect RemoteAddr verification.
// When allowPrivate is true, loopback/private ranges are explicitly permitted (e.g. internal VPC LLM).
func NewSSRFSafeHTTPClient(timeout time.Duration, allowPrivate bool) (*http.Client, *urlguard.Guard, error) {
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	var opts []urlguard.GuardOption
	if allowPrivate {
		opts = append(opts, urlguard.WithAllowPrivate())
	}
	guard, err := urlguard.New(opts...)
	if err != nil {
		return nil, nil, errors.Wrap(err, "init urlguard ssrf guard")
	}
	dialer := &net.Dialer{
		Timeout:   defaultSSRFDialTimeout,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           guard.DialFunc(dialer.DialContext),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}, guard, nil
}

// resilientChatConfig configures the three-state circuit breaker wrapping outbound LLM calls.
type resilientChatConfig struct {
	ConsecutiveFailures int
	Cooldown            time.Duration
	ProbeTimeout        time.Duration
	Clock               timex.Clock
}

// resilientChatModel wraps a chat.Model in oekit/concurrency/breaker (closed -> open -> half-open)
// with explicit non-zero consecutive failure threshold and cooldown so failing LLM endpoints
// fail fast without cascading latency into workflow reviews.
type resilientChatModel struct {
	inner     chat.Model
	breaker   breaker.Breaker
	fallbacks atomic.Uint64
}

var _ chat.Model = (*resilientChatModel)(nil)

func newResilientChatModel(inner chat.Model, cfg resilientChatConfig) *resilientChatModel {
	if cfg.ConsecutiveFailures <= 0 {
		cfg.ConsecutiveFailures = defaultBreakerConsecutiveFailures
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = defaultBreakerCooldown
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = defaultBreakerProbeTimeout
	}
	opts := []breaker.BreakerOption{
		breaker.WithConsecutiveFailures(cfg.ConsecutiveFailures),
		breaker.WithCooldown(cfg.Cooldown),
		breaker.WithProbeTimeout(cfg.ProbeTimeout),
	}
	if cfg.Clock != nil {
		opts = append(opts, breaker.WithBreakerClock(cfg.Clock.Now))
	}
	b := breaker.NewBreaker("ai-llm", opts...)
	return &resilientChatModel{
		inner:   inner,
		breaker: b,
	}
}

func (m *resilientChatModel) Chat(ctx context.Context, req chat.ChatRequest) (chat.ChatResponse, error) {
	var (
		resp chat.ChatResponse
		err  error
	)
	cbErr := m.breaker.Do(ctx, func() error {
		resp, err = m.inner.Chat(ctx, req)
		return err
	})
	if cbErr != nil {
		if errors.Is(cbErr, breaker.ErrCircuitOpen) {
			m.fallbacks.Add(1)
		}
		return chat.ChatResponse{}, cbErr
	}
	return resp, nil
}

func (m *resilientChatModel) State() string {
	if m == nil || m.breaker == nil {
		return "closed"
	}
	return m.breaker.State().String()
}

func (m *resilientChatModel) Open() bool {
	return m != nil && m.breaker != nil && m.breaker.State() == breaker.StateOpen
}

func (m *resilientChatModel) FallbackCount() uint64 {
	if m == nil {
		return 0
	}
	return m.fallbacks.Load()
}

func parseResilientChatConfig(cfg appconfig.AIConfig) resilientChatConfig {
	threshold := cfg.BreakerConsecutiveFailures
	if threshold <= 0 {
		threshold = defaultBreakerConsecutiveFailures
	}
	cooldown := defaultBreakerCooldown
	if cfg.BreakerCooldown != "" {
		if d, err := time.ParseDuration(cfg.BreakerCooldown); err == nil && d > 0 {
			cooldown = d
		}
	}
	return resilientChatConfig{
		ConsecutiveFailures: threshold,
		Cooldown:            cooldown,
		ProbeTimeout:        defaultBreakerProbeTimeout,
	}
}
