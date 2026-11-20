package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type changingPlanRevision struct{ revision string }

func (*changingPlanRevision) Project(context.Context, PlanState) (PlanProjectionResult, error) {
	return PlanProjectionResult{}, nil
}
func (*changingPlanRevision) ValidateCompletion(context.Context) error { return nil }
func (p *changingPlanRevision) GuardrailRevision(context.Context, []string) (string, error) {
	return p.revision, nil
}

func TestToolGuardrailsRetryIdenticalPlanOnlyAfterEvidenceChanges(t *testing.T) {
	projection := &changingPlanRevision{revision: "plan-1:proof-0"}
	ctx := WithRunPlanProjection(context.Background(), projection)
	called := 0
	exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
		called++
		if projection.revision == "plan-1:proof-1" {
			return "completed", nil
		}
		return "", errors.New("verification required")
	})
	args := map[string]interface{}{"_tool_name": "update_plan", "_context": ctx, "_tenant_id": "tenant-a", "plan": []interface{}{"same complete snapshot"}}
	for i := 0; i < 2; i++ {
		if _, err := exec(args); err == nil {
			t.Fatalf("attempt %d unexpectedly passed", i+1)
		}
	}
	if _, err := exec(args); err == nil || !strings.Contains(err.Error(), "repeated failure") || called != 2 {
		t.Fatalf("unchanged evidence was dispatched: calls=%d err=%v", called, err)
	}
	projection.revision = "plan-1:proof-1"
	if got, err := exec(args); err != nil || got != "completed" || called != 3 {
		t.Fatalf("new evidence did not release the exact plan: calls=%d result=%q err=%v", called, got, err)
	}
}

func TestToolGuardrailsBlockActiveTurnRemotePolling(t *testing.T) {
	called := false
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		called = true
		return "RUNNING", nil
	})

	_, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    "while true; do gcloud builds describe build-1; sleep 30; done",
	})
	if err == nil || !strings.Contains(err.Error(), "watch_external") {
		t.Fatalf("polling rejection = %v", err)
	}
	var facts interface {
		ToolErrorCategory() string
		ToolErrorCode() string
		ToolEffectState() string
	}
	if !errors.As(err, &facts) || facts.ToolErrorCategory() != "policy_redirect" || facts.ToolErrorCode() != "active_turn_polling" || facts.ToolEffectState() != "not_dispatched" {
		t.Fatalf("polling should be a typed policy redirect, got %v", err)
	}
	if called {
		t.Fatal("active-turn polling reached the executor")
	}
}

func TestToolGuardrailsBlockFiniteWaitForSameExternalTarget(t *testing.T) {
	called := false
	exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
		called = true
		return "UNKNOWN", nil
	})
	_, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    `for i in 1 2 3 4 5 6; do gh pr view 123 --json mergeable; sleep 10; done`,
	})
	if err == nil || !strings.Contains(err.Error(), "watch_external") || called {
		t.Fatalf("bounded repeated PR wait was dispatched: err=%v called=%v", err, called)
	}
}

func TestToolGuardrailsSeeExternalObservationThroughProcessWrappers(t *testing.T) {
	for _, command := range []string{
		`for i in 1 2 3; do env -u HTTPS_PROXY gh pr view 123 --json mergeable; done`,
		`for i in 1 2 3; do timeout 5 /opt/bin/gh pr view 123 --json mergeable; done`,
	} {
		called := false
		exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
			called = true
			return "UNKNOWN", nil
		})
		_, err := exec(map[string]interface{}{"_tool_name": "terminal", "command": command})
		if err == nil || !strings.Contains(err.Error(), "watch_external") || called {
			t.Fatalf("wrapped poll reached execution: command=%q err=%v called=%v", command, err, called)
		}
	}
}

