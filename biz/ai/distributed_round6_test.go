package ai

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex/clocktest"
	"github.com/oekit/pkg/urlguard"
	"github.com/yi-nology/goagent-runtime/chat"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

type stubChatModel struct {
	calls atomic.Int32
	fail  atomic.Bool
}

func (m *stubChatModel) Chat(_ context.Context, _ chat.ChatRequest) (chat.ChatResponse, error) {
	m.calls.Add(1)
	if m.fail.Load() {
		return chat.ChatResponse{}, errors.New("upstream llm 503 unavailable")
	}
	return chat.ChatResponse{
		Content: `{"summary":"LLM 审阅通过","risk_level":"low","recommended_action":"approve","findings":[]}`,
	}, nil
}

func TestResilientChatModelThreeStateCircuitBreakerAndDeterministicFallback(t *testing.T) {
	clk := clocktest.NewFakeClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	inner := &stubChatModel{}
	inner.fail.Store(true)

	rm := newResilientChatModel(inner, resilientChatConfig{
		ConsecutiveFailures: 3,
		Cooldown:            30 * time.Second,
		ProbeTimeout:        10 * time.Second,
		Clock:               clk,
	})

	req := chat.ChatRequest{
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "review"}},
	}

	// Calls 1 and 2 fail -> breaker stays closed.
	for i := 1; i <= 2; i++ {
		if _, err := rm.Chat(context.Background(), req); err == nil {
			t.Fatalf("call %d expected error", i)
		}
		if rm.State() != "closed" {
			t.Fatalf("after %d failures expected closed, got %s", i, rm.State())
		}
	}

	// Call 3 trips breaker to open.
	if _, err := rm.Chat(context.Background(), req); err == nil {
		t.Fatalf("call 3 expected error")
	}
	if rm.State() != "open" {
		t.Fatalf("after 3 failures expected open, got %s", rm.State())
	}
	callsBeforeOpen := inner.calls.Load()
	if callsBeforeOpen != 3 {
		t.Fatalf("expected 3 inner calls before open, got %d", callsBeforeOpen)
	}

	// Call 4 while open MUST fail fast with ErrCircuitOpen without invoking inner model.
	if _, err := rm.Chat(context.Background(), req); !errors.Is(err, breaker.ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen while open, got %v", err)
	}
	if inner.calls.Load() != callsBeforeOpen {
		t.Fatalf("breaker did not short-circuit inner call: before=%d after=%d", callsBeforeOpen, inner.calls.Load())
	}
	if rm.FallbackCount() != 1 {
		t.Fatalf("expected fallback count 1, got %d", rm.FallbackCount())
	}

	// Verify runModelOrFallback degrades cleanly with explicit breaker notice.
	rep := runModelOrFallback(context.Background(), rm, "release_review", "sys", "user", func() ReviewReport {
		return ReviewReport{
			Mode:        "deterministic",
			Summary:     "规则审阅通过",
			RiskLevel:   "low",
			Recommended: "approve",
		}
	})
	if !strings.Contains(rep.Summary, "熔断打开") {
		t.Fatalf("expected breaker-open fallback notice, got %q", rep.Summary)
	}

	// Advance clock past cooldown -> next probe succeeds and closes breaker.
	clk.Advance(35 * time.Second)
	inner.fail.Store(false)
	resp, err := rm.Chat(context.Background(), req)
	if err != nil || !strings.Contains(resp.Content, "LLM 审阅通过") {
		t.Fatalf("expected probe success after cooldown, got resp=%+v err=%v", resp, err)
	}
	if rm.State() != "closed" {
		t.Fatalf("expected breaker closed after successful probe, got %s", rm.State())
	}
}

func TestSSRFGuardBlocksPrivateLoopbackMetadataAndAllowsExplicitOptIn(t *testing.T) {
	blockedURLs := []struct {
		raw      string
		wantSent error
	}{
		{"http://127.0.0.1:11434/v1", urlguard.ErrBlockedRange},
		{"http://169.254.169.254/latest/meta-data/", urlguard.ErrBlockedRange},
		{"http://10.10.0.8/v1", urlguard.ErrBlockedRange},
		{"http://localhost:8000/v1", urlguard.ErrBlockedDomain},
	}

	for _, tc := range blockedURLs {
		cfg := appconfig.AIConfig{
			AllowPrivateLLM: false,
			LLM: appconfig.LLMConfig{
				BaseURL: tc.raw,
				APIKey:  "sk-test",
				Model:   "gpt-4o-mini",
			},
		}
		if _, _, err := buildChatModel(context.Background(), cfg); !errors.Is(err, tc.wantSent) {
			t.Fatalf("url %q: expected error wrapping %v, got %v", tc.raw, tc.wantSent, err)
		}
	}

	// Layer 2 dial-time SSRF guard also blocks direct dial attempts to loopback/metadata.
	hc, guard, err := NewSSRFSafeHTTPClient(2*time.Second, false)
	if err != nil {
		t.Fatalf("NewSSRFSafeHTTPClient: %v", err)
	}
	if err := guard.CheckURL("http://127.0.0.1:9/test"); !errors.Is(err, urlguard.ErrBlockedRange) {
		t.Fatalf("expected ErrBlockedRange from CheckURL, got %v", err)
	}
	dialCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(dialCtx, http.MethodGet, "http://127.0.0.1:9/test", nil)
	if _, dialErr := hc.Do(req); !errors.Is(dialErr, urlguard.ErrBlockedRange) {
		t.Fatalf("expected ErrBlockedRange from dial-time SSRF guard, got %v", dialErr)
	}

	// Explicit opt-in (allow_private_llm: true) permits internal VPC LLM URLs.
	allowCfg := appconfig.AIConfig{
		AllowPrivateLLM: true,
		LLM: appconfig.LLMConfig{
			BaseURL: "http://10.10.0.8:8000/v1",
			APIKey:  "sk-test",
			Model:   "qwen2.5",
		},
	}
	cm, name, err := buildChatModel(context.Background(), allowCfg)
	if err != nil || cm == nil || name != "qwen2.5" {
		t.Fatalf("expected allow_private_llm=true to succeed, got cm=%v name=%q err=%v", cm, name, err)
	}
}
