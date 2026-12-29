package assistant

import (
	"context"
	"errors"
	"testing"

	"github.com/qtopie/domour/ark/session"
	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/engine"
)

type stubCompressCognitor struct {
	gotLevel security.SensitivityLevel
	retErr   error
}

func (c *stubCompressCognitor) GetClient(_ context.Context, _ string) (*proxy.Client, error) {
	return nil, c.retErr
}

func (c *stubCompressCognitor) GetClientWithOverride(ctx context.Context, _, _, _ string) (*proxy.Client, error) {
	if pc, ok := security.PrivacyContextFromContext(ctx); ok {
		c.gotLevel = pc.RequiredLevel
	}
	return nil, c.retErr
}

type stubCompressEngine struct {
	engine.Engine
	cognitor engine.CognitorClient
}

func (e *stubCompressEngine) Cognitor() engine.CognitorClient { return e.cognitor }

func TestCompressSessionIfNeeded_PropagatesMessageSensitivity(t *testing.T) {
	cog := &stubCompressCognitor{retErr: security.ErrPrivacyClearanceDenied}
	svc := &AssistantService{engine: &stubCompressEngine{cognitor: cog}}

	sess := &session.Session{
		ID:             "s-compress-priv",
		PrivacyLevel:   "S1",
		ActiveProvider: "deepseek",
		ActiveModel:    "deepseek-chat",
		History: []session.Message{
			{Role: "user", Content: "m1", Seq: 1},
			{Role: "assistant", Content: "m2", Seq: 2, Sensitivity: "S2"},
			{Role: "user", Content: "m3", Seq: 3},
			{Role: "assistant", Content: "m4", Seq: 4},
			{Role: "user", Content: "m5", Seq: 5},
			{Role: "assistant", Content: "m6", Seq: 6},
		},
	}

	err := svc.compressSessionIfNeeded(context.Background(), sess)
	if !errors.Is(err, security.ErrPrivacyClearanceDenied) {
		t.Fatalf("expected ErrPrivacyClearanceDenied, got %v", err)
	}
	if cog.gotLevel != security.SensitivityS2 {
		t.Fatalf("compress cognitor received required_level = %q, want S2", cog.gotLevel)
	}

	// Legacy MaxSensitivitySeen alone with only S1/untagged messages must not force S2
	cog2 := &stubCompressCognitor{retErr: security.ErrPrivacyClearanceDenied}
	svc2 := &AssistantService{engine: &stubCompressEngine{cognitor: cog2}}
	legacy := &session.Session{
		ID:                 "s-compress-legacy",
		PrivacyLevel:       "S1",
		MaxSensitivitySeen: "S2",
		ActiveProvider:     "deepseek",
		ActiveModel:        "deepseek-chat",
		History: []session.Message{
			{Role: "user", Content: "m1", Seq: 1},
			{Role: "assistant", Content: "m2", Seq: 2},
			{Role: "user", Content: "m3", Seq: 3},
			{Role: "assistant", Content: "m4", Seq: 4},
			{Role: "user", Content: "m5", Seq: 5},
			{Role: "assistant", Content: "m6", Seq: 6},
		},
	}
	_ = svc2.compressSessionIfNeeded(context.Background(), legacy)
	if cog2.gotLevel != security.SensitivityS1 {
		t.Fatalf("legacy MaxSensitivitySeen should not escalate compress level; got %q, want S1", cog2.gotLevel)
	}
}