func TestToolGuardrailsAllowFiniteDistinctExternalObservations(t *testing.T) {
	for _, command := range []string{
		`for pr in 123 124 125; do gh pr view "$pr" --json mergeable; sleep 1; done`,
		`for tag in 1564 1565 1568; do aws ecr describe-images --repository-name new-pps --image-ids imageTag=$tag --region ap-southeast-1 --output json; done`,
		`for repo in goreleaser-pro nfpm goreleaser-pro-internal; do echo "=== $repo ==="; gh api "repos/goreleaser/$repo/tags?per_page=10" --jq '.[].name' 2>/dev/null | tr '\n' ' '; echo ""; done`,
	} {
		called := false
		exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
			called = true
			return "results", nil
		})
		_, err := exec(map[string]interface{}{
			"_tool_name": "terminal",
			"command":    command,
		})
		if err != nil || !called {
			t.Fatalf("distinct observations were refused (%s): err=%v called=%v", command, err, called)
		}
	}
}

func TestToolGuardrailsDoNotTreatRepeatedMutationAsReadOnlyStatus(t *testing.T) {
	if isRemoteObservationCommand(`for i in 1 2 3; do gh pr merge 123; sleep 5; done`) {
		t.Fatal("mutation was classified as an external observation")
	}
}

// Provider-native waits and convention-named cloud reads are outside the
// approval catalog, yet a loop around them is still polling. The last command
// reaches another AWS service through the same naming convention.
func TestToolGuardrailsBlockPollingOutsideApprovalCatalog(t *testing.T) {
	commands := []string{
		`while true; do kubectl rollout status deploy/api -n prod --timeout=10s; sleep 10; done`,
		`until kubectl wait --for=condition=available deploy/api --timeout=5s; do sleep 5; done`,
		`for i in 1 2 3 4 5; do argocd app wait web --health --timeout 30; sleep 5; done`,
		`while :; do gh run watch 123 --exit-status; sleep 30; done`,
		`for i in $(seq 1 20); do aws cloudformation describe-stacks --stack-name web; sleep 15; done`,
		`while true; do az deployment group show -g rg -n web --query properties.provisioningState; sleep 20; done`,
		`while true; do aws ssm get-command-invocation --command-id c1 --instance-id i-1; sleep 5; done`,
	}
	for _, command := range commands {
		called := false
		exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
			called = true
			return "IN_PROGRESS", nil
		})
		_, err := exec(map[string]interface{}{"_tool_name": "terminal", "command": command})
		if err == nil || !strings.Contains(err.Error(), "watch_external") || called {
			t.Fatalf("polling reached execution: command=%q err=%v called=%v", command, err, called)
		}
	}
	// Recognition for this guard only restricts; the observations themselves
	// still require approval.
	for _, command := range []string{
		`kubectl rollout status deploy/api -n prod --timeout=10s`,
		`az deployment group show -g rg -n web`,
		`aws ssm get-command-invocation --command-id c1 --instance-id i-1`,
	} {
		if deterministicObservationExec("terminal", map[string]interface{}{"command": command}) {
			t.Fatalf("polling recognition widened automatic approval: %q", command)
		}
	}
}

// One native wait is the alternative the refusal recommends. Retrying an
// effect and reading distinct targets are not polling either.
func TestToolGuardrailsAllowNativeWaitAndEffectRetries(t *testing.T) {
	for _, command := range []string{
		`kubectl rollout status deploy/api -n prod --timeout=300s`,
		`aws cloudformation wait stack-update-complete --stack-name web`,
		`for i in 1 2 3; do kubectl rollout restart deploy/api && break; sleep 5; done`,
		`until aws cloudformation update-stack --stack-name web --use-previous-template; do sleep 10; done`,
		`until az deployment group create -g rg --template-file main.bicep; do sleep 10; done`,
		`for stack in web api; do aws cloudformation describe-stacks --stack-name "$stack"; done`,
	} {
		called := false
		exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
			called = true
			return "ok", nil
		})
		if _, err := exec(map[string]interface{}{"_tool_name": "terminal", "command": command}); err != nil || !called {
			t.Fatalf("non-polling command was refused: command=%q err=%v called=%v", command, err, called)
		}
	}
}

func TestToolGuardrailsAllowOneShotRemoteStatus(t *testing.T) {
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		return "RUNNING", nil
	})

	result, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    "gcloud builds describe build-1",
	})
	if err != nil || result != "RUNNING" {
		t.Fatalf("one-shot status result=%q err=%v", result, err)
	}
}

