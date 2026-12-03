package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"selfmind/internal/control"
	"selfmind/internal/gateway/api"
	"selfmind/internal/kernel/llm"
)

// An invalid reuse claim in finish_run's plan_patch is the model's input, and
// an unavailable reuse source is a completion precondition. Neither means the
// result could not be stored: both must come back as a correctable refusal and
// leave the Run open, instead of ending it as finalization_failed.
func TestFinishReuseClaimRefusalStaysCorrectable(t *testing.T) {
	finish := func(id string, args map[string]interface{}) llm.ToolCall {
		raw, _ := json.Marshal(args)
		return llm.ToolCall{ID: id, Function: "finish_run", Args: string(raw)}
	}
	cases := []struct {
		name                 string
		verificationRequired bool
		wantCode, wantRetry  string
		wantText             []string
		recover              []func(n int32, stepID string) llm.ToolCall
		wantStatus           string
	}{
		{
			// Rejected by the claim-shape check before any source lookup.
			name: "claim on a step without required verification", verificationRequired: false,
			wantCode: "condition_assessment_invalid", wantRetry: "corrected_input",
			wantText: []string{"does not require verification", "omit reuse_prior_verification"},
			recover: []func(int32, string) llm.ToolCall{
				func(_ int32, stepID string) llm.ToolCall {
					return finish("finish-corrected", map[string]interface{}{"status": "done", "final_response": submittedFinalBody,
						"plan_patch":  []map[string]interface{}{{"step_id": stepID, "status": "completed"}},
						"assessments": []map[string]interface{}{{"step_id": stepID, "result": "met", "evidence_refs": []string{"read"}, "reason": "Read input contents"}}})
				},
			},
			wantStatus: "done",
		},
		{
			// Rejected by the source lookup, which wraps a typed precondition
			// with plan context on its way up.
			name: "claim without an exact source verification", verificationRequired: true,
			wantCode: "completion_precondition", wantRetry: "after_state_change",
			wantText: []string{"cannot reuse prior verification", "no exact source verification"},
			recover: []func(int32, string) llm.ToolCall{
				func(n int32, stepID string) llm.ToolCall {
					return planCall(n, map[string]interface{}{"step_id": stepID, "step": "Inspect input", "status": "pending", "success_criteria": "Input contents are known", "verification_required": true})
				},
				func(_ int32, _ string) llm.ToolCall {
					return finish("finish-blocked", map[string]interface{}{"status": "blocked", "final_response": submittedFinalBody,
						"next_steps": []string{"Run verify for the input check before completing it."}})
				},
			},
			wantStatus: "blocked",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := &receiptScriptedProvider{}
			refusal, last := "", ""
			provider.observe = func(req llm.ChatRequest) {
				for _, m := range req.Messages {
					if m.Name == "finish_run" {
						if refusal == "" {
							refusal = m.Content
						}
						last = m.Content
					}
				}
			}
			stepID := ""
			provider.script = func(n int32, plan []map[string]interface{}) []llm.ToolCall {
				switch {
				case n == 1:
					return []llm.ToolCall{planCall(n, map[string]interface{}{"step": "Inspect input", "status": "in_progress", "success_criteria": "Input contents are known", "verification_required": tc.verificationRequired})}
				case n == 2:
					stepID = fmt.Sprint(plan[0]["step_id"])
					return []llm.ToolCall{{ID: "read", Function: "read_file", Args: `{"path":"input.txt"}`}}
				case n == 3:
					return []llm.ToolCall{finish("finish-claim", map[string]interface{}{"status": "done", "final_response": submittedFinalBody,
						"plan_patch": []map[string]interface{}{{"step_id": stepID, "status": "completed", "reuse_prior_verification": true, "reuse_reason": "The read in this Run already showed the input."}}})}
				case int(n-4) < len(tc.recover):
					return []llm.ToolCall{tc.recover[n-4](n, stepID)}
				default:
					t.Errorf("unexpected recovery loop: %d; last finish result: %s", n, last)
					return nil
				}
			}
			flow := newPlanFlowDaemon(t, provider)
			response, code := flow.daemon.ProcessMessage(context.Background(), api.MessageRequest{Platform: "cli", PlatformUserID: "local", Channel: "plan-flow", WorkspaceID: flow.ws.ID, Content: "Inspect input.txt and report the scope", ApprovalMode: "full-auto"})
			if code != 200 || response.Outcome == nil {
				t.Fatalf("run did not return an outcome: %d %+v", code, response)
			}
			if response.Outcome.CompletionReason == "finalization_failed" || response.Outcome.Status != tc.wantStatus {
				t.Fatalf("correctable claim ended the Run: status=%s reason=%s content=%q", response.Outcome.Status, response.Outcome.CompletionReason, response.Content)
			}
			if want := int32(3 + len(tc.recover)); provider.calls.Load() != want {
				t.Fatalf("model calls=%d, want %d", provider.calls.Load(), want)
			}
			for _, want := range append([]string{"not committed"}, tc.wantText...) {
				if !strings.Contains(refusal, want) {
					t.Errorf("refusal missing %q: %s", want, refusal)
				}
			}
			if strings.Contains(refusal, errRunResultCommit.Error()) {
				t.Errorf("refusal claims a storage failure: %s", refusal)
			}
			for _, want := range []string{`"error_code":"` + tc.wantCode + `"`, `"retryability":"` + tc.wantRetry + `"`} {
				if flow.count(t, response.Task.ID, "tool.completed", want) != 1 {
					t.Errorf("finish refusal not recorded as %s", want)
				}
			}
			if flow.count(t, response.Task.ID, "run.finished", "") != 1 {
				t.Fatal("refusal committed a result or the correction did not")
			}
		})
	}
}

// Classification follows the cause through wrapping, in both directions: a
// wrapped correctable cause stays correctable, and a wrapped storage failure or
// cancellation keeps its original meaning.
func TestCompletionToolErrorClassifiesWrappedCauses(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("plan[0] (step_x) cannot reuse prior verification: %w", err) }
	var commit *completionCommitError
	if got := completionToolError(wrap(sql.ErrConnDone)); !errors.As(got, &commit) || !errors.Is(commit.ToolRunError(), errRunResultCommit) {
		t.Fatalf("wrapped storage failure lost its meaning: %T %v", got, got)
	}
	if got := completionToolError(wrap(control.ErrRunCancellationRequested)); !errors.As(got, &commit) || !errors.Is(commit.ToolRunError(), context.Canceled) {
		t.Fatalf("wrapped cancellation lost its meaning: %T %v", got, got)
	}
	stale := &control.StalePlanStepReferenceError{StepID: "old", RunID: "run", Current: []string{"step_1"}}
	var failure *completionFailure
	if got := completionToolError(wrap(stale)); !errors.As(got, &failure) || failure.ToolRetryability() != "corrected_input" {
		t.Fatalf("wrapped input error lost its correction path: %T %v", got, got)
	}
}
