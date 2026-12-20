package config

import (
	"path/filepath"
	"strings"
	"time"

	ekitconfig "github.com/oekit/core/config"
	"github.com/oekit/pkg/errors"
)

// AIConfig configures the goagent-kernel + goagent-runtime orchestration and AI review engine.
type AIConfig struct {
	Enabled                    bool      `yaml:"enabled" env:"RAINBOW_AI_ENABLED"`
	DBPath                     string    `yaml:"db_path" env:"RAINBOW_AI_DB_PATH"`
	QueueWorkers               int       `yaml:"queue_workers" env:"RAINBOW_AI_QUEUE_WORKERS"`
	AuditChainPath             string    `yaml:"audit_chain_path" env:"RAINBOW_AI_AUDIT_CHAIN_PATH"`
	ReviewTimeout              string    `yaml:"review_timeout" env:"RAINBOW_AI_REVIEW_TIMEOUT"`
	ReviewTTL                  string    `yaml:"review_ttl" env:"RAINBOW_AI_REVIEW_TTL"`
	AllowDraftApply            bool      `yaml:"allow_draft_apply" env:"RAINBOW_AI_ALLOW_DRAFT_APPLY"`
	AllowPrivateLLM            bool      `yaml:"allow_private_llm" env:"RAINBOW_AI_ALLOW_PRIVATE_LLM"`
	BreakerConsecutiveFailures int       `yaml:"breaker_consecutive_failures" env:"RAINBOW_AI_BREAKER_CONSECUTIVE_FAILURES"`
	BreakerCooldown            string    `yaml:"breaker_cooldown" env:"RAINBOW_AI_BREAKER_COOLDOWN"`
	LLM                        LLMConfig `yaml:"llm"`
}

// LLMConfig configures the OpenAI-compatible LLM provider used by the AI review & diagnosis engine.
// When BaseURL or APIKey is unset, the engine automatically falls back to deterministic rule-based analysis.
type LLMConfig struct {
	Provider    string `yaml:"provider" env:"RAINBOW_AI_LLM_PROVIDER"`
	BaseURL     string `yaml:"base_url" env:"RAINBOW_AI_LLM_BASE_URL"`
	APIKey      string `yaml:"api_key" env:"RAINBOW_AI_LLM_API_KEY"`
	Model       string `yaml:"model" env:"RAINBOW_AI_LLM_MODEL"`
	Timeout     string `yaml:"timeout" env:"RAINBOW_AI_LLM_TIMEOUT"`
	TokenBudget int    `yaml:"token_budget" env:"RAINBOW_AI_LLM_TOKEN_BUDGET"`
}

// LLMConfigured returns true when both BaseURL and APIKey are provided.
func (c LLMConfig) LLMConfigured() bool {
	return strings.TrimSpace(c.BaseURL) != "" && strings.TrimSpace(c.APIKey) != ""
}

// ParseTimeout returns the HTTP timeout for LLM calls.
func (c LLMConfig) ParseTimeout() time.Duration {
	return ekitconfig.ParseDuration(c.Timeout, 45*time.Second)
}

// ParseReviewTimeout returns the approval gate timeout for release reviews.
func (c AIConfig) ParseReviewTimeout() time.Duration {
	return ekitconfig.ParseDuration(c.ReviewTimeout, 30*time.Minute)
}

// ParseReviewTTL returns the sideeffect idempotency lease TTL for draft-apply actions.
func (c AIConfig) ParseReviewTTL() time.Duration {
	return ekitconfig.ParseDuration(c.ReviewTTL, 60*time.Second)
}

func applyAIDefaults(cfg *AIConfig) {
	if strings.TrimSpace(cfg.DBPath) == "" {
		cfg.DBPath = filepath.Join("data", "agent_runtime.db")
	}
	if cfg.QueueWorkers <= 0 {
		cfg.QueueWorkers = 2
	}
	if strings.TrimSpace(cfg.AuditChainPath) == "" {
		cfg.AuditChainPath = filepath.Join("data", "audit_chain.jsonl")
	}
	if strings.TrimSpace(cfg.ReviewTimeout) == "" {
		cfg.ReviewTimeout = "30m"
	}
	if strings.TrimSpace(cfg.ReviewTTL) == "" {
		cfg.ReviewTTL = "60s"
	}
	if strings.TrimSpace(cfg.LLM.Provider) == "" {
		cfg.LLM.Provider = "openai"
	}
	if strings.TrimSpace(cfg.LLM.Model) == "" {
		cfg.LLM.Model = "gpt-4o-mini"
	}
	if strings.TrimSpace(cfg.LLM.Timeout) == "" {
		cfg.LLM.Timeout = "45s"
	}
	if cfg.LLM.TokenBudget <= 0 {
		cfg.LLM.TokenBudget = 80000
	}
}

func validateAIConfig(cfg *Config) error {
	if cfg.AI.QueueWorkers < 0 {
		return errors.Newf("ai.queue_workers must be >= 0, got %d", cfg.AI.QueueWorkers)
	}
	if cfg.AI.LLM.TokenBudget < 0 {
		return errors.Newf("ai.llm.token_budget must be >= 0, got %d", cfg.AI.LLM.TokenBudget)
	}
	return nil
}