func TestToolGuardrailsAllowFiniteRemoteStatusBatch(t *testing.T) {
	called := false
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		called = true
		return "RUNNING\nSUCCEEDED", nil
	})

	result, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    `for build in build-1 build-2; do aws codebuild batch-get-builds --ids "$build"; done`,
	})
	if err != nil || result != "RUNNING\nSUCCEEDED" {
		t.Fatalf("finite status batch result=%q err=%v", result, err)
	}
	if !called {
		t.Fatal("finite status batch did not reach the executor")
	}
}

func TestToolGuardrailsDistinguishMixedObservationBatchesFromPolling(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		allowed       bool
	}{
		{"mixed PR reads", `for pr in 101 202; do gh pr view "$pr" --repo example/project --json files; gh pr diff "$pr" --repo example/project; done`, true},
		{"incident with presentation", `cd /workspace && for n in 101 202 303; do echo "--- PR $n ---"; gh pr view $n --repo example/project --json files --jq '.files[] | "\(.path) +\(.additions)/-\(.deletions)"'; gh pr diff $n --repo example/project | grep -E '^[+-][^+-]' | head -8; done`, true},
		{"diff only", `for pr in 301 402; do gh pr diff "$pr" --repo other/project --name-only; done`, true},
		{"derived PR selector", `for spec in api:101 web:202; do pr=${spec#*:}; gh pr diff "$pr" --repo example/project; gh pr view "$pr" --repo example/project --json title; done`, true},
		{"cross provider reads", `for id in 101 202; do gh pr diff "$id" --repo example/project; aws codebuild batch-get-builds --ids "$id"; done`, true},
		{"other read operations", `for app in web api; do argocd app get "$app"; argocd app diff "$app"; done`, true},
		{"same target", `for attempt in 1 2; do gh pr diff 101 --repo example/project; done`, false},
		{"one repeated query among distinct reads", `for pr in 101 202; do gh pr view "$pr" --repo example/project; gh pr diff 101 --repo example/project; done`, false},
		{"overwritten selector", `for pr in 101 202; do pr=101; gh pr diff "$pr" --repo example/project; done`, false},
		{"duplicate targets", `for pr in 101 101; do gh pr diff "$pr" --repo example/project; done`, false},
		{"display option changes only", `for color in always never; do gh pr diff 101 --repo example/project --color "$color"; done`, false},
		{"unbounded wait", `while true; do gh pr diff 101 --repo example/project; sleep 5; done`, false},
		{"hidden repeated query", `for pr in 101 202; do gh pr diff "$pr" --repo example/project; gh pr view 999 --repo example/project; done`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
				called = true
				return "synthetic observation", nil
			})
			_, err := exec(map[string]interface{}{"_tool_name": "terminal", "command": tc.command})
			if tc.allowed {
				if err != nil || !called {
					t.Fatalf("finite distinct observations refused: called=%v err=%v", called, err)
				}
			} else {
				var facts interface{ ToolErrorCode() string }
				if !errors.As(err, &facts) || facts.ToolErrorCode() != "active_turn_polling" || called {
					t.Fatalf("polling was not redirected before execution: called=%v err=%v", called, err)
				}
			}
		})
	}
}

func TestToolGuardrailsObservationRecognitionDoesNotGrantApproval(t *testing.T) {
	for _, command := range []string{
		`gh pr diff 101 --repo example/project`,
		`for pr in 101 202; do gh pr view "$pr" --repo example/project; gh pr diff "$pr" --repo example/project; done`,
		`gh pr merge 101 --repo example/project`,
		`gh pr diff 101 --repo example/project; gh pr merge 101 --repo example/project`,
	} {
		if deterministicObservationExec("terminal", map[string]interface{}{"command": command}) {
			t.Fatalf("waiting-policy recognition granted automatic approval: %s", command)
		}
	}
	denied := errors.New("synthetic approval denial")
	exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
		return "", denied
	})
	_, err := exec(map[string]interface{}{"_tool_name": "terminal", "command": `for pr in 101 202; do gh pr view "$pr"; gh pr diff "$pr"; done`})
	if !errors.Is(err, denied) {
		t.Fatalf("finite batch did not preserve the next middleware's refusal: %v", err)
	}
}

