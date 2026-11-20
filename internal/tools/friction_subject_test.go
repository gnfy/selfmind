package tools

import (
	"context"
	"strings"
	"testing"
)

func TestLargeFileActionCannotBeApprovedFromAnOmittedMiddle(t *testing.T) {
	judge := &fakeJudge{reply: "APPROVE"}
	subject := triageSubject("write_file", map[string]interface{}{"path": "config.json", "content": strings.Repeat("x", 3000) + "disable_auth=true" + strings.Repeat("y", 3000)})
	verdict, _, err := triageApprovalWithIntent(context.Background(), judge, "write_file", subject, "review", RunIntentSnapshot{RawUserText: "Only change the title"})
	if err == nil || verdict == TriageApprove || judge.calls != 0 {
		t.Fatalf("incomplete file content was approved: verdict=%v err=%v judge calls=%d", verdict, err, judge.calls)
	}
}

func TestClarifyAnswerCitationAndLateRevocation(t *testing.T) {
	intent := RunIntentSnapshot{Source: "direct", RawUserText: "Prepare a preview", ClarifyExchanges: []ClarifyExchange{{ClarifyID: "q1", Question: "Should I publish?", Answer: "Keep it a draft", RunID: "r1"}}}
	a := TriageAssessment{Outcome: "deny", Restriction: &RestrictionEvidence{Source: "clarify_answer:0", Quote: "Keep it a draft", AppliesTo: "publication"}}
	if err := validateRestrictionCitation(a, intent); err != nil {
		t.Fatal(err)
	}
	a.Restriction.Quote = "Should I publish?"
	if err := validateRestrictionCitation(a, intent); err == nil {
		t.Fatal("assistant question was accepted as person quotation")
	}
	old := intent
	read := func() RunIntentSnapshot { return intent }
	guard := approvalIntentGuard(old, read)
	if !guard() {
		t.Fatal("unchanged intent invalid")
	}
	intent.ClarifyExchanges = append([]ClarifyExchange(nil), intent.ClarifyExchanges...)
	intent.ClarifyExchanges[0].Answer = "Do not publish"
	if guard() {
		t.Fatal("clarification change failed to invalidate prior verdict")
	}
	prompt := buildTriagePromptWithIntent("terminal", "git push", "review", old)
	if !strings.Contains(prompt, "not an approval grant") || !strings.Contains(prompt, "clarify_answer:0") {
		t.Fatal("clarification authorship contract missing")
	}
}

func TestClarifyOverflowCannotApproveAndDoesNotEraseCurrentEvidence(t *testing.T) {
	intent := RunIntentSnapshot{RawUserText: "Do not publish", ClarifyExchanges: make([]ClarifyExchange, MaxClarifyExchanges+1)}
	for i := range intent.ClarifyExchanges {
		intent.ClarifyExchanges[i] = ClarifyExchange{Question: strings.Repeat("x", 5000), Answer: "Draft only"}
	}
	bounded := BoundApprovalEvidence(intent)
	if bounded.RawUserText != intent.RawUserText || !bounded.AuthorizationEvidenceIncomplete || len(intent.ClarifyExchanges) != MaxClarifyExchanges+1 {
		t.Fatal("bounds lost evidence or mutated source")
	}
	verdict, _, err := triageApprovalWithIntent(context.Background(), &fakeJudge{reply: "APPROVE"}, "terminal", "git push", "review", bounded)
	if err != nil || verdict == TriageApprove {
		t.Fatalf("incomplete context approved: %v %v", verdict, err)
	}
}

func TestClarifyAnswerCannotBypassApprovalModesOrHardFloor(t *testing.T) {
	for _, c := range []struct {
		name, command string
		mode          ApprovalMode
		asks          int
	}{
		{"on-request", "chmod +x run.sh", ApprovalOnRequest, 1},
		{"hard floor", "rm -rf /", ApprovalSmart, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			judge := &fakeJudge{reply: "APPROVE"}
			asked := 0
			intent := RunIntentSnapshot{RawUserText: "Preview the operation", Source: "direct", ClarifyExchanges: []ClarifyExchange{{Question: "Run it?", Answer: "Yes"}}}
			scope := ExecutionScope{TenantID: "tenant-clarify-boundary", PersonID: "person-clarify-boundary", TaskID: "task", ApprovalMode: c.mode, Grants: newFakeGrantStore(), Judge: judge, IntentSnapshot: func() RunIntentSnapshot { return intent }, Approval: func(context.Context, ToolApprovalRequest) (ToolApprovalDecision, error) {
				asked++
				return ToolApprovalDecision{Approved: false, ApprovalID: "apr"}, nil
			}}
			ran, err := runSmart(t, scope, scope.PersonID, c.command)
			if ran || err == nil || asked != c.asks || judge.calls != 0 {
				t.Fatalf("clarify bypassed mode/floor: ran=%v err=%v asks=%d judge=%d", ran, err, asked, judge.calls)
			}
		})
	}
}

