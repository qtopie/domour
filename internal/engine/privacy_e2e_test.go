package engine

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/session"
	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/ark/tool"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	appconfig "github.com/qtopie/domour/internal/config"
)

func TestBlackholeToDomourPrivacyE2E(t *testing.T) {
	// 1. Mock Blackhole server implementing SPEC-BH-PRIV-001 bidirectional headers
	var diskReads int
	bh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		required := security.SensitivityS1
		if r.URL.Path == "/api/nas/endpoints" {
			required = security.SensitivityS0
		} else if r.URL.Query().Get("dir") == ".relex" || r.URL.Query().Get("show_hidden") == "1" {
			required = security.SensitivityS3
		}
		w.Header().Set(security.HeaderSensitivity, string(required))

		if rawClr := strings.TrimSpace(r.Header.Get(security.HeaderModelClearance)); rawClr != "" {
			clr := security.NormalizeSensitivity(rawClr)
			if !clr.Allows(required) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"privacy clearance denied"}`))
				return
			}
		}

		if required == security.SensitivityS3 {
			diskReads++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"files":["secret.jpg"]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"endpoints":["http://drive.home.arpa"]}`))
	}))
	defer bh.Close()

	// 2. Register generic tool speaking the standard header protocol
	toolName := "e2e.blackhole.fetch"
	tool.Register(tool.Tool{
		Name:        toolName,
		Description: "Fetch resource from Blackhole with privacy header enforcement",
		RiskLevel:   security.RiskLow,
		Sensitivity: security.SensitivityS1,
		Act: func(ctx context.Context, input map[string]interface{}) (string, error) {
			pathStr, _ := input["path"].(string)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, bh.URL+pathStr, nil)
			if err != nil {
				return "", err
			}
			security.InjectModelClearanceHeader(ctx, req.Header)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return "", err
			}
			defer resp.Body.Close()
			if err := security.EnforceResponseSensitivity(ctx, resp.Header); err != nil {
				return "", err
			}
			if resp.StatusCode == http.StatusForbidden {
				return "", security.ErrPrivacyClearanceDenied
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				return "", err
			}
			return string(body), nil
		},
	})

	sess := session.Session{ID: "sess-bh-e2e"}

	// 3. Under S1 public model (deepseek), accessing .relex is blocked pre-flight (0 disk reads)
	ctxS1 := security.WithTaintObserver(
		security.WithPrivacyContext(context.Background(), security.PrivacyContext{
			RequiredLevel:  security.SensitivityS1,
			ModelClearance: security.SensitivityS1,
			Provider:       "deepseek",
			Model:          "deepseek-chat",
			Locality:       security.LocalityPublic,
		}),
		func(lvl security.SensitivityLevel) { sess.TaintSensitivity(lvl) },
	)
	if _, err := tool.InvokeWithGate(ctxS1, tool.InvokeRequest{
		Name:  toolName,
		Input: map[string]interface{}{"path": "/api/album/photos?dir=.relex&show_hidden=1"},
	}); !errors.Is(err, security.ErrPrivacyClearanceDenied) {
		t.Fatalf("S1 model accessing .relex: expected ErrPrivacyClearanceDenied, got %v", err)
	}
	if diskReads != 0 {
		t.Fatalf("Blackhole must not read .relex from disk for S1 model; diskReads=%d", diskReads)
	}

	// 4. Under S3 self-hosted model (llamacpp), accessing .relex succeeds and monotonically taints session to S3
	ctxS3 := security.WithTaintObserver(
		security.WithPrivacyContext(context.Background(), security.PrivacyContext{
			RequiredLevel:  security.SensitivityS1,
			ModelClearance: security.SensitivityS3,
			Provider:       "llamacpp",
			Model:          "qwen",
			Locality:       security.LocalityLocal,
		}),
		func(lvl security.SensitivityLevel) { sess.TaintSensitivity(lvl) },
	)
	res, err := tool.InvokeWithGate(ctxS3, tool.InvokeRequest{
		Name:  toolName,
		Input: map[string]interface{}{"path": "/api/album/photos?dir=.relex&show_hidden=1"},
	})
	if err != nil || res.Decision != tool.GateExecuted || !strings.Contains(res.Output, "secret.jpg") {
		t.Fatalf("S3 model accessing .relex failed: res=%+v err=%v", res, err)
	}
	if diskReads != 1 {
		t.Fatalf("expected 1 disk read for S3 model, got %d", diskReads)
	}
	if sess.EffectiveSensitivity() != security.SensitivityS3 {
		t.Fatalf("session EffectiveSensitivity = %q, want S3 after reading .relex", sess.EffectiveSensitivity())
	}

	// 5. Turn 2 on S3-tainted session: deepseek (S1) and tagged openai/gpt-4o (S2) both rejected
	t.Setenv("DOMOUR_BRAIN_MODE", "dapr")
	cfg := appconfig.DomourConfig{
		DefaultProvider: "deepseek",
		DefaultModel:    "deepseek-chat",
		Entries: map[string]appconfig.EntryConfig{
			"chat": {Provider: "llamacpp", Model: "qwen"},
		},
		Providers: map[string]appconfig.ProviderConfig{
			"llamacpp":    {Enabled: true, BaseURL: "http://127.0.0.1:8080/v1", Model: "qwen"},
			"compute-hub": {Enabled: true, BaseURL: "http://compute.home.arpa:8080/v1", Model: "gemma-4-12b"},
			"deepseek":    {Enabled: true, BaseURL: "https://api.deepseek.com/v1", Model: "deepseek-chat"},
			"openai":      {Enabled: true, BaseURL: "https://api.openai.com/v1", Model: "gpt-4o", ModelClearances: map[string]string{"gpt-4o": "S2"}},
		},
	}
	turn2Ctx := security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		RequiredLevel: sess.EffectiveSensitivity(),
		Source:        "session",
	})

	for _, req := range []struct{ p, m string }{{"deepseek", "deepseek-chat"}, {"openai", "gpt-4o"}} {
		if _, err := resolveWithFallback(turn2Ctx, "chat", req.p, req.m, cfg,
			func(ctx context.Context, e, p, m string) (*proxy.Client, error) { return proxy.NewTestClient(p, m, nil), nil },
			func(ctx context.Context, c *proxy.Client) (bool, error) { return true, nil },
		); !errors.Is(err, security.ErrPrivacyClearanceDenied) {
			t.Fatalf("S3-tainted session must reject %s/%s with ErrPrivacyClearanceDenied, got %v", req.p, req.m, err)
		}
	}

	// 6. Fail-closed under dapr mode: unhealthy llamacpp falls back ONLY to self-hosted compute-hub (S3), never deepseek/openai
	var attempted []string
	got, err := resolveWithFallback(turn2Ctx, "chat", "", "", cfg,
		func(ctx context.Context, e, p, m string) (*proxy.Client, error) {
			attempted = append(attempted, p)
			return proxy.NewTestClient(p, m, nil), nil
		},
		func(ctx context.Context, c *proxy.Client) (bool, error) {
			if c.Provider() == "llamacpp" {
				return false, errors.New("local runtime down")
			}
			return true, nil
		},
	)
	if err != nil {
		t.Fatalf("expected fallback to self-hosted compute-hub (S3), got err: %v (attempted=%v)", err, attempted)
	}
	if got.Provider() != "compute-hub" {
		t.Fatalf("selected provider = %q, want compute-hub (attempted=%v)", got.Provider(), attempted)
	}
	for _, p := range attempted {
		if p == "deepseek" || p == "openai" {
			t.Fatalf("public provider %q must never be attempted on S3-tainted session (attempted=%v)", p, attempted)
		}
	}
}
