package verification

import "testing"

func TestTargetPathDoesNotDeclareUnlistedCheckInputs(t *testing.T) {
	check := Check{ToolCallID: "check", Status: "succeeded", StartedAt: 10, FinishedAt: 20, CWD: "/workspace", Binding: &Binding{Version: 3, StepID: "s1", Criterion: "page built from source and config", Target: "/workspace/out/page.html"}}
	if got, _ := StateWithMutations([]Mutation{{Path: "/workspace/config.json", FinishedAt: 30}}, []Check{check}); got != "stale" {
		t.Fatalf("target path silently narrowed undeclared dependencies: %s", got)
	}
}
