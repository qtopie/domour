package session

import (
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
)

func TestSessionPrivacyMonotonicTaint_AC5(t *testing.T) {
	sess := Session{ID: "s-priv", PrivacyLevel: "S1"}

	if got := sess.EffectiveSensitivity(); got != security.SensitivityS1 {
		t.Fatalf("got %q, want S1", got)
	}
	if !sess.TaintSensitivity(security.SensitivityS2) {
		t.Fatal("expected S1->S2 taint raise to return true")
	}
	if sess.MaxSensitivitySeen != "S2" {
		t.Fatalf("MaxSensitivitySeen = %q, want S2", sess.MaxSensitivitySeen)
	}
	if got := sess.EffectiveSensitivity(); got != security.SensitivityS2 {
		t.Fatalf("EffectiveSensitivity = %q, want S2", got)
	}

	// Attempted downgrade must be ignored (monotonic)
	if sess.TaintSensitivity(security.SensitivityS1) {
		t.Fatal("downgrade S2->S1 must return false")
	}
	if sess.TaintSensitivity(security.SensitivityUnknown) {
		t.Fatal("unknown taint must return false")
	}
	if sess.MaxSensitivitySeen != "S2" {
		t.Fatalf("MaxSensitivitySeen downgraded to %q, want S2", sess.MaxSensitivitySeen)
	}

	// Raising to S3 succeeds
	if !sess.TaintSensitivity(security.SensitivityS3) {
		t.Fatal("expected S2->S3 taint raise to return true")
	}
	if got := sess.EffectiveSensitivity(); got != security.SensitivityS3 {
		t.Fatalf("EffectiveSensitivity = %q, want S3", got)
	}
}
