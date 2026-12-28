package security

import (
	"reflect"
	"testing"
)

func TestRedactArgsForSensitivity(t *testing.T) {
	if got := RedactArgsForSensitivity(nil, SensitivityS2); got != nil {
		t.Fatalf("nil args: got %v, want nil", got)
	}
	if got := RedactArgsForSensitivity(map[string]interface{}{}, SensitivityS3); got != nil {
		t.Fatalf("empty args: got %v, want nil", got)
	}

	args := map[string]interface{}{
		"content":    "secret text",
		"title":      "泰国旅行",
		"project_id": "default",
		"api_token":  "tok-123",
	}

	// Unknown / S0 / S1 behave identically to RedactArgs.
	wantPlain := RedactArgs(args)
	for _, lvl := range []SensitivityLevel{SensitivityUnknown, SensitivityS0, SensitivityS1} {
		got := RedactArgsForSensitivity(args, lvl)
		if !reflect.DeepEqual(got, wantPlain) {
			t.Fatalf("level=%q: got %+v, want %+v", lvl, got, wantPlain)
		}
	}

	// S2 masks all non-secret values with rune count and preserves "[REDACTED]" for secret keys.
	gotS2 := RedactArgsForSensitivity(args, SensitivityS2)
	wantS2 := map[string]string{
		"content":    "[REDACTED:S2 len=11]",
		"title":      "[REDACTED:S2 len=4]",
		"project_id": "[REDACTED:S2 len=7]",
		"api_token":  "[REDACTED]",
	}
	if !reflect.DeepEqual(gotS2, wantS2) {
		t.Fatalf("S2: got %+v, want %+v", gotS2, wantS2)
	}

	// S3 masks with S3 tag (also test lowercase normalization).
	gotS3 := RedactArgsForSensitivity(args, SensitivityLevel("s3"))
	wantS3 := map[string]string{
		"content":    "[REDACTED:S3 len=11]",
		"title":      "[REDACTED:S3 len=4]",
		"project_id": "[REDACTED:S3 len=7]",
		"api_token":  "[REDACTED]",
	}
	if !reflect.DeepEqual(gotS3, wantS3) {
		t.Fatalf("S3: got %+v, want %+v", gotS3, wantS3)
	}
}