func TestToolGuardrailsAllowFiniteBatchWithDestructuredIterator(t *testing.T) {
	for _, command := range []string{
		`for spec in "cw3-return-go-api:v20261014162544:dev" "cw3-return-web-shop:v20261014165212:dev"; do repo=${spec%%:*}; rest=${spec#*:}; tag=${rest%%:*}; br=${rest##*:}; gh api "repos/channelwill/$repo/compare/$tag...$br" --jq '{status: .status, ahead_by: .ahead_by}'; done`,
		`for spec in "api:v1:dev" "web:v2:dev"; do IFS=: read -r repo tag br <<< "$spec"; gh api "repos/org/$repo/compare/$tag...$br"; done`,
	} {
		called := false
		exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
			called = true
			return `{"status":"ahead","ahead_by":1}`, nil
		})
		result, err := exec(map[string]interface{}{
			"_tool_name": "terminal",
			"command":    command,
		})
		if err != nil || !called || result == "" {
			t.Fatalf("destructured finite batch was refused: command=%q result=%q err=%v called=%v", command, result, err, called)
		}
	}

	// Overwriting a derived variable with a constant in the loop body makes the
	// observation repeat the same remote target and must remain blocked.
	for _, polling := range []string{
		`for spec in "api:v1:dev" "web:v2:dev"; do repo=${spec%%:*}; repo=fixed; gh api "repos/org/$repo/commits"; done`,
		`for spec in "api:v1:dev" "web:v2:dev"; do spec=fixed; gh api "repos/org/$spec/commits"; done`,
	} {
		called := false
		exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
			called = true
			return "ok", nil
		})
		if _, err := exec(map[string]interface{}{
			"_tool_name": "terminal",
			"command":    polling,
		}); err == nil || called {
			t.Fatalf("constant-target loop should be blocked as polling: command=%q err=%v called=%v", polling, err, called)
		}
	}
}

