package security

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// ErrPrivacyClearanceDenied is returned when data sensitivity exceeds the target model's clearance.
var ErrPrivacyClearanceDenied = errors.New("privacy clearance denied")

// Locality describes where a model endpoint executes.
type Locality string

const (
	LocalityLocal      Locality = "local"       // 本机进程 / loopback
	LocalityPrivateLAN Locality = "private_lan" // *.home.arpa 或 RFC1918 私网
	LocalityPublic     Locality = "public"      // 公网 API 或云端 CLI/SDK
)

// NormalizeLocality returns a canonical Locality or empty string if unrecognized.
func NormalizeLocality(raw string) Locality {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(LocalityLocal):
		return LocalityLocal
	case string(LocalityPrivateLAN):
		return LocalityPrivateLAN
	case string(LocalityPublic):
		return LocalityPublic
	default:
		return ""
	}
}

// Rank returns numeric order: S0=0, S1=1, S2=2, S3=3; unknown returns -1.
func (s SensitivityLevel) Rank() int {
	switch s {
	case SensitivityS0:
		return 0
	case SensitivityS1:
		return 1
	case SensitivityS2:
		return 2
	case SensitivityS3:
		return 3
	default:
		return -1
	}
}

// Allows reports whether a model cleared for `clearance` may process data of level `required`.
// Unknown required or clearance level fails closed (returns false).
func (s SensitivityLevel) Allows(required SensitivityLevel) bool {
	reqRank := required.Rank()
	clrRank := s.Rank()
	if reqRank < 0 || clrRank < 0 {
		return false
	}
	return clrRank >= reqRank
}

// NormalizeSensitivity trims and uppercases a raw sensitivity string ("S0".."S3").
// Returns SensitivityUnknown if empty or unrecognized.
func NormalizeSensitivity(raw string) SensitivityLevel {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case string(SensitivityS0):
		return SensitivityS0
	case string(SensitivityS1):
		return SensitivityS1
	case string(SensitivityS2):
		return SensitivityS2
	case string(SensitivityS3):
		return SensitivityS3
	default:
		return SensitivityUnknown
	}
}

// MaxSensitivityLevel returns the higher-ranked valid sensitivity level.
// If only one is valid, returns that one; if neither is valid, returns SensitivityUnknown.
func MaxSensitivityLevel(a, b SensitivityLevel) SensitivityLevel {
	ra, rb := a.Rank(), b.Rank()
	switch {
	case ra < 0 && rb < 0:
		return SensitivityUnknown
	case ra < 0:
		return b
	case rb < 0:
		return a
	case ra >= rb:
		return a
	default:
		return b
	}
}

// PrivacyContext propagates the active sensitivity requirement and resolved model clearance along execution paths.
type PrivacyContext struct {
	RequiredLevel  SensitivityLevel `json:"required_level,omitempty"`
	ModelClearance SensitivityLevel `json:"model_clearance,omitempty"`
	Provider       string           `json:"provider,omitempty"`
	Model          string           `json:"model,omitempty"`
	Locality       Locality         `json:"locality,omitempty"`
	Source         string           `json:"source,omitempty"`
}

type privacyContextKey struct{}

// WithPrivacyContext returns a child context carrying pc.
func WithPrivacyContext(ctx context.Context, pc PrivacyContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, privacyContextKey{}, pc)
}

// PrivacyContextFromContext extracts PrivacyContext from ctx if present.
func PrivacyContextFromContext(ctx context.Context) (PrivacyContext, bool) {
	if ctx == nil {
		return PrivacyContext{}, false
	}
	pc, ok := ctx.Value(privacyContextKey{}).(PrivacyContext)
	return pc, ok
}

// PrivacyViolationError provides structured diagnostics when clearance check fails.
type PrivacyViolationError struct {
	RequiredLevel  SensitivityLevel `json:"required_level"`
	Provider       string           `json:"provider"`
	Model          string           `json:"model,omitempty"`
	ModelClearance SensitivityLevel `json:"model_clearance"`
	Locality       Locality         `json:"locality"`
	Reason         string           `json:"reason"`
	Hint           string           `json:"hint"`
}

