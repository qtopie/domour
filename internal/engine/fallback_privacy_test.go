package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	appconfig "github.com/qtopie/domour/internal/config"
)

func TestResolveWithFallback_AC2_ExplicitMismatchErrorsNoSilentFallback(t *testing.T) {
	cfg := appconfig.DomourConfig{
		DefaultProvider: "llamacpp",
		Providers: map[string]appconfig.ProviderConfig{
			"llamacpp": {Enabled: true, BaseURL: "http://127.0.0.1:8080/v1", Model: "qwen"},
			"deepseek": {Enabled: true, BaseURL: "https://api.deepseek.com/v1", Model: "deepseek-chat"},
		},
	}

	ctx := security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		RequiredLevel: security.SensitivityS2,
		Source:        "session",
	})

	called := false
	_, err := resolveWithFallback(ctx, "chat", "deepseek", "deepseek-chat", cfg,
		func(ctx context.Context, e, p, m string) (*proxy.Client, error) {
			called = true
			return proxy.NewTestClient(p, m, nil), nil
		},
		func(ctx context.Context, c *proxy.Client) (bool, error) {
			return true, nil
		},
	)
	if !errors.Is(err, security.ErrPrivacyClearanceDenied) {
		t.Fatalf("expected ErrPrivacyClearanceDenied, got %v", err)
	}
	if called {
		t.Fatal("build must not be called or silently fall back to llamacpp on explicit mismatch")
	}
}

func TestResolveWithFallback_AC3_BlocksDaprCloudJumpWhenLocalUnhealthy(t *testing.T) {
	t.Setenv("DOMOUR_BRAIN_MODE", "dapr")
	cfg := appconfig.DomourConfig{
		DefaultProvider: "deepseek",
		DefaultModel:    "deepseek-chat",
		Entries: map[string]appconfig.EntryConfig{
			"chat": {Provider: "llamacpp", Model: "qwen"},
		},
		Providers: map[string]appconfig.ProviderConfig{
			"llamacpp": {Enabled: true, BaseURL: "http://127.0.0.1:8080/v1", Model: "qwen"},
			"deepseek": {Enabled: true, BaseURL: "https://api.deepseek.com/v1", Model: "deepseek-chat"},
		},
	}

	ctx := security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		RequiredLevel: security.SensitivityS2,
		Source:        "session",
	})

	var attempted []string
	_, err := resolveWithFallback(ctx, "chat", "", "", cfg,
		func(ctx context.Context, e, p, m string) (*proxy.Client, error) {
			attempted = append(attempted, p)
			return proxy.NewTestClient(p, m, nil), nil
		},
		func(ctx context.Context, c *proxy.Client) (bool, error) {
			if c.Provider() == "llamacpp" {
				return false, errors.New("connection refused")
			}
			return true, nil
		},
	)
	if err == nil {
		t.Fatal("expected error when local S3 model is unhealthy in S2 session")
	}
	for _, p := range attempted {
		if p == "deepseek" {
			t.Fatalf("deepseek (S1 public) must never be attempted in S2 session; attempted=%v", attempted)
		}
	}
}