func TestToolGuardrailsDistinguishDerivedQueriesFromRepeatedTargets(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		allowed       bool
	}{
		{"scalar transformation", `for spec in api:v1 web:v2; do repo=${spec%%:*}; echo "$repo"; gh api "repos/org/$repo/commits" | head -5; done`, true},
		{"formatting printf and && chain", `for repo in api web; do printf "=== %s ===\n" "$repo"; gh api "repos/org/$repo/commits" && gh api "repos/org/$repo/branches"; done`, true},
		{"different provider", `for spec in build-1:prod build-2:prod; do id=${spec%%:*}; aws codebuild batch-get-builds --ids "$id"; done`, true},
		{"positional fields", `for spec in "api v1" "web v2"; do set -- $spec; gh api "repos/org/$1/commits"; done`, true},
		{"declaration", `for spec in api web; do export repo=$spec; gh api "repos/org/$repo/commits"; done`, true},
		{"subshell", `repo=fixed; for spec in api web; do (repo=$spec); gh api "repos/org/$repo/commits"; done`, false},
		{"unexecuted branch", `repo=fixed; for spec in api web; do if false; then repo=$spec; fi; gh api "repos/org/$repo/commits"; done`, false},
		{"short circuit", `repo=fixed; for spec in api web; do false && repo=$spec; gh api "repos/org/$repo/commits"; done`, false},
		{"function declaration", `repo=fixed; for spec in api web; do f() { repo=$spec; }; gh api "repos/org/$repo/commits"; done`, false},
		{"declaration overwrite", `for spec in api web; do repo=$spec; export repo=fixed; gh api "repos/org/$repo/commits"; done`, false},
		{"outer readonly binding", `readonly repo=fixed; for spec in api web; do repo=$spec; gh api "repos/org/$repo/commits"; done`, false},
		{"outer field separator", `IFS=:; for spec in fixed:api fixed:web; do read -r repo rest <<< "$spec"; gh api "repos/org/$repo/commits"; done`, false},
		{"outer read changes separator", `read -r IFS <<< :; for spec in fixed:api fixed:web; do read -r repo rest <<< "$spec"; gh api "repos/org/$repo/commits"; done`, false},
		{"outer printf changes separator", `printf -v IFS :; for spec in fixed:api fixed:web; do read -r repo rest <<< "$spec"; gh api "repos/org/$repo/commits"; done`, false},
		{"loop carried separator", `for spec in fixed:api fixed:web; do read -r repo rest <<< "$spec"; gh api "repos/org/$repo/commits"; read -r IFS <<< :; done`, false},
		{"redirection assignment", `for spec in api web; do repo=$spec; echo hi <<< "$((repo=0))"; gh api "repos/org/$repo/commits"; done`, false},
		{"outer nameref binding", `declare -n repo=other; for spec in api web; do repo=$spec; gh api "repos/org/$repo/commits"; done`, false},
		{"printf changes binding", `for spec in api web; do repo=$spec; printf -v repo fixed; gh api "repos/org/$repo/commits"; done`, false},
		{"array index is not a value", `for spec in 0 1; do repo[$spec]=fixed; gh api "repos/org/${repo[0]}/commits"; done`, false},
		{"collapsed values", `for spec in api:v1 api:v2; do repo=${spec%%:*}; gh api "repos/org/$repo/commits"; done`, false},
		{"duplicate items", `for repo in api api; do gh api "repos/org/$repo/commits"; done`, false},
		{"varying header only", `for spec in 1 2; do attempt=$spec; gh api repos/org/api/commits -H "X-Attempt: $attempt"; done`, false},
		{"varying target with iterator in jq label", `for p in 72 73 76; do gh api repos/org/api/pulls/$p --jq '"#'"$p"' title=" + .title'; done`, true},
		{"attached varying display only", `for spec in 1 2; do display=$spec; aws codebuild batch-get-builds --ids fixed --query="$display"; done`, false},
		{"varying timeout only", `for delay in 1 2; do aws codebuild batch-get-builds --ids fixed --cli-connect-timeout "$delay"; done`, false},
		{"varying cache only", `for cache in 1s 2s; do gh api repos/org/fixed/commits --cache="$cache"; done`, false},
		{"expanded option name", `for cache in 1s 2s; do option=--cache; gh api repos/org/fixed/commits "$option=$cache"; done`, false},
		{"constant read overwrite", `for spec in api web; do read -r repo <<< "$spec"; read -r repo <<< fixed; gh api "repos/org/$repo/commits"; done`, false},
		{"unknown substitution", `for spec in api web; do repo=$(echo "$spec"); gh api "repos/org/$repo/commits"; done`, false},
		{"brace list is not one item", `for spec in {1..3}; do gh api repos/org/fixed/commits; done`, false},
		{"pathname expansion", `for spec in 'api*' '*api'; do gh api repos/org/$spec/commits; done`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			exec := NewToolGuardrails().Middleware(func(map[string]interface{}) (string, error) {
				called = true
				return "observed", nil
			})
			_, err := exec(map[string]interface{}{"_tool_name": "terminal", "command": tc.command})
			if tc.allowed {
				if err != nil || !called {
					t.Fatalf("distinct bounded queries were refused: called=%v err=%v", called, err)
				}
			} else if err == nil || called {
				t.Fatalf("repeated or unproven targets were dispatched: called=%v err=%v", called, err)
			}
		})
	}
}

// One bounded remote read per item of a dynamic list is a fan-out, not
// polling. This exact shape was blocked live during a read-only release
// preflight and cost the run its correction budget.
func TestToolGuardrailsAllowDynamicListFanOut(t *testing.T) {
	called := false
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		called = true
		return "SUCCEEDED", nil
	})
	result, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    `ids=$(aws codebuild list-builds-for-project --project-name api --query ids --output text); for id in $ids; do aws codebuild batch-get-builds --ids "$id"; done`,
	})
	if err != nil || result != "SUCCEEDED" || !called {
		t.Fatalf("dynamic fan-out result=%q err=%v called=%v", result, err, called)
	}
}

