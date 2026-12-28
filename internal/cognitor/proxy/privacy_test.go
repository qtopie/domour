package proxy

import (
	"errors"
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
	appconfig "github.com/qtopie/domour/internal/config"
)

func TestPublicCLIProvidersNoLongerTrustComplete(t *testing.T) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	for _, name := range []string{"qodercli", "agy-cli", "agy-sdk"} {
		entry, ok := registry[name]
		if !ok {
			t.Fatalf("expected provider %q registered", name)
		}
		if entry.Metadata.Trust == TrustComplete {
			t.Errorf("provider %q must not default to TrustComplete", name)
		}
	}
}

func TestConfigResolveProviderClearance_AC1(t *testing.T) {
	cfg := appconfig.DomourConfig{
		Providers: map[string]appconfig.ProviderConfig{
			"llamacpp": {
				Enabled: true,
				BaseURL: "http://127.0.0.1:8080/v1",
			},
			"lan-llm": {
				Enabled: true,
				BaseURL: "http://llm.home.arpa:8080/v1",
			},
			"deepseek": {
				Enabled: true,
				BaseURL: "https://api.deepseek.com/v1",
			},
			"openai": {
				Enabled: true,
				BaseURL: "https://api.openai.com/v1",
				ModelClearances: map[string]string{
					"gpt-4o": "S2",
				},
			},
			"bad-public": {
				Enabled:        true,
				BaseURL:        "https://api.example.com/v1",
				MaxSensitivity: "S3",
			},
		},
	}

	checks := []struct {
		provider string
		model    string
		wantClr  security.SensitivityLevel
		wantLoc  security.Locality
	}{
		{"llamacpp", "qwen", security.SensitivityS3, security.LocalityLocal},
		{"lan-llm", "qwen", security.SensitivityS3, security.LocalityPrivateLAN},
		{"deepseek", "deepseek-chat", security.SensitivityS1, security.LocalityPublic},
		{"agy-sdk", "gemini-4", security.SensitivityS1, security.LocalityPublic},
		{"qodercli", "default", security.SensitivityS1, security.LocalityPublic},
		{"openai", "gpt-4o", security.SensitivityS2, security.LocalityPublic},
		{"openai", "gpt-4o-mini", security.SensitivityS1, security.LocalityPublic},
	}
	for _, tc := range checks {
		clr, loc, err := cfg.ResolveProviderClearance(tc.provider, tc.model)
		if err != nil {
			t.Fatalf("%s/%s unexpected err: %v", tc.provider, tc.model, err)
		}
		if clr != tc.wantClr || loc != tc.wantLoc {
			t.Errorf("%s/%s got (%q, %q), want (%q, %q)", tc.provider, tc.model, clr, loc, tc.wantClr, tc.wantLoc)
		}
	}

	if _, _, err := cfg.ResolveProviderClearance("bad-public", "m1"); !errors.Is(err, security.ErrPrivacyClearanceDenied) {
		t.Fatalf("expected ErrPrivacyClearanceDenied for public S3 provider, got %v", err)
	}
}
