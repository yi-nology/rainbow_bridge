package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/oagentkit/guardx/fence"
	"github.com/oagentkit/guardx/injectband"
	"github.com/oagentkit/guardx/logredact"
	"github.com/oagentkit/llm"
	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/errors"
	"github.com/yi-nology/goagent-runtime/bridge/llmchat"
	"github.com/yi-nology/goagent-runtime/chat"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

// ReviewFinding represents one deterministic or AI-discovered risk item in a config diff or snapshot.
type ReviewFinding struct {
	Severity   string `json:"severity"` // critical, warning, info
	Category   string `json:"category"` // schema, asset_ref, security, drift, payload
	Alias      string `json:"alias"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
}

// ReviewReport is the structured review artifact produced by the review/diagnosis workflow.
type ReviewReport struct {
	Mode             string          `json:"mode"` // llm or deterministic
	Summary          string          `json:"summary"`
	RiskLevel        string          `json:"risk_level"`         // low, medium, high, critical
	Recommended      string          `json:"recommended_action"` // approve, review_closely, block
	Findings         []ReviewFinding `json:"findings"`
	InjectionBlocked int             `json:"injection_neutralized,omitempty"`
}

// buildChatModel returns a resilient (circuit-breaker + SSRF-guarded) oagentkit/llm +
// goagent-runtime/bridge/llmchat adapter when LLM credentials are configured, or nil so
// callers fall back to the deterministic rule analyzer.
func buildChatModel(ctx context.Context, cfg appconfig.AIConfig) (chat.Model, string, error) {
	if !cfg.LLM.LLMConfigured() {
		return nil, "deterministic-rules", nil
	}
	baseURL := strings.TrimSpace(cfg.LLM.BaseURL)
	httpClient, guard, err := NewSSRFSafeHTTPClient(cfg.LLM.ParseTimeout(), cfg.AllowPrivateLLM)
	if err != nil {
		return nil, "", errors.Wrap(err, "init ssrf-safe llm http client")
	}
	if err := guard.CheckURL(baseURL); err != nil {
		return nil, "", errors.Wrap(err, "llm base_url rejected by urlguard")
	}
	prov, err := llm.NewOpenAIProvider(ctx, llm.OpenAIProviderConfig{
		BaseURL:       baseURL,
		APIKey:        strings.TrimSpace(cfg.LLM.APIKey),
		Model:         strings.TrimSpace(cfg.LLM.Model),
		Timeout:       cfg.LLM.ParseTimeout(),
		ContextTokens: cfg.LLM.TokenBudget,
		HTTPClient:    httpClient,
	})
	if err != nil {
		return nil, "", errors.Wrap(err, "init oagentkit openai provider")
	}
	budget := llm.NewBudget(cfg.LLM.TokenBudget)
	client := llm.NewClient(prov.Model(), prov.ModelName(), budget)
	cm, err := llmchat.New(client, llmchat.WithStage("rainbow-review"))
	if err != nil {
		return nil, "", errors.Wrap(err, "init goagent-runtime llmchat bridge")
	}
	return newResilientChatModel(cm, parseResilientChatConfig(cfg)), prov.ModelName(), nil
}

// fencedConfigPayload builds a prompt with all untrusted config values isolated via guardx/fence
// and guardx/injectband, plus logredact credential scrubbing.
func fencedConfigPayload(title string, payload any) (string, int) {
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		raw = []byte(fmt.Sprintf("%v", payload))
	}
	redacted := logredact.Redact(string(raw))
	fenced, neutralized := fence.Data(title, redacted)
	wrapped := injectband.Wrap("rainbow-bridge:review-data", fenced)
	return wrapped, neutralized
}

func runModelOrFallback(ctx context.Context, model chat.Model, mode string, systemPrompt, prompt string, fallback func() ReviewReport) ReviewReport {
	if model == nil {
		return fallback()
	}
	resp, err := model.Chat(ctx, chat.ChatRequest{
		Messages: []chat.Message{
			{Role: chat.RoleSystem, Content: systemPrompt},
			{Role: chat.RoleUser, Content: prompt},
		},
	})
	if err != nil {
		logx.Delegating("ai/llm").Warn("LLM call failed, falling back to deterministic review", "mode", mode, logx.ErrKey, err)
		fb := fallback()
		if errors.Is(err, breaker.ErrCircuitOpen) {
			observability.Default().LLMBreakerFallbacks.Inc()
			observability.Default().SetLLMBreakerState("open")
			fb.Summary = fmt.Sprintf("[LLM 熔断打开，已快速降级为规则审阅] %s", fb.Summary)
		} else {
			fb.Summary = fmt.Sprintf("[LLM 不可用已降级为规则审阅] %s", fb.Summary)
		}
		return fb
	}
	report, ok := parseReviewReport(resp.Content)
	if !ok {
		fb := fallback()
		fb.Summary = fmt.Sprintf("[LLM 输出非结构化，已保留规则结论] %s", fb.Summary)
		return fb
	}
	report.Mode = "llm"
	report.Summary = logredact.Redact(report.Summary)
	for i := range report.Findings {
		report.Findings[i].Message = logredact.Redact(report.Findings[i].Message)
		report.Findings[i].Suggestion = logredact.Redact(report.Findings[i].Suggestion)
	}
	return report
}

func parseReviewReport(raw string) (ReviewReport, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ReviewReport{}, false
	}
	// Strip optional markdown code fences around JSON output
	if strings.HasPrefix(trimmed, "```") {
		lines := strings.Split(trimmed, "\n")
		if len(lines) >= 3 {
			lines = lines[1 : len(lines)-1]
			trimmed = strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}
	var r ReviewReport
	if err := json.Unmarshal([]byte(trimmed), &r); err != nil {
		return ReviewReport{}, false
	}
	if r.Summary == "" {
		return ReviewReport{}, false
	}
	if r.RiskLevel == "" {
		r.RiskLevel = "medium"
	}
	if r.Recommended == "" {
		r.Recommended = "review_closely"
	}
	if r.Findings == nil {
		r.Findings = []ReviewFinding{}
	}
	return r, true
}
