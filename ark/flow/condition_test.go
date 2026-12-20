package flow

import "testing"

func TestEvalConditionExpr(t *testing.T) {
	t.Parallel()

	ctx := &ConditionContext{
		RunID: "run-1",
		NodeData: &NodeData{
			NodeID:   "review",
			Status:   StatusSucceeded,
			Attempts: 2,
		},
		Outputs: map[string]any{
			"decision":  "retry",
			"score":     85,
			"approved":  true,
			"has_error": false,
			"summary":   "Build passed with warnings",
			"tags":      []any{"go", "flow"},
			"nested": map[string]any{
				"tier": "high",
			},
		},
		Inputs: map[string]any{
			"env": "prod",
		},
		Vars: map[string]string{
			"branch": "main",
		},
		State: &WorkflowState{
			StepCount: 4,
			Nodes: map[string]*NodeData{
				"plan": {
					NodeID:   "plan",
					Status:   StatusSucceeded,
					Attempts: 1,
					Outputs:  map[string]any{"mode": "deep"},
				},
			},
		},
	}

	cases := []struct {
		expr string
		want bool
	}{
		{`outputs.decision == "retry"`, true},
		{`outputs.decision != 'skip'`, true},
		{`outputs.score >= 80 && outputs.approved`, true},
		{`outputs.score < 80 || !outputs.has_error`, true},
		{`(outputs.score > 90 || vars.branch == "main") && inputs.env == "prod"`, true},
		{`outputs.summary contains "warnings"`, true},
		{`outputs.summary startswith "Build" && outputs.summary endswith "warnings"`, true},
		{`outputs.tags contains "flow"`, true},
		{`inputs.env in ["staging", "prod"]`, true},
		{`inputs.env in ["dev", "qa"]`, false},
		{`nodes.plan.outputs.mode == "deep" && nodes.plan.status == "succeeded"`, true},
		{`outputs.nested.tier == "high" && attempts == 2 && step_count == 4`, true},
		{`outputs.missing == null`, true},
		{`always`, true},
		{`true`, true},
		{`false`, false},
	}

	for _, tc := range cases {
		got, err := EvalConditionExpr(tc.expr, ctx)
		if err != nil {
			t.Fatalf("EvalConditionExpr(%q) error = %v", tc.expr, err)
		}
		if got != tc.want {
			t.Fatalf("EvalConditionExpr(%q) = %v, want %v", tc.expr, got, tc.want)
		}
	}
}

func TestEvalConditionExpr_FailClosedOnInvalidSyntax(t *testing.T) {
	t.Parallel()

	invalid := []string{
		`outputs.score >=`,
		`outputs.decision == "unterminated`,
		`(outputs.approved`,
		`outputs.score === 10`,
		`outputs.a in "not-a-list"`,
		`outputs.a > "str"`,
	}

	ctx := &ConditionContext{
		Outputs: map[string]any{"score": 10, "a": 5, "approved": true},
	}

	for _, expr := range invalid {
		got, err := EvalConditionExpr(expr, ctx)
		if err == nil {
			t.Fatalf("expected error for invalid expression %q, got result=%v", expr, got)
		}
		if got {
			t.Fatalf("invalid expression %q must fail closed (false), got true", expr)
		}
	}
}
