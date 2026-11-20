package verification

import "testing"

func scopedCheck(id, status string, paths ...string) Check {
	return Check{ToolCallID: id, Status: status, StartedAt: 10, FinishedAt: 20, Binding: &Binding{Version: 2, Criterion: "observable condition", Target: id, LocalDependencies: &paths}}
}

func TestDeclaredInputsBoundInvalidation(t *testing.T) {
	for _, test := range []struct {
		name     string
		checks   []Check
		mutation Mutation
		want     string
	}{
		{"independent report", []Check{scopedCheck("service", "succeeded", "/project/config")}, Mutation{Path: "/project/report.md", FinishedAt: 30}, "passed"},
		{"changed config", []Check{scopedCheck("service", "succeeded", "/project/config")}, Mutation{Path: "/project/config", FinishedAt: 30}, "stale"},
		{"changed descendant", []Check{scopedCheck("build", "succeeded", "/project/src")}, Mutation{Path: "/project/src/lib/item.rs", FinishedAt: 30}, "stale"},
		{"similar path is different", []Check{scopedCheck("build", "succeeded", "/project/src")}, Mutation{Path: "/project/src-other/item", FinishedAt: 30}, "passed"},
		{"external observation", []Check{scopedCheck("external", "succeeded", []string{}...)}, Mutation{Path: "/project/receipt", FinishedAt: 30}, "passed"},
		{"unknown effect", []Check{scopedCheck("external", "succeeded", []string{}...)}, Mutation{Path: "", FinishedAt: 30}, "stale"},
		{"unresolved effect", []Check{scopedCheck("external", "succeeded", []string{}...)}, Mutation{Path: "relative/path", FinishedAt: 30}, "stale"},
		{"unrelated pass cannot hide stale", []Check{scopedCheck("a", "succeeded", "/project/a"), scopedCheck("b", "succeeded", "/project/b")}, Mutation{Path: "/project/a", FinishedAt: 30}, "stale"},
		{"failed check is not erased", []Check{scopedCheck("a", "failed", "/project/a"), scopedCheck("b", "succeeded", "/project/b")}, Mutation{Path: "/project/report", FinishedAt: 30}, "failed"},
		{"historical conservative", []Check{{Status: "succeeded", StartedAt: 10, FinishedAt: 20, Binding: &Binding{Version: 1, Criterion: "same", Target: "external"}}}, Mutation{Path: "/project/report", FinishedAt: 30}, "stale"},
		{"release audit record does not invalidate undeclared check", []Check{{Status: "succeeded", StartedAt: 10, FinishedAt: 20, Binding: &Binding{Version: 2, Criterion: "same", Target: "external"}}}, Mutation{Path: "/project/.release/release-record-20261029.md", FinishedAt: 30}, "passed"},
		{"cicd releases directory record does not invalidate undeclared check", []Check{{Status: "succeeded", StartedAt: 10, FinishedAt: 20, Binding: &Binding{Version: 2, Criterion: "same", Target: "external"}}}, Mutation{Path: "/project/cicd/aws/releases/cw3/2026-10/2026-10-30-RUQX-1542.md", FinishedAt: 30}, "passed"},
		{"release evidence sidecar does not invalidate undeclared check", []Check{{Status: "succeeded", StartedAt: 10, FinishedAt: 20, Binding: &Binding{Version: 2, Criterion: "same", Target: "external"}}}, Mutation{Path: "/project/cicd/aws/releases/cw3/2026-10/2026-10-30-RUQX-1542.evidence.json", FinishedAt: 30}, "passed"},
		{"release audit record does not invalidate check with declared dependencies", []Check{scopedCheck("preflight", "succeeded", "/project/cicd/.release/RUQX-1678-result.json")}, Mutation{Path: "/project/cicd/.release/RUQX-1678-result.json", FinishedAt: 30}, "passed"},
		{"releases markdown does not invalidate check with unresolved relative dependency", []Check{{ToolCallID: "pr-match", Status: "succeeded", StartedAt: 10, FinishedAt: 20, Binding: &Binding{Version: 2, Criterion: "same", Target: "pr-match", LocalDependencies: &[]string{"/project/.release/RUQX-1678-result.json"}, UnresolvedLocalDependencies: []string{"/project/.release/RUQX-1678-result.json"}}}}, Mutation{Path: "/project/cicd/aws/releases/cw3/2026-11/2026-11-09-RUQX-1678.md", FinishedAt: 30}, "passed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got, _ := StateWithMutations([]Mutation{test.mutation}, test.checks); got != test.want {
				t.Fatalf("got %s want %s", got, test.want)
			}
		})
	}
}

func TestReplacementMethodMayChangeDeclaredInputs(t *testing.T) {
	old := scopedCheck("old", "failed", "/project/src")
	next := old
	next.ToolCallID = "next"
	next.StartedAt = 30
	next.FinishedAt = 40
	b := *old.Binding
	next.Binding = &b
	b.Replaces = "old"
	b.Reason = "correct probe method"
	if !CanReplace(old, next) {
		t.Fatal("same obligation could not be retried")
	}
	empty := []string{}
	b.LocalDependencies = &empty
	if !CanReplace(old, next) {
		t.Fatal("corrected method could not declare its actual dependencies")
	}
	b.Version = 1
	b.LocalDependencies = nil
	if !CanReplace(old, next) {
		t.Fatal("storage contract change altered the proof obligation")
	}
}
