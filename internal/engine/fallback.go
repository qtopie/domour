package engine

import (
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"

	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	appconfig "github.com/qtopie/domour/internal/config"
)

// fallbackCandidate is a provider/model pair to try during auto-fallback.
type fallbackCandidate struct {
	provider string
	model    string
}

// buildClientFunc builds a *proxy.Client for an entry + provider + model.
type buildClientFunc func(ctx context.Context, entry, provider, model string) (*proxy.Client, error)

// readyFunc reports whether a client is ready for use.
type readyFunc func(ctx context.Context, c *proxy.Client) (bool, error)

// fallbackCandidates returns the priority-ordered candidate list for a request.
//
// Priority order (highest first):
//  1. The requested provider (with requested model, or its configured model).
//  2. The entry's configured provider, if different from #1.
//  3. The default provider, if different from #1/#2.
//  4. Remaining enabled providers that have an api_key or base_url, in
//     lexicographic provider-name order.
//
// Disabled providers and providers with neither api_key nor base_url are
// never considered. The primary provider is never duplicated.
func fallbackCandidates(entry, requestedProvider, requestedModel string, cfg appconfig.DomourConfig) []fallbackCandidate {
	seen := make(map[string]bool)
	var out []fallbackCandidate
	add := func(p, m string) {
		p = strings.TrimSpace(p)
		m = strings.TrimSpace(m)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, fallbackCandidate{provider: p, model: m})
	}

	// 1. Requested provider (with requested model, or its configured model).
	add(requestedProvider, requestedModel)
	if len(out) > 0 && out[0].model == "" {
		out[0].model = cfg.ProviderModel(out[0].provider)
	}

	// 2. Entry's configured provider (unless in dapr mode and entry is an unhealthy local provider,
	// in which case prefer the cloud default provider first).
	entry = strings.ToLower(strings.TrimSpace(entry))
	daprMode := strings.EqualFold(strings.TrimSpace(os.Getenv("DOMOUR_BRAIN_MODE")), "dapr")
	ep := cfg.EntryProvider(entry)
	dp := cfg.DefaultProviderName()
	if daprMode && strings.TrimSpace(requestedProvider) == "" &&
		ep != "" && proxy.IsLocalInferenceProvider(ep) && !proxy.IsProviderHealthy(ep) &&
		dp != "" && !proxy.IsLocalInferenceProvider(dp) {
		dm := cfg.DefaultModelName()
		if dm == "" {
			dm = cfg.ProviderModel(dp)
		}
		add(dp, dm)
	}
	if ep != "" && !seen[ep] {
		em := cfg.EntryModel(entry)
		if em == "" {
			em = cfg.ProviderModel(ep)
		}
		add(ep, em)
	}

	// 3. Default provider.
	if dp != "" && !seen[dp] {
		dm := cfg.DefaultModelName()
		if dm == "" {
			dm = cfg.ProviderModel(dp)
		}
		add(dp, dm)
	}

	// 4. Remaining enabled + configured providers, lexicographic order.
	var rest []string
	for name, pc := range cfg.Providers {
		norm := strings.ToLower(strings.TrimSpace(name))
		if seen[norm] {
			continue
		}
		if !pc.Enabled {
			continue
		}
		if strings.TrimSpace(pc.APIKey) == "" && strings.TrimSpace(pc.BaseURL) == "" {
			continue
		}
		rest = append(rest, norm)
	}
	sort.Strings(rest)
	for _, name := range rest {
		pc := cfg.Providers[name]
		m := pc.Model
		if len(pc.Models) > 0 {
			m = pc.Models[0]
		}
		add(name, m)
	}

	return out
}

// resolveWithFallback tries the candidate list in priority order and returns
// the first client that builds successfully and passes its live readiness probe.
// If the primary provider fails either build or readiness check, the gateway
// transparently falls back to remaining candidates in priority order.
// If no candidate works, it returns the primary error (from the first
// candidate's failure).
func resolveWithFallback(ctx context.Context, entry, requestedProvider, requestedModel string, cfg appconfig.DomourConfig, build buildClientFunc, ready readyFunc) (*proxy.Client, error) {
	candidates := fallbackCandidates(entry, requestedProvider, requestedModel, cfg)

	if pc, hasPrivacy := security.PrivacyContextFromContext(ctx); hasPrivacy && pc.RequiredLevel != "" {
		reqLevel := pc.RequiredLevel
		// AC-2: Explicit requested provider below required level fails immediately (no silent fallback).
		if reqProv := strings.TrimSpace(requestedProvider); reqProv != "" {
			reqMod := strings.TrimSpace(requestedModel)
			if reqMod == "" {
				reqMod = cfg.ProviderModel(reqProv)
			}
			clr, loc, err := cfg.ResolveProviderClearance(reqProv, reqMod)
			if err != nil {
				return nil, err
			}
			if !clr.Allows(reqLevel) {
				return nil, &security.PrivacyViolationError{
					RequiredLevel:  reqLevel,
					Provider:       reqProv,
					Model:          reqMod,
					ModelClearance: clr,
					Locality:       loc,
					Reason:         "requested model clearance is below required sensitivity",
					Hint:           fmt.Sprintf("switch to a self-hosted model or a provider tagged >= %s", reqLevel),
				}
			}
		}

		// AC-3: Strictly filter candidates to compliant clearances only (blocks daprMode cloud jump).
		filtered := make([]fallbackCandidate, 0, len(candidates))
		for _, cand := range candidates {
			clr, _, err := cfg.ResolveProviderClearance(cand.provider, cand.model)
			if err != nil || !clr.Allows(reqLevel) {
				continue
			}
			filtered = append(filtered, cand)
		}
		if len(filtered) == 0 {
			return nil, &security.PrivacyViolationError{
				RequiredLevel: reqLevel,
				Provider:      strings.TrimSpace(requestedProvider),
				Model:         strings.TrimSpace(requestedModel),
				Reason:        "no configured provider meets required sensitivity clearance",
				Hint:          fmt.Sprintf("configure a self-hosted model or tag a trusted provider with max_sensitivity >= %s", reqLevel),
			}
		}
		candidates = filtered
	}

	var primaryErr error
	for i, cand := range candidates {
		cl, err := build(ctx, entry, cand.provider, cand.model)
		if err != nil {
			if i == 0 {
				primaryErr = err
				log.Printf("[Cognitor] Primary provider %q unavailable, trying fallbacks: %v", cand.provider, err)
			} else {
				log.Printf("[Cognitor] Fallback provider %q unavailable: %v", cand.provider, err)
			}
			continue
		}

		ok, rerr := ready(ctx, cl)
		if !ok || rerr != nil {
			verr := rerr
			if verr == nil {
				verr = fmt.Errorf("provider %s is not ready", cand.provider)
			}
			if i == 0 {
				primaryErr = verr
				log.Printf("[Cognitor] Primary provider %q not ready, trying fallbacks: %v", cand.provider, verr)
			} else {
				log.Printf("[Cognitor] Fallback provider %q not ready: %v", cand.provider, verr)
			}
			continue
		}

		if i > 0 {
			log.Printf("[Cognitor] Auto-fallback selected provider=%q model=%q (primary was %q)", cand.provider, cand.model, candidates[0].provider)
		}
		return cl, nil
	}

	if primaryErr == nil {
		primaryErr = fmt.Errorf("no usable provider found for entry %q", entry)
	}
	return nil, primaryErr
}
