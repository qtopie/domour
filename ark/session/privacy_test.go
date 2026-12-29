package session

import (
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
)

func TestSessionPrivacyExplicitOnly_NoPermanentTaintLock(t *testing.T) {
	sess := Session{ID: "s-priv", PrivacyLevel: "S1"}

	if got := sess.EffectiveSensitivity(); got != security.SensitivityS1 {
		t.Fatalf("got %q, want S1", got)
	}
	// TaintSensitivity still tracks MaxSensitivitySeen monotonically for legacy callers,
	// but must NOT permanently lock EffectiveSensitivity.
	if !sess.TaintSensitivity(security.SensitivityS2) {
		t.Fatal("expected S1->S2 taint raise to return true")
	}
	if sess.MaxSensitivitySeen != "S2" {
		t.Fatalf("MaxSensitivitySeen = %q, want S2", sess.MaxSensitivitySeen)
	}
	if got := sess.EffectiveSensitivity(); got != security.SensitivityS1 {
		t.Fatalf("EffectiveSensitivity = %q, want S1 (must not be permanently locked by MaxSensitivitySeen)", got)
	}

	// Untrusted/untagged session remains SensitivityUnknown even after MaxSensitivitySeen=S3
	untagged := Session{ID: "s-telegram"}
	untagged.TaintSensitivity(security.SensitivityS3)
	if got := untagged.EffectiveSensitivity(); got != security.SensitivityUnknown {
		t.Fatalf("untagged session EffectiveSensitivity = %q, want empty", got)
	}

	// Explicit PrivacyLevel is respected
	explicit := Session{ID: "s-explicit", PrivacyLevel: "S3"}
	if got := explicit.EffectiveSensitivity(); got != security.SensitivityS3 {
		t.Fatalf("explicit session EffectiveSensitivity = %q, want S3", got)
	}
}
