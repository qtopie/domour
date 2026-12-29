package llm

import (
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/internal/app/assistant/shared"
)

func TestHistoryToSchemaForClearance(t *testing.T) {
	history := []shared.Message{
		{Role: "user", Content: "normal question"},
		{Role: "assistant", Content: "normal answer", Sensitivity: "S1"},
		{Role: "assistant", Content: "laicai portfolio S2", Sensitivity: "S2"},
		{Role: "assistant", Content: "blackhole relex S3", Sensitivity: "S3"},
		{Role: "user", Content: "follow-up 7:50"},
	}

	gotS1 := HistoryToSchemaForClearance(history, "", security.SensitivityS1)
	if len(gotS1) != 3 {
		t.Fatalf("S1 clearance: want 3 messages, got %d (%+v)", len(gotS1), gotS1)
	}
	for _, m := range gotS1 {
		if m.Content == "laicai portfolio S2" || m.Content == "blackhole relex S3" {
			t.Fatalf("S1 clearance leaked sensitive message: %q", m.Content)
		}
	}

	gotS3 := HistoryToSchemaForClearance(history, "", security.SensitivityS3)
	if len(gotS3) != 5 {
		t.Fatalf("S3 clearance: want 5 messages, got %d", len(gotS3))
	}

	gotUnfiltered := HistoryToSchema(history, "")
	if len(gotUnfiltered) != 5 {
		t.Fatalf("HistoryToSchema default: want 5 messages, got %d", len(gotUnfiltered))
	}
}
