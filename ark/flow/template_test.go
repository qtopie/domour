package flow

import "testing"

func TestExpandTemplate(t *testing.T) {
	t.Parallel()

	actx := &ActionContext{
		PrevNodeID: "plan",
		GraphVars: map[string]string{
			"repo": "domour",
		},
		NodeData: &NodeData{
			NodeID: "act",
			Inputs: map[string]any{
				"goal": "refactor",
			},
		},
		State: &WorkflowState{
			Nodes: map[string]*NodeData{
				"plan": {
					NodeID: "plan",
					Status: StatusSucceeded,
					Outputs: map[string]any{
						"summary": "step1",
						"meta": map[string]any{
							"model": "gpt-4o",
						},
					},
				},
			},
		},
	}

	in := "Repo={{vars.repo}} Goal={{inputs.goal}} Prev={{prev.outputs.summary}} Model={{plan.outputs.meta.model}} Status={{plan.status}} Missing={{vars.nope}}"
	want := "Repo=domour Goal=refactor Prev=step1 Model=gpt-4o Status=succeeded Missing={{vars.nope}}"

	got := ExpandTemplate(in, actx)
	if got != want {
		t.Fatalf("ExpandTemplate() = %q, want %q", got, want)
	}
}