func (e *PrivacyViolationError) Error() string {
	return fmt.Sprintf("%s: required=%s provider=%s model=%s clearance=%s locality=%s (%s; %s)",
		ErrPrivacyClearanceDenied, e.RequiredLevel, e.Provider, e.Model, e.ModelClearance, e.Locality, e.Reason, e.Hint)
}

func (e *PrivacyViolationError) Unwrap() error { return ErrPrivacyClearanceDenied }

// InferLocality classifies a provider/baseURL endpoint into local, private_lan, or public.
func InferLocality(provider, baseURL string) Locality {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "llamacpp", "llama.cpp", "llama_cpp", "ollama", "dapr-actor":
		return LocalityLocal
	}

	rawURL := strings.TrimSpace(baseURL)
	if rawURL != "" {
		if u, err := url.Parse(rawURL); err == nil {
			host := strings.ToLower(strings.TrimSpace(u.Hostname()))
			if host != "" {
				if host == "localhost" || host == "127.0.0.1" || host == "::1" {
					return LocalityLocal
				}
				if ip := net.ParseIP(host); ip != nil {
					if ip.IsLoopback() {
						return LocalityLocal
					}
					if ip.IsPrivate() {
						return LocalityPrivateLAN
					}
				}
				if host == "home.arpa" || strings.HasSuffix(host, ".home.arpa") {
					return LocalityPrivateLAN
				}
			}
		}
	}

	return LocalityPublic
}

// ResolveClearance computes the effective SensitivityLevel clearance and Locality for a provider/model.
// Priority: cfgModelClearances[model] > cfgMaxSens > locality default (local/private_lan -> S3, public -> S1).
// Public models are strictly prevented from being cleared for S3.
func ResolveClearance(provider, model, baseURL, cfgLocality, cfgMaxSens string, cfgModelClearances map[string]string) (SensitivityLevel, Locality, error) {
	loc := NormalizeLocality(cfgLocality)
	if loc == "" {
		loc = InferLocality(provider, baseURL)
	}

	clearance := SensitivityS1
	if loc == LocalityLocal || loc == LocalityPrivateLAN {
		clearance = SensitivityS3
	}

	if raw := strings.TrimSpace(cfgMaxSens); raw != "" {
		norm := NormalizeSensitivity(raw)
		if norm == SensitivityUnknown {
			return SensitivityUnknown, loc, fmt.Errorf("invalid max_sensitivity %q for provider %q", cfgMaxSens, provider)
		}
		clearance = norm
	}

	if m := strings.TrimSpace(model); m != "" && len(cfgModelClearances) > 0 {
		rawOverride, found := cfgModelClearances[m]
		if !found {
			for k, v := range cfgModelClearances {
				if strings.EqualFold(strings.TrimSpace(k), m) {
					rawOverride = v
					found = true
					break
				}
			}
		}
		if found && strings.TrimSpace(rawOverride) != "" {
			norm := NormalizeSensitivity(rawOverride)
			if norm == SensitivityUnknown {
				return SensitivityUnknown, loc, fmt.Errorf("invalid model_clearances[%q]=%q for provider %q", m, rawOverride, provider)
			}
			clearance = norm
		}
	}

	if loc == LocalityPublic && clearance == SensitivityS3 {
		return SensitivityUnknown, loc, &PrivacyViolationError{
			RequiredLevel:  SensitivityS3,
			Provider:       provider,
			Model:          model,
			ModelClearance: clearance,
			Locality:       loc,
			Reason:         "public model cannot be cleared for S3",
			Hint:           "S3 is restricted to self-hosted local/private_lan models; set max_sensitivity <= S2 for public providers",
		}
	}

	return clearance, loc, nil
}

// ClearanceResolver resolves the configured SensitivityLevel clearance and Locality for a provider/model.
type ClearanceResolver func(provider, model string) (SensitivityLevel, Locality, error)

var (
	clearanceResolverMu sync.RWMutex
	clearanceResolver   ClearanceResolver
)