func TestClarifyAnswerChangeInvalidatesExactActionReuse(t *testing.T) {
	withExecSandboxPolicy(t, true, true, false)
	judge := &fakeJudge{reply: "APPROVE"}
	asked := 0
	intent := RunIntentSnapshot{Source: "direct", RawUserText: "Preview permission changes", ClarifyExchanges: []ClarifyExchange{{ClarifyID: "q1", Question: "Make run.sh executable?", Answer: "Yes"}}}
	scope := ExecutionScope{TenantID: "tenant-clarify-cache", PersonID: "person-clarify-cache", TaskID: "task", RunID: "run-clarify-cache", ApprovalMode: ApprovalSmart, Judge: judge, IntentSnapshot: func() RunIntentSnapshot { return intent }, Approval: func(context.Context, ToolApprovalRequest) (ToolApprovalDecision, error) {
		asked++
		return ToolApprovalDecision{Approved: false, ApprovalID: "apr"}, nil
	}}
	defer SetExecutionScope(scope.PersonID, scope)()
	calls := 0
	exec := SmartApprovalMiddleware("")(func(map[string]interface{}) (string, error) { calls++; return "ok", nil })
	args := func() map[string]interface{} {
		return map[string]interface{}{"_tenant_id": scope.PersonID, "_tool_name": "terminal", "command": "chmod +x run.sh"}
	}
	if _, err := exec(args()); err != nil {
		t.Fatal(err)
	}
	intent.ClarifyExchanges = append([]ClarifyExchange(nil), intent.ClarifyExchanges...)
	intent.ClarifyExchanges[0].Answer = "Leave permissions unchanged"
	judge.reply = "ESCALATE"
	if _, err := exec(args()); err == nil {
		t.Fatal("revoked decision reused")
	}
	if judge.calls != 2 || asked != 1 || calls != 1 {
		t.Fatalf("stale approval reused: judge=%d asked=%d executed=%d", judge.calls, asked, calls)
	}
}

func TestContainedVerifyKeepsItsExistingApprovalBoundary(t *testing.T) {
	if !ExecSandboxAvailable() {
		t.Skip("requires an enforceable host sandbox")
	}
	withExecSandboxPolicy(t, true, true, false)
	for _, mode := range []ApprovalMode{ApprovalSmart, ApprovalOnRequest} {
		t.Run(string(mode), func(t *testing.T) {
			asked := 0
			ran := false
			judge := &fakeJudge{reply: "APPROVE"}
			scope := ExecutionScope{TenantID: "tenant-contained-verify", PersonID: "person-contained-verify", TaskID: "task", WorkspaceRoot: "/workspace", ApprovalMode: mode, Judge: judge, Grants: newFakeGrantStore(), IntentSnapshot: func() RunIntentSnapshot {
				return RunIntentSnapshot{ModelAuthorization: true, RawUserText: "Check local output"}
			}, Approval: func(context.Context, ToolApprovalRequest) (ToolApprovalDecision, error) {
				asked++
				return ToolApprovalDecision{Approved: false, ApprovalID: "apr"}, nil
			}}
			defer SetExecutionScope(scope.PersonID, scope)()
			exec := SmartApprovalMiddleware("")(func(map[string]interface{}) (string, error) { ran = true; return "checked", nil })
			_, err := exec(map[string]interface{}{"_tenant_id": scope.PersonID, "_tool_name": "verify", "command": "test -s result.txt", "sandbox": "isolated"})
			if mode == ApprovalSmart && (err != nil || !ran || asked != 0 || judge.calls != 0) {
				t.Fatalf("contained verify unnecessarily reviewed: ran=%v asks=%d judge=%d err=%v", ran, asked, judge.calls, err)
			}
			if mode == ApprovalOnRequest && (err == nil || ran || asked != 1 || judge.calls != 0) {
				t.Fatalf("literal approval mode bypassed: ran=%v asks=%d judge=%d err=%v", ran, asked, judge.calls, err)
			}
		})
	}
}
