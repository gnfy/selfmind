package kernel

import (
	"context"
	"encoding/json"
	"strings"

	"selfmind/internal/kernel/llm"
)

// unresolvedPlanStepsFromResult reads the plan update_plan ACCEPTED. The
// durable projection keeps a requested but unassessed cancellation open, so the
// requested arguments overstate what is resolved: judging them let a Run finish
// done while its stored plan still had a pending step. A result without a
// readable plan is no evidence either way (ok=false): the caller keeps the last
// accepted list rather than failing open to the request.
func unresolvedPlanStepsFromResult(call llm.ToolCall, result toolExecutionResult) ([]string, bool) {
	return acceptRunPlanReceipt(nil, call, result)
}

// The same accepted receipt advances the completion view and execution cursor.
// A raw request, failed call or historical/transfer selection advances neither.
func acceptRunPlanReceipt(ctx context.Context, call llm.ToolCall, result toolExecutionResult) ([]string, bool) {
	unresolved, _, ok := acceptRunPlanReceiptWithPending(ctx, call, result)
	return unresolved, ok
}

func acceptRunPlanReceiptWithPending(ctx context.Context, call llm.ToolCall, result toolExecutionResult) ([]string, int, bool) {
	unresolved, pendingCount, _, ok := acceptRunPlanReceiptDetailed(ctx, call, result)
	return unresolved, pendingCount, ok
}

func acceptRunPlanReceiptDetailed(ctx context.Context, call llm.ToolCall, result toolExecutionResult) ([]string, int, bool, bool) {
	if ctx != nil && !result.success {
		return nil, 0, false, false
	}
	name := strings.TrimSpace(call.Function)
	if name != "update_plan" && name != "work_select" {
		return nil, 0, false, false
	}
	var accepted struct {
		ExecutionRunID string `json:"execution_run_id"`
		Version        int    `json:"plan_version"`
		Status         string `json:"status"`
		CommitMode     string `json:"commit_mode"`
		Action         string `json:"action"`
		Plan           []struct {
			StepID               string `json:"step_id"`
			Step                 string `json:"step"`
			Status               string `json:"status"`
			VerificationRequired bool   `json:"verification_required"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(result.rawResult), &accepted); err != nil || accepted.Plan == nil {
		return nil, 0, false, false
	}
	if name == "work_select" && (accepted.Status != "committed" || accepted.CommitMode != "direct" || accepted.Action != "resume") {
		return nil, 0, false, false
	}
	if ctx != nil && name == "work_select" {
		if scope, ok := ToolInvocationScopeFromContext(ctx); ok && scope.RunID != "" && accepted.ExecutionRunID != "" && accepted.ExecutionRunID != scope.RunID {
			return nil, 0, false, false
		}
	}
	if current, _ := CurrentRunExecutionPlan(ctx); accepted.Version > 0 && accepted.Version < current {
		return nil, 0, false, false
	}
	currentStep := ""
	for _, step := range accepted.Plan {
		if step.Status == "in_progress" {
			currentStep = step.StepID
			break
		}
	}
	if accepted.Version > 0 {
		UpdateRunExecutionPlan(ctx, accepted.Version, currentStep)
	}
	unresolved := make([]string, 0, len(accepted.Plan))
	pendingCount := 0
	inProgressVerificationRequired := false
	for _, step := range accepted.Plan {
		status := strings.TrimSpace(step.Status)
		if status == "completed" || status == "cancelled" {
			continue
		}
		if status != "in_progress" {
			pendingCount++
		} else if step.VerificationRequired {
			inProgressVerificationRequired = true
		}
		name := strings.TrimSpace(step.Step)
		if name == "" {
			name = "unnamed step"
		}
		unresolved = append(unresolved, name)
	}
	return unresolved, pendingCount, inProgressVerificationRequired, true
}

func autoCloseTailInProgressPlanStep(ctx context.Context, eventCh chan string, verificationRequired bool) bool {
	if verificationRequired {
		return false
	}
	completer := tailPlanStepCompleterFromContext(ctx)
	if completer == nil {
		return true
	}
	version, stepID := CurrentRunExecutionPlan(ctx)
	stepID = strings.TrimSpace(stepID)
	if version <= 0 || stepID == "" {
		return false
	}
	rawReceipt, err := completer(ctx, stepID)
	if err != nil {
		return false
	}
	var receiptMeta struct {
		AcceptanceReview []string `json:"acceptance_review"`
	}
	if err := json.Unmarshal([]byte(rawReceipt), &receiptMeta); err != nil || len(receiptMeta.AcceptanceReview) > 0 {
		return false
	}
	unresolved, pendingCount, _, ok := acceptRunPlanReceiptDetailed(
		ctx,
		llm.ToolCall{Function: "update_plan"},
		toolExecutionResult{success: true, rawResult: rawReceipt},
	)
	if !ok || len(unresolved) > 0 || pendingCount > 0 {
		return false
	}
	emitStructuredToolEvent(eventCh, "update_plan", map[string]interface{}{
		"explanation": "Completed final in-progress step.",
	}, rawReceipt, nil)
	return true
}