// The same dynamic loop with a sleep in its body is an active wait and stays
// blocked; the refusal is typed as not dispatched so the recovery policy does
// not count it as a failed strategy attempt.
func TestToolGuardrailsBlockDynamicListPollingWithSleep(t *testing.T) {
	called := false
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		called = true
		return "RUNNING", nil
	})
	_, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    `for id in $ids; do aws codebuild batch-get-builds --ids "$id"; sleep 20; done`,
	})
	if err == nil || !strings.Contains(err.Error(), "watch_external") || called {
		t.Fatalf("sleeping dynamic loop must be blocked before execution: err=%v called=%v", err, called)
	}
	typed, ok := err.(interface{ ToolEffectState() string })
	if !ok || typed.ToolEffectState() != "not_dispatched" {
		t.Fatalf("guardrail refusal must be typed not_dispatched: %T %v", err, err)
	}
}

func TestToolGuardrailsBlockDetachedNestedShellPolling(t *testing.T) {
	called := false
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		called = true
		return "started", nil
	})
	_, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    `nohup bash -c 'for i in $(seq 1 90); do aws codebuild batch-get-builds --ids build-1; sleep 15; done' >/tmp/build.log 2>&1 &`,
	})
	if err == nil || !strings.Contains(err.Error(), "watch_external") || called {
		t.Fatalf("detached nested polling must be blocked before execution: err=%v called=%v", err, called)
	}
}

func TestToolGuardrailsBlockUnboundedCStyleRemotePolling(t *testing.T) {
	called := false
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		called = true
		return "RUNNING", nil
	})

	_, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    `for ((;;)); do aws codebuild batch-get-builds --ids build-1; sleep 5; done`,
	})
	if err == nil || !strings.Contains(err.Error(), "provider-native wait") {
		t.Fatalf("unbounded polling rejection = %v", err)
	}
	if called {
		t.Fatal("unbounded polling reached the executor")
	}
}

func TestToolGuardrailsBlockRepeatedRemoteStatusWithoutProgress(t *testing.T) {
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		return "RUNNING", nil
	})
	args := map[string]interface{}{
		"_tool_name": "terminal",
		"command":    "gcloud builds describe build-1",
	}
	for i := 0; i < 3; i++ {
		if _, err := exec(args); err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	if _, err := exec(args); err == nil || !strings.Contains(err.Error(), "watch_external") {
		t.Fatalf("fourth repeated status check = %v", err)
	}
}

func TestToolGuardrailsDoNotTreatLocalShellLoopAsExternalWait(t *testing.T) {
	called := false
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		called = true
		return "ok", nil
	})
	if _, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    "for f in *.go; do gofmt -w \"$f\"; done",
	}); err != nil {
		t.Fatalf("local loop rejected: %v", err)
	}
	if !called {
		t.Fatal("local loop did not reach executor")
	}
}

func TestDeterministicObservationExecAllowsBoundedLoopWithIfGuard(t *testing.T) {
	cmd := `for repo in repo-a repo-b; do p=/Users/test/work/$repo; if [ -d "$p/.git" ]; then echo "=== $repo ==="; git -C "$p" status -sb; fi; done`
	if !deterministicObservationExec("terminal", map[string]interface{}{"command": cmd}) {
		t.Fatalf("expected bounded read-only git status loop with if [ -d ... ] guard to be proven as observation")
	}
}

