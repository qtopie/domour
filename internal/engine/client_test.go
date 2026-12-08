package engine

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	appconfig "github.com/qtopie/domour/internal/config"
)

// testConfig builds a DomourConfig matching the spec's given conditions.
func testConfig() appconfig.DomourConfig {
	return appconfig.DomourConfig{
		DefaultProvider: "llamacpp",
		DefaultModel:    "gemma-2-2b",
		Providers: map[string]appconfig.ProviderConfig{
			"llamacpp": {Enabled: true, BaseURL: "http://127.0.0.1:11434/v1", Model: "gemma-2-2b"},
			"deepseek": {Enabled: true, APIKey: "sk-test", BaseURL: "https://api.deepseek.com", Model: "deepseek-v4-flash"},
			"openai":   {Enabled: true}, // enabled but no api_key/base_url
			"claude":   {},              // not enabled
		},
		Entries: map[string]appconfig.EntryConfig{
			"chat": {Provider: "llamacpp", Model: "gemma-2-2b"},
		},
	}
}

// fakeBuild returns a client for the given provider/model, or an error if
// failProviders contains the provider.
func fakeBuild(failProviders ...string) buildClientFunc {
	return func(_ context.Context, _ string, provider, model string) (*proxy.Client, error) {
		for _, f := range failProviders {
			if strings.EqualFold(f, provider) {
				return nil, errors.New("provider " + provider + " is unhealthy: connection refused")
			}
		}
		return proxy.NewTestClient(provider, model, nil), nil
	}
}

// fakeReady reports readiness per provider.
func fakeReady(readyProviders ...string) readyFunc {
	return func(_ context.Context, c *proxy.Client) (bool, error) {
		for _, p := range readyProviders {
			if strings.EqualFold(p, c.Provider()) {
				return true, nil
			}
		}
		return false, errors.New("provider " + c.Provider() + " is not ready")
	}
}

// [SPEC-AUTOFB-001] Primary provider healthy → used directly, no fallback.
func TestGetClientWithOverride_PrimaryHealthy(t *testing.T) {
	cfg := testConfig()

	client, err := resolveWithFallback(context.Background(), "chat", "llamacpp", "gemma-2-2b", cfg,
		fakeBuild(), fakeReady("llamacpp"))

	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if client.Provider() != "llamacpp" {
		t.Errorf("expected provider llamacpp, got %q", client.Provider())
	}
	if client.Model() != "gemma-2-2b" {
		t.Errorf("expected model gemma-2-2b, got %q", client.Model())
	}
}

// [SPEC-AUTOFB-002] Primary provider unhealthy → automatic fallback to enabled provider.
func TestGetClientWithOverride_FallbackToEnabledProvider(t *testing.T) {
	cfg := testConfig()

	client, err := resolveWithFallback(context.Background(), "chat", "llamacpp", "gemma-2-2b", cfg,
		fakeBuild("llamacpp"), fakeReady("deepseek"))

	if err != nil {
		t.Fatalf("expected fallback success, got: %v", err)
	}
	if client.Provider() != "deepseek" {
		t.Errorf("expected fallback provider deepseek, got %q", client.Provider())
	}
}

// [SPEC-AUTOFB-002B] Primary provider builds ok but fails live readiness check → automatic fallback.
func TestGetClientWithOverride_PrimaryReadinessFail_FallbackToEnabledProvider(t *testing.T) {
	cfg := testConfig()

	// fakeBuild has NO failing providers (so build succeeds for all), but only deepseek passes readiness.
	client, err := resolveWithFallback(context.Background(), "chat", "llamacpp", "gemma-2-2b", cfg,
		fakeBuild(), fakeReady("deepseek"))

	if err != nil {
		t.Fatalf("expected fallback success, got: %v", err)
	}
	if client.Provider() != "deepseek" {
		t.Errorf("expected fallback provider deepseek, got %q", client.Provider())
	}
}

// [SPEC-AUTOFB-003] Primary unhealthy, fallback candidate fails readiness too → original error returned.
func TestGetClientWithOverride_AllFallbacksFail(t *testing.T) {
	cfg := testConfig()

	_, err := resolveWithFallback(context.Background(), "chat", "llamacpp", "gemma-2-2b", cfg,
		fakeBuild("llamacpp"), fakeReady()) // nothing ready

	if err == nil {
		t.Fatal("expected error when all fallbacks fail")
	}
	// Must return the original primary error.
	if !strings.Contains(err.Error(), "llamacpp is unhealthy") {
		t.Errorf("expected original primary error, got: %v", err)
	}
}

