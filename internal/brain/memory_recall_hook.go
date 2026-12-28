package brain

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
	runtimespi "github.com/qtopie/domour/ark/spi/runtime"
	"github.com/qtopie/domour/ark/spi/security"
)

// DeepMemoryPreTurnHook implements runtime.PreTurnHook to inject high-confidence,
// relevant lessons from DeepMemoryStore before reasoning with strict token-saving caps.
type DeepMemoryPreTurnHook struct {
	store         cognition.DeepMemoryStore
	topK          int
	minConfidence float64
	maxChars      int
	timeout       time.Duration
}

// NewDeepMemoryPreTurnHook constructs a zero-LLM, fail-safe memory recall PreTurnHook.
func NewDeepMemoryPreTurnHook(store cognition.DeepMemoryStore, topK int, minConfidence float64, maxChars int) *DeepMemoryPreTurnHook {
	if topK <= 0 {
		topK = 3
	}
	if minConfidence <= 0 {
		minConfidence = 0.6
	}
	if maxChars <= 0 {
		maxChars = 450
	}
	return &DeepMemoryPreTurnHook{
		store:         store,
		topK:          topK,
		minConfidence: minConfidence,
		maxChars:      maxChars,
		timeout:       150 * time.Millisecond,
	}
}

func (h *DeepMemoryPreTurnHook) Name() string  { return "deep-memory-recall" }
func (h *DeepMemoryPreTurnHook) Priority() int { return 50 }

func (h *DeepMemoryPreTurnHook) BeforeTurn(ctx context.Context, tc *runtimespi.TurnContext) error {
	if h.store == nil || tc == nil || strings.TrimSpace(tc.UserQuery) == "" {
		return nil
	}

	recallCtx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()

	scope := "global"
	if tc.SessionID != "" {
		scope = "session:" + tc.SessionID
	}
	items, err := h.store.Recall(recallCtx, tc.UserQuery, scope, h.topK)
	if err != nil || len(items) == 0 {
		// Fail-safe: never block foreground turn on memory store errors or misses.
		return nil
	}

	modelClearance := security.SensitivityUnknown
	if pc, ok := security.PrivacyContextFromContext(ctx); ok && pc.ModelClearance != "" {
		modelClearance = pc.ModelClearance
	} else if tc.ModelClearance != "" {
		modelClearance = security.NormalizeSensitivity(tc.ModelClearance)
	} else if tc.Meta != nil && tc.Meta["model_clearance"] != "" {
		modelClearance = security.NormalizeSensitivity(tc.Meta["model_clearance"])
	}

	var b strings.Builder
	for _, it := range items {
		if it.Confidence < h.minConfidence || strings.TrimSpace(it.Content) == "" {
			continue
		}
		if modelClearance != security.SensitivityUnknown {
			if itemSens := security.NormalizeSensitivity(it.Sensitivity); itemSens != security.SensitivityUnknown && !modelClearance.Allows(itemSens) {
				continue
			}
		}
		line := fmt.Sprintf("- %s\n", strings.TrimSpace(it.Content))
		if b.Len()+len(line) > h.maxChars {
			break
		}
		b.WriteString(line)
	}

	if b.Len() == 0 {
		return nil
	}
	if tc.Meta == nil {
		tc.Meta = make(map[string]string)
	}
	tc.Meta["recalled_memory"] = strings.TrimSpace(b.String())
	return nil
}
