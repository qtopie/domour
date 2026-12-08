package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiscoverModelsOpenAICompatible(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path = %q, want /v1/models", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1"},{"id":"gpt-5"}]}`))
	}))
	defer server.Close()

	result, err := DiscoverModels(context.Background(), &Config{Provider: "openai", BaseURL: server.URL + "/v1"})
	if err != nil {
		t.Fatalf("DiscoverModels() error = %v", err)
	}
	if result.Provider != "openai" {
		t.Fatalf("Provider = %q, want openai", result.Provider)
	}
	if len(result.Models) != 2 || result.Models[0] != "gpt-4.1" || result.Models[1] != "gpt-5" {
		t.Fatalf("Models = %#v, want [gpt-4.1 gpt-5]", result.Models)
	}
}

func TestDiscoverModelsDeepSeek(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path = %q, want /v1/models", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat"},{"id":"deepseek-v4-flash"},{"id":"deepseek-v4-pro"}]}`))
	}))
	defer server.Close()

	result, err := DiscoverModels(context.Background(), &Config{Provider: "deepseek", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("DiscoverModels() error = %v", err)
	}
	if result.Provider != "deepseek" {
		t.Fatalf("Provider = %q, want deepseek", result.Provider)
	}
	if len(result.Models) != 3 || result.Models[0] != "deepseek-chat" || result.Models[1] != "deepseek-v4-flash" || result.Models[2] != "deepseek-v4-pro" {
		t.Fatalf("Models = %#v, want [deepseek-chat deepseek-v4-flash deepseek-v4-pro]", result.Models)
	}
}

func TestDiscoverModelsLlamaCpp(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path = %q, want /v1/models", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"phi4-mini"},{"id":"llama3.2"}]}`))
	}))
	defer server.Close()

	result, err := DiscoverModels(context.Background(), &Config{Provider: "llamacpp", BaseURL: server.URL + "/v1"})
	if err != nil {
		t.Fatalf("DiscoverModels() error = %v", err)
	}
	if len(result.Models) != 2 || result.Models[0] != "llama3.2" || result.Models[1] != "phi4-mini" {
		t.Fatalf("Models = %#v, want sorted llamacpp models", result.Models)
	}
}

func TestDiscoverModelsGemini(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" {
			t.Fatalf("path = %q, want /v1beta/models", r.URL.Path)
		}
		if r.URL.Query().Get("key") != "gem-key" {
			t.Fatalf("key = %q, want gem-key", r.URL.Query().Get("key"))
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-2.5-pro","supportedGenerationMethods":["generateContent"]},{"name":"models/text-embedding-004","supportedGenerationMethods":["embedContent"]}]}`))
	}))
	defer server.Close()

	result, err := DiscoverModels(context.Background(), &Config{Provider: "gemini", BaseURL: server.URL, APIKey: "gem-key"})
	if err != nil {
		t.Fatalf("DiscoverModels() error = %v", err)
	}
	if len(result.Models) != 1 || result.Models[0] != "gemini-2.5-pro" {
		t.Fatalf("Models = %#v, want [gemini-2.5-pro]", result.Models)
	}
}

func TestDiscoverModelsCLIUnsupported(t *testing.T) {
	t.Parallel()

	_, err := DiscoverModels(context.Background(), &Config{Provider: "github-copilot-cli"})
	if !errors.Is(err, ErrModelDiscoveryUnsupported) {
		t.Fatalf("DiscoverModels() error = %v, want ErrModelDiscoveryUnsupported", err)
	}
}

func TestResolveLlamaCppBaseURL(t *testing.T) {
	t.Setenv("DOMOUR_LLAMACPP_BASE_URL", "http://127.0.0.1:38082/v1")

	if got := ResolveLlamaCppBaseURL("http://127.0.0.1:19999/v1"); got != "http://127.0.0.1:19999/v1" {
		t.Fatalf("configured URL should win, got %q", got)
	}
	if got := ResolveLlamaCppBaseURL(""); got != "http://127.0.0.1:38082/v1" {
		t.Fatalf("env URL should win over default, got %q", got)
	}

	t.Setenv("DOMOUR_LLAMACPP_BASE_URL", "")
	if got := ResolveLlamaCppBaseURL(""); got != DefaultLlamaCppBaseURL {
		t.Fatalf("expected DefaultLlamaCppBaseURL %q, got %q", DefaultLlamaCppBaseURL, got)
	}
}

func TestDiscoverModelsRetryOnTransientFailure(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-v4-flash"}]}`))
	}))
	defer server.Close()

	result, err := DiscoverModels(context.Background(), &Config{Provider: "deepseek", BaseURL: server.URL})
	if err != nil {
		t.Fatalf("DiscoverModels() error = %v, want retry recovery", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts.Load())
	}
	if len(result.Models) != 1 || result.Models[0] != "deepseek-v4-flash" {
		t.Fatalf("Models = %#v, want [deepseek-v4-flash]", result.Models)
	}
}

func TestDiscoverModelsContextCancelDuringRetry(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := DiscoverModels(ctx, &Config{Provider: "deepseek", BaseURL: server.URL})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}