// [SPEC-AUTOFB-004] Disabled / unconfigured providers never selected as fallback.
func TestGetClientWithOverride_SkipsDisabledOrUnconfigured(t *testing.T) {
	cfg := testConfig()
	cfg.Providers["ollama"] = appconfig.ProviderConfig{Enabled: true, BaseURL: "http://127.0.0.1:11434/v1", Model: "phi4"}

	cands := fallbackCandidates("chat", "llamacpp", "gemma-2-2b", cfg)

	// openai (no key/url) and claude (disabled) must never appear.
	for _, c := range cands {
		if c.provider == "openai" || c.provider == "claude" {
			t.Errorf("candidate %q should never be selected (disabled/unconfigured)", c.provider)
		}
	}
	// deepseek (enabled+configured) must be present.
	found := false
	for _, c := range cands {
		if c.provider == "deepseek" {
			found = true
		}
	}
	if !found {
		t.Error("expected deepseek in fallback candidates")
	}
}

// [SPEC-AUTOFB-005] Entry provider differs from requested → entry provider tried before defaults.
func TestGetClientWithOverride_EntryProviderPriority(t *testing.T) {
	cfg := testConfig()
	cfg.Entries["chat"] = appconfig.EntryConfig{Provider: "deepseek", Model: "deepseek-v4-flash"}

	// request gemini; entry chat uses deepseek; default is llamacpp.
	client, err := resolveWithFallback(context.Background(), "chat", "gemini", "", cfg,
		fakeBuild("gemini"), fakeReady("deepseek", "llamacpp"))

	if err != nil {
		t.Fatalf("expected fallback success, got: %v", err)
	}
	if client.Provider() != "deepseek" {
		t.Errorf("expected entry provider deepseek (priority #2), got %q", client.Provider())
	}
}

// Candidate priority ordering verification.
func TestFallbackCandidates_PriorityOrder(t *testing.T) {
	cfg := testConfig()
	cfg.Entries["chat"] = appconfig.EntryConfig{Provider: "deepseek", Model: "deepseek-v4-flash"}

	cands := fallbackCandidates("chat", "gemini", "", cfg)

	got := make([]string, 0, len(cands))
	for _, c := range cands {
		got = append(got, c.provider)
	}

	// gemini (requested) → deepseek (entry) → llamacpp (default)
	expect := []string{"gemini", "deepseek", "llamacpp"}
	if len(got) < len(expect) {
		t.Fatalf("expected at least %v candidates, got %v", expect, got)
	}
	for i := range expect {
		if got[i] != expect[i] {
			t.Errorf("candidate[%d] = %q, want %q (full: %v)", i, got[i], expect[i], got)
		}
	}
}

// Duplicate providers are never repeated in the candidate list.
func TestFallbackCandidates_DeduplicatesPrimary(t *testing.T) {
	cfg := testConfig()

	// Requested provider == entry provider == default provider → must appear once.
	cands := fallbackCandidates("chat", "llamacpp", "gemma-2-2b", cfg)

	count := 0
	for _, c := range cands {
		if c.provider == "llamacpp" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected llamacpp exactly once, got %d times: %+v", count, cands)
	}
}

// Lexicographic ordering for remaining enabled+configured providers.
func TestFallbackCandidates_LexicographicTail(t *testing.T) {
	cfg := testConfig()
	cfg.Providers["gemma"] = appconfig.ProviderConfig{Enabled: true, APIKey: "sk-a", Model: "g"}
	cfg.Providers["zephyr"] = appconfig.ProviderConfig{Enabled: true, APIKey: "sk-z", Model: "z"}

	cands := fallbackCandidates("chat", "llamacpp", "gemma-2-2b", cfg)

	// Tail after llamacpp should be deepseek, gemma, zephyr (lexicographic), all before ollama? no ollama.
	tail := []string{}
	for _, c := range cands {
		if c.provider != "llamacpp" {
			tail = append(tail, c.provider)
		}
	}
	want := []string{"deepseek", "gemma", "zephyr"}
	for i := range want {
		if i >= len(tail) || tail[i] != want[i] {
			t.Errorf("tail[%d] = %v, want %v (full tail: %v)", i, tail, want, gotSafe(tail, i))
			break
		}
	}
}

