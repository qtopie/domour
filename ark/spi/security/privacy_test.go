package security

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestSensitivityRankAndAllows(t *testing.T) {
	cases := []struct {
		level SensitivityLevel
		want  int
	}{
		{SensitivityS0, 0},
		{SensitivityS1, 1},
		{SensitivityS2, 2},
		{SensitivityS3, 3},
		{SensitivityUnknown, -1},
		{SensitivityLevel("S9"), -1},
	}
	for _, tc := range cases {
		if got := tc.level.Rank(); got != tc.want {
			t.Errorf("%q.Rank() = %d, want %d", tc.level, got, tc.want)
		}
	}

	if !SensitivityS3.Allows(SensitivityS2) {
		t.Error("S3 should allow S2")
	}
	if !SensitivityS1.Allows(SensitivityS1) {
		t.Error("S1 should allow S1")
	}
	if SensitivityS1.Allows(SensitivityS2) {
		t.Error("S1 must not allow S2")
	}
	if SensitivityS3.Allows(SensitivityUnknown) {
		t.Error("unknown required level must fail closed")
	}
	if SensitivityUnknown.Allows(SensitivityS0) {
		t.Error("unknown clearance must fail closed")
	}
}

func TestMaxSensitivityLevel(t *testing.T) {
	if got := MaxSensitivityLevel(SensitivityS1, SensitivityS2); got != SensitivityS2 {
		t.Errorf("got %q, want S2", got)
	}
	if got := MaxSensitivityLevel(SensitivityUnknown, SensitivityS2); got != SensitivityS2 {
		t.Errorf("got %q, want S2", got)
	}
	if got := MaxSensitivityLevel(SensitivityS3, SensitivityUnknown); got != SensitivityS3 {
		t.Errorf("got %q, want S3", got)
	}
	if got := MaxSensitivityLevel(SensitivityUnknown, SensitivityUnknown); got != SensitivityUnknown {
		t.Errorf("got %q, want unknown", got)
	}
}

func TestInferLocality(t *testing.T) {
	cases := []struct {
		provider string
		baseURL  string
		want     Locality
	}{
		{"llamacpp", "", LocalityLocal},
		{"llama.cpp", "", LocalityLocal},
		{"ollama", "", LocalityLocal},
		{"dapr-actor", "", LocalityLocal},
		{"custom-api", "http://127.0.0.1:8080/v1", LocalityLocal},
		{"custom-api", "http://localhost:11434/v1", LocalityLocal},
		{"custom-api", "http://[::1]:8080/v1", LocalityLocal},
		{"custom-api", "http://llm.home.arpa:8080/v1", LocalityPrivateLAN},
		{"custom-api", "http://192.168.50.10:8080/v1", LocalityPrivateLAN},
		{"custom-api", "http://10.0.0.5:8080/v1", LocalityPrivateLAN},
		{"custom-api", "http://172.16.1.2:8080/v1", LocalityPrivateLAN},
		{"deepseek", "https://api.deepseek.com/v1", LocalityPublic},
		{"agy-sdk", "", LocalityPublic},
		{"qodercli", "", LocalityPublic},
		{"agy-cli", "", LocalityPublic},
	}
	for _, tc := range cases {
		if got := InferLocality(tc.provider, tc.baseURL); got != tc.want {
			t.Errorf("InferLocality(%q, %q) = %q, want %q", tc.provider, tc.baseURL, got, tc.want)
		}
	}
}

func TestResolveClearance_DefaultsOverridesAndPublicS3Guard(t *testing.T) {
	// Self-hosted defaults to S3
	clr, loc, err := ResolveClearance("llamacpp", "qwen", "", "", "", nil)
	if err != nil || loc != LocalityLocal || clr != SensitivityS3 {
		t.Fatalf("llamacpp got (%q, %q, %v), want (S3, local, nil)", clr, loc, err)
	}

	clr, loc, err = ResolveClearance("lan-llm", "qwen", "http://llm.home.arpa:8080", "", "", nil)
	if err != nil || loc != LocalityPrivateLAN || clr != SensitivityS3 {
		t.Fatalf("home.arpa got (%q, %q, %v), want (S3, private_lan, nil)", clr, loc, err)
	}

	// Public defaults to S1
	clr, loc, err = ResolveClearance("deepseek", "deepseek-chat", "https://api.deepseek.com", "", "", nil)
	if err != nil || loc != LocalityPublic || clr != SensitivityS1 {
		t.Fatalf("deepseek got (%q, %q, %v), want (S1, public, nil)", clr, loc, err)
	}

	// Override priority: model_clearances > max_sensitivity > default
	clr, loc, err = ResolveClearance("openai", "gpt-4o", "https://api.openai.com", "", "S0", map[string]string{"GPT-4o": "s2"})
	if err != nil || loc != LocalityPublic || clr != SensitivityS2 {
		t.Fatalf("openai/gpt-4o got (%q, %q, %v), want (S2, public, nil)", clr, loc, err)
	}
	clr, loc, err = ResolveClearance("openai", "gpt-3.5", "https://api.openai.com", "", "S0", map[string]string{"gpt-4o": "S2"})
	if err != nil || loc != LocalityPublic || clr != SensitivityS0 {
		t.Fatalf("openai/gpt-3.5 got (%q, %q, %v), want (S0, public, nil)", clr, loc, err)
	}

	// Public models may be explicitly granted S3 ("full permission") by the user
	clr, loc, err = ResolveClearance("openai", "gpt-4o", "https://api.openai.com", "", "S3", nil)
	if err != nil || loc != LocalityPublic || clr != SensitivityS3 {
		t.Fatalf("explicit public S3 got (%q, %q, %v), want (S3, public, nil)", clr, loc, err)
	}
	clr, loc, err = ResolveClearance("deepseek", "deepseek-chat", "https://api.deepseek.com", "", "", map[string]string{"deepseek-chat": "S3"})
	if err != nil || loc != LocalityPublic || clr != SensitivityS3 {
		t.Fatalf("explicit public model S3 override got (%q, %q, %v), want (S3, public, nil)", clr, loc, err)
	}

	// Invalid tag fails closed
	if _, _, err := ResolveClearance("openai", "gpt-4o", "", "", "INVALID", nil); err == nil {
		t.Fatal("expected error for invalid max_sensitivity")
	}
}