func TestBuiltinEffectPossibleIgnoresFallbackHostSandboxAndReadOnlyObservations(t *testing.T) {
	if builtinEffectPossible(toolExecutionPolicy{}, map[string]interface{}{
		"_tool_name":              "terminal",
		"command":                 "which aws kubectl",
		"_effective_sandbox_mode": "host",
		effectiveSandboxReasonArg: "exec sandbox disabled by configuration",
	}) {
		t.Fatal("automatic _effective_sandbox_mode=host fallback on local observation was treated as an external effect")
	}
	if builtinEffectPossible(toolExecutionPolicy{}, map[string]interface{}{
		"_tool_name":              "verify",
		"command":                 "test -s /tmp/report.md",
		"_effective_sandbox_mode": "host",
	}) {
		t.Fatal("verify was treated as an external effect")
	}
	if builtinEffectPossible(toolExecutionPolicy{}, map[string]interface{}{
		"_tool_name":              "terminal",
		"command":                 "aws ecr describe-images --repository-name new-pps --region ap-southeast-1",
		"_effective_sandbox_mode": "host",
		"_network_shared":         true,
		credentialReadArgKey:      true,
	}) {
		t.Fatal("read-only remote observation command was treated as an external effect")
	}
	if !builtinEffectPossible(toolExecutionPolicy{}, map[string]interface{}{
		"_tool_name":              "terminal",
		"command":                 "systemctl restart app",
		"sandbox":                 "host",
		"_effective_sandbox_mode": "host",
	}) {
		t.Fatal("explicit sandbox=host mutation should still be treated as an external effect")
	}
}

func TestToolGuardrailsAllowBoundedFanoutWithCommandSubstitutionAndGuards(t *testing.T) {
	for _, command := range []string{
		`for spec in "cw3-return-go-api:v20261014162544:dev" "cw3-return-web-shop:v20261014165212:dev"; do repo=${spec%%:*}; rest=${spec#*:}; tag=${rest%%:*}; br=${rest##*:}; out=$(gh api "repos/channelwill/$repo/compare/$tag...$br" --jq '{status: .status, ahead_by: .ahead_by}'); if [ -z "$out" ]; then continue; fi; echo "=== $repo ==="; echo "$out" | sed 's/^/  /'; git -C "/workspace/$repo" status -sb; done`,
		`for repo in api web; do for sh in $(gh api "repos/org/$repo/commits" --jq '.[].sha'); do gh api "repos/org/$repo/commits/$sh/pulls"; done; done`,
		`set -e; CTX="arn:aws:eks:ap-southeast-1:111122223333:cluster/prod"; NS="platform"; for svc in svc-a svc-b svc-c; do kubectl --context "$CTX" -n "$NS" get deploy "$svc"; done`,
		`ORG="acme"; for item in "repo-a:v1" "repo-b:v2"; do name="${item%%:*}"; tag="${item#*:}"; gh release view "$tag" --repo "$ORG/$name"; done`,
		`for h in sealapps.com sealapps.net www.sealapps.com; do echo "== $h NS: $(dig +short NS $h | tr '\n' ' ')"; done`,
		`for n in biswebsit.sealapps.com biswebdev.sealapps.com sealapps.com www.sealapps.com bisweb.sealapps.com; do printf '%-28s A=%s CNAME=%s\n' "$n" "$(dig +short A $n | tr '\n' ',')" "$(dig +short CNAME $n)"; done`,
		`for pr in 3476 3478; do echo -n "#$pr "; gh api "repos/channelwill/cw3-gitops/commits/$(gh api repos/channelwill/cw3-gitops/pulls/$pr --jq .head.sha)/check-runs" --jq '.check_runs | length' 2>&1; done`,
	} {
		called := false
		exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
			called = true
			return "ok", nil
		})
		if _, err := exec(map[string]interface{}{
			"_tool_name": "terminal",
			"command":    command,
		}); err != nil || !called {
			t.Fatalf("bounded fan-out loop was refused: command=%q err=%v called=%v", command, err, called)
		}
	}
	// A loop that only references an outer scalar variable without varying by
	// the loop iterator is still polling, not fan-out.
	exec := NewToolGuardrails().Middleware(func(args map[string]interface{}) (string, error) {
		return "ok", nil
	})
	if _, err := exec(map[string]interface{}{
		"_tool_name": "terminal",
		"command":    `CTX="prod"; for i in 1 2 3; do kubectl --context "$CTX" get pods -n app; done`,
	}); err == nil || !strings.Contains(err.Error(), "watch_external") {
		t.Fatalf("expected outer-only loop without iterator variation to be blocked as polling, got %v", err)
	}
}