func gotSafe(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return "<missing>"
}

type bindTrackingChatModel struct {
	tools []*schema.ToolInfo
}

func (m *bindTrackingChatModel) Generate(context.Context, []*schema.Message, ...einomodel.Option) (*schema.Message, error) {
	return &schema.Message{Role: schema.Assistant, Content: "ok"}, nil
}

func (m *bindTrackingChatModel) Stream(context.Context, []*schema.Message, ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, nil
}

func (m *bindTrackingChatModel) BindTools(tools []*schema.ToolInfo) error {
	m.tools = tools
	return nil
}

// [SPEC-AUTOFB-006] Concurrent GetClientWithOverride + BindTools must return isolated clients with zero data races.
func TestGetClientWithOverride_ConcurrentBindToolsNoRace(t *testing.T) {
	const providerName = "test-concurrent-bindtools"
	proxy.RegisterProvider(providerName, proxy.ProviderMetadata{Type: "api"}, func(ctx context.Context, cfg proxy.Config) (einomodel.ChatModel, error) {
		return &bindTrackingChatModel{}, nil
	})
	proxy.SetProviderHealth(providerName, true, nil)
	defer proxy.SetProviderHealth(providerName, false, nil)

	cfg := appconfig.DomourConfig{
		DefaultProvider: providerName,
		DefaultModel:    "mock-model",
		Providers: map[string]appconfig.ProviderConfig{
			providerName: {Enabled: true, APIKey: "sk-test", Model: "mock-model"},
		},
		Entries: map[string]appconfig.EntryConfig{
			"chat": {Provider: providerName, Model: "mock-model"},
		},
	}

	b := &localCognitorClient{}
	const workers = 16
	clients := make([]*proxy.Client, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			c, err := b.getClientWithOverride(context.Background(), "chat", providerName, "mock-model", cfg)
			if err != nil {
				errs[idx] = err
				return
			}
			if idx%2 == 0 {
				errs[idx] = c.BindTools(nil)
			} else {
				errs[idx] = c.BindTools([]*schema.ToolInfo{{Name: "probe"}})
			}
			clients[idx] = c
		}(i)
	}
	wg.Wait()

	seen := make(map[*proxy.Client]struct{}, workers)
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if clients[i] == nil {
			t.Fatalf("worker %d returned nil client", i)
		}
		if _, dup := seen[clients[i]]; dup {
			t.Fatalf("worker %d received shared *proxy.Client pointer", i)
		}
		seen[clients[i]] = struct{}{}
	}
}

func TestGetClientWithOverride_DaprModePrefersCloudDefaultWhenLocalUnhealthy(t *testing.T) {
	t.Setenv("DOMOUR_BRAIN_MODE", "dapr")
	proxy.SetProviderHealth("llamacpp", false, errors.New("connection refused"))
	t.Cleanup(func() {
		proxy.SetProviderHealth("llamacpp", true, nil)
	})

	cfg := appconfig.DomourConfig{
		DefaultProvider: "deepseek",
		DefaultModel:    "deepseek-v4-flash",
		Providers: map[string]appconfig.ProviderConfig{
			"llamacpp": {Enabled: true, BaseURL: "http://127.0.0.1:38082/v1", Model: "gemma-2-2b"},
			"deepseek": {Enabled: true, APIKey: "sk-ds", BaseURL: "https://api.deepseek.com", Model: "deepseek-v4-flash"},
		},
		Entries: map[string]appconfig.EntryConfig{
			"chat": {Provider: "llamacpp", Model: "gemma-2-2b"},
		},
	}

	cands := fallbackCandidates("chat", "", "", cfg)
	if len(cands) == 0 || cands[0].provider != "deepseek" {
		t.Fatalf("expected deepseek first in dapr mode when llamacpp is unhealthy, got %+v", cands)
	}

	client, err := resolveWithFallback(context.Background(), "chat", "", "", cfg,
		fakeBuild(), fakeReady("deepseek"))
	if err != nil {
		t.Fatalf("expected fallback to deepseek, got err: %v", err)
	}
	if client.Provider() != "deepseek" {
		t.Fatalf("expected resolved provider deepseek, got %q", client.Provider())
	}
	_ = os.Getenv("DOMOUR_BRAIN_MODE")
}