func TestPrivacyContextPropagation(t *testing.T) {
	if _, ok := PrivacyContextFromContext(context.Background()); ok {
		t.Fatal("expected no PrivacyContext on bare context")
	}
	want := PrivacyContext{
		RequiredLevel:  SensitivityS2,
		ModelClearance: SensitivityS3,
		Provider:       "llamacpp",
		Model:          "qwen",
		Locality:       LocalityLocal,
		Source:         "session",
	}
	ctx := WithPrivacyContext(context.Background(), want)
	got, ok := PrivacyContextFromContext(ctx)
	if !ok || got != want {
		t.Fatalf("got (%+v, %v), want (%+v, true)", got, ok, want)
	}
}

func TestResolveConfiguredClearance_CustomResolver(t *testing.T) {
	t.Cleanup(func() { SetClearanceResolver(nil) })

	// Without custom resolver, claude defaults to S1 public
	clr, loc, err := ResolveConfiguredClearance("claude", "claude-sonnet")
	if err != nil || clr != SensitivityS1 || loc != LocalityPublic {
		t.Fatalf("default got (%q, %q, %v), want (S1, public, nil)", clr, loc, err)
	}

	// Custom resolver elevates tagged provider to S2
	SetClearanceResolver(func(provider, model string) (SensitivityLevel, Locality, error) {
		if provider == "claude" {
			return SensitivityS2, LocalityPublic, nil
		}
		return ResolveClearance(provider, model, "", "", "", nil)
	})

	clr, loc, err = ResolveConfiguredClearance("claude", "claude-sonnet")
	if err != nil || clr != SensitivityS2 || loc != LocalityPublic {
		t.Fatalf("custom got (%q, %q, %v), want (S2, public, nil)", clr, loc, err)
	}
}

func TestHTTPPrivacyHeaders(t *testing.T) {
	ctxS1 := WithPrivacyContext(context.Background(), PrivacyContext{
		ModelClearance: SensitivityS1,
		Provider:       "deepseek",
		Model:          "deepseek-chat",
		Locality:       LocalityPublic,
	})
	reqH := http.Header{}
	InjectModelClearanceHeader(ctxS1, reqH)
	if got := reqH.Get(HeaderModelClearance); got != "S1" {
		t.Fatalf("InjectModelClearanceHeader = %q, want S1", got)
	}

	// S3 response on S1 model -> ErrPrivacyClearanceDenied
	respS3 := http.Header{}
	respS3.Set(HeaderSensitivity, "S3")
	if err := EnforceResponseSensitivity(ctxS1, respS3); !errors.Is(err, ErrPrivacyClearanceDenied) {
		t.Fatalf("expected ErrPrivacyClearanceDenied for S3 response on S1 model, got %v", err)
	}

	// S3 response on S3 model -> allowed and triggers TaintObserver(S3)
	var tainted SensitivityLevel
	ctxS3 := WithTaintObserver(WithPrivacyContext(context.Background(), PrivacyContext{
		ModelClearance: SensitivityS3,
		Provider:       "llamacpp",
		Locality:       LocalityLocal,
	}), func(lvl SensitivityLevel) { tainted = lvl })
	if err := EnforceResponseSensitivity(ctxS3, respS3); err != nil {
		t.Fatalf("expected S3 model to allow S3 response, got %v", err)
	}
	if tainted != SensitivityS3 {
		t.Fatalf("expected TaintObserver(S3), got %q", tainted)
	}
}