// SetClearanceResolver installs a host/config-backed clearance resolver (nil restores default resolution).
func SetClearanceResolver(fn ClearanceResolver) {
	clearanceResolverMu.Lock()
	defer clearanceResolverMu.Unlock()
	clearanceResolver = fn
}

// ResolveConfiguredClearance delegates to the registered ClearanceResolver when present,
// falling back to default locality-based resolution otherwise.
func ResolveConfiguredClearance(provider, model string) (SensitivityLevel, Locality, error) {
	clearanceResolverMu.RLock()
	fn := clearanceResolver
	clearanceResolverMu.RUnlock()
	if fn != nil {
		return fn(provider, model)
	}
	return ResolveClearance(provider, model, "", "", "", nil)
}

// TaintObserver is invoked when an action accesses data of a given SensitivityLevel
// so the enclosing session can monotonically raise MaxSensitivitySeen.
type TaintObserver func(level SensitivityLevel)

type taintObserverKey struct{}

// WithTaintObserver attaches a TaintObserver callback to ctx.
func WithTaintObserver(ctx context.Context, fn TaintObserver) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, taintObserverKey{}, fn)
}

// NotifyTaint invokes the TaintObserver on ctx when present and level is valid (S0..S3).
func NotifyTaint(ctx context.Context, level SensitivityLevel) {
	if ctx == nil {
		return
	}
	norm := NormalizeSensitivity(string(level))
	if norm == SensitivityUnknown {
		return
	}
	if fn, ok := ctx.Value(taintObserverKey{}).(TaintObserver); ok && fn != nil {
		fn(norm)
	}
}

// Standard HTTP headers for source-declared data sensitivity and model clearance pre-flight (RFC-0024).
const (
	HeaderSensitivity    = "X-Cosmos-Sensitivity"
	HeaderModelClearance = "X-Cosmos-Model-Clearance"
)

// InjectModelClearanceHeader writes X-Cosmos-Model-Clearance to h when ctx carries a valid ModelClearance.
func InjectModelClearanceHeader(ctx context.Context, h http.Header) {
	if h == nil {
		return
	}
	pc, ok := PrivacyContextFromContext(ctx)
	if !ok || pc.ModelClearance.Rank() < 0 {
		return
	}
	h.Set(HeaderModelClearance, string(pc.ModelClearance))
}

// EnforceResponseSensitivity validates X-Cosmos-Sensitivity on an HTTP response header against ctx's ModelClearance.
// On mismatch (or unrecognized sensitivity when ModelClearance is set), it returns *PrivacyViolationError.
// On match, it notifies any TaintObserver on ctx so the enclosing session is monotonically locked.
func EnforceResponseSensitivity(ctx context.Context, h http.Header) error {
	if h == nil {
		return nil
	}
	raw := strings.TrimSpace(h.Get(HeaderSensitivity))
	if raw == "" {
		return nil
	}
	respSens := NormalizeSensitivity(raw)
	pc, hasPrivacy := PrivacyContextFromContext(ctx)
	if respSens == SensitivityUnknown {
		if hasPrivacy && pc.ModelClearance != "" {
			return &PrivacyViolationError{
				RequiredLevel:  SensitivityUnknown,
				Provider:       pc.Provider,
				Model:          pc.Model,
				ModelClearance: pc.ModelClearance,
				Locality:       pc.Locality,
				Reason:         fmt.Sprintf("unrecognized %s header value %q", HeaderSensitivity, raw),
				Hint:           "discard response and verify data source emits S0..S3",
			}
		}
		return nil
	}
	if hasPrivacy && pc.ModelClearance != "" && !pc.ModelClearance.Allows(respSens) {
		return &PrivacyViolationError{
			RequiredLevel:  respSens,
			Provider:       pc.Provider,
			Model:          pc.Model,
			ModelClearance: pc.ModelClearance,
			Locality:       pc.Locality,
			Reason:         fmt.Sprintf("data source declared %s which exceeds active model clearance", respSens),
			Hint:           fmt.Sprintf("switch to a self-hosted model or a provider cleared >= %s", respSens),
		}
	}
	NotifyTaint(ctx, respSens)
	return nil
}
