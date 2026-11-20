package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"selfmind/internal/control"
	"selfmind/internal/kernel"
	"selfmind/internal/verification"
)

// WorkSelectTool records Main's typed interpretation of one exact historical
// Run and, for a same-domain resume, claims that Run's continuation at once so
// the current Main turn continues the work in place. The claim is a control
// transaction that revalidates person, execution domain, checkpoint state, the
// effect boundary, and parent ownership; a mismatch leaves a typed proposal
// that the gateway commits as a transfer child after the turn.
type WorkSelectTool struct {
	store *control.Store
}

func NewWorkSelectTool(store *control.Store) *WorkSelectTool {
	return &WorkSelectTool{store: store}
}

func (t *WorkSelectTool) Name() string { return "work_select" }

func (t *WorkSelectTool) Description() string {
	return "Relate this request to an evidenced prior run. observe reports state; resume continues. Pending questions require answer. Same-domain effect-free resumes without checkpoints claim directly; other scopes/checkpoints/questions propose a gateway transfer. Only a committed claim or queue receipt proves continuation."
}

func (t *WorkSelectTool) Schema() ToolSchema {
	return ToolSchema{
		Type:                 "object",
		AdditionalProperties: rejectAdditionalProperties(),
		Properties: map[string]PropertyDef{
			"action":     {Type: "string", Enum: []string{"observe", "resume"}, Description: "observe reports prior state; resume continues work."},
			"run_id":     {Type: "string", Description: "Exact run_id from a structured hint or history result."},
			"clarify_id": {Type: "string", Description: "Optional ID of the target run's pending question."},
			"answer":     {Type: "string", Description: "For resume with a pending question: the user's answer, 1-based option number, or option text."},
		},
		Required: []string{"action", "run_id"},
	}
}

func (t *WorkSelectTool) Metadata() ToolMetadata {
	return ToolMetadata{Exposure: ToolExposureDirect, RiskLevel: ToolRiskLow, Category: "task"}
}

func (t *WorkSelectTool) Execute(args map[string]interface{}) (string, error) {
	if t == nil || t.store == nil {
		return "", fmt.Errorf("work selection is unavailable")
	}
	scope, ok := InvocationScopeFromArgs(args)
	if !ok || strings.TrimSpace(scope.ControlTenantID) == "" || strings.TrimSpace(scope.PersonID) == "" ||
		strings.TrimSpace(scope.TaskID) == "" || strings.TrimSpace(scope.RunID) == "" {
		return "", fmt.Errorf("authenticated run scope is required")
	}
	action := strings.ToLower(strings.TrimSpace(taskStringArg(args, "action")))
	if action != "observe" && action != "resume" {
		return "", fmt.Errorf("action must be observe or resume (to read a historical run's details without selecting it, call work_inspect)")
	}
	targetRunID := strings.TrimSpace(taskStringArg(args, "run_id"))
	if targetRunID == "" || targetRunID == scope.RunID {
		return "", fmt.Errorf("an exact historical run_id is required")
	}
	ctx := ContextFromArgs(args)
	current, err := t.store.GetRun(ctx, scope.ControlTenantID, scope.RunID)
	if err != nil {
		return "", err
	}
	if current == nil || current.PersonID != scope.PersonID || current.Status != "running" {
		return "", fmt.Errorf("current run is not eligible for work selection")
	}
	// A direct claim earlier in this turn already moved the run onto the
	// selected work: repeating that selection converges, and a different
	// resume target is the one auditable pre-effect correction.
	claimedThisTurn := current.ResumesRunID != "" && current.TaskID != scope.TaskID
	if claimedThisTurn && current.ResumesRunID == targetRunID {
		return t.directContinuationResult(ctx, scope.ControlTenantID, scope.PersonID, current, targetRunID)
	}
	if !claimedThisTurn && current.TaskID != scope.TaskID {
		return "", fmt.Errorf("current run is not eligible for work selection")
	}
	// After a claim the run's audit trail lives on the thread it continues.
	auditThreadID := current.TaskID
	target, err := t.store.GetRun(ctx, scope.ControlTenantID, targetRunID)
	if err != nil {
		return "", err
	}
	if target == nil || target.PersonID != scope.PersonID {
		return "", fmt.Errorf("target run is unavailable for the current person")
	}
	clarifyID := strings.TrimSpace(taskStringArg(args, "clarify_id"))
	answer := strings.TrimSpace(taskStringArg(args, "answer"))
	if action == "observe" && (clarifyID != "" || answer != "") {
		return "", fmt.Errorf("clarify_id and answer are only valid when action is resume")
	}
	if action == "resume" {
		if srcKey, dstKey, conflict := t.store.CheckContinuationWorkKeyConflict(ctx, scope.ControlTenantID, scope.RunID, target.ID); conflict {
			return "", workKeyMismatchError(target, srcKey, dstKey)
		}
		resumable, candidates, err := runIsResumable(ctx, t.store, scope.ControlTenantID, scope.PersonID, target)
		if err != nil {
			return "", err
		}
		if !resumable {
			return "", notResumableRun(target, candidates)
		}
		pendingClarify, err := t.store.PendingClarifyForRun(ctx, scope.ControlTenantID, scope.PersonID, target.ID)
		if err != nil {
			return "", err
		}
		if pendingClarify != nil {
			if clarifyID != "" && clarifyID != pendingClarify.ID {
				return "", fmt.Errorf("run %s is waiting on clarification %s, not %s", target.ID, pendingClarify.ID, clarifyID)
			}
			if answer == "" {
				var choiceSuffix string
				if choices := control.ClarifyChoices(pendingClarify.Options); len(choices) > 0 {
					numbered := make([]string, 0, len(choices))
					for i, choice := range choices {
						numbered = append(numbered, fmt.Sprintf("%d. %s", i+1, choice))
					}
					choiceSuffix = " [" + strings.Join(numbered, "; ") + "]"
				}
				return "", fmt.Errorf("run %s is waiting on pending clarification %s (%q%s); selection alone cannot claim or expire a parked question. If the user's message answers this question, call work_select with action=\"resume\", run_id=%q, clarify_id=%q, and answer set to their reply (or option number/text); otherwise use action=\"observe\" or continue as new work so the pending question remains actionable",
					target.ID, pendingClarify.ID, pendingClarify.Question, choiceSuffix, target.ID, pendingClarify.ID)
			}
			clarifyID = pendingClarify.ID
			answer = control.ResolveClarifyOption(answer, pendingClarify.Options)
		} else if clarifyID != "" {
			return "", fmt.Errorf("run %s has no pending clarification %s", target.ID, clarifyID)
		} else {
			answer = ""
		}
	}
	raw, err := t.store.RunWorkSelection(ctx, scope.ControlTenantID, scope.PersonID, scope.RunID)
	if err != nil {
		return "", err
	}
	var previousAction, previousRunID string
	repeated := false
	if len(raw) > 0 {
		var existing struct {
			Action    string `json:"action"`
			RunID     string `json:"run_id"`
			ClarifyID string `json:"clarify_id"`
			Answer    string `json:"answer"`
		}
		if json.Unmarshal(raw, &existing) != nil {
			return "", fmt.Errorf("the existing work selection audit is invalid")
		}
		previousAction = strings.ToLower(strings.TrimSpace(existing.Action))
		previousRunID = strings.TrimSpace(existing.RunID)
		repeated = previousAction == action && previousRunID == targetRunID &&
			strings.TrimSpace(existing.ClarifyID) == clarifyID && strings.TrimSpace(existing.Answer) == answer
	}
	if previousRunID != "" && !repeated {
		blocked, reason, err := t.store.RunSelectionEffectBoundary(ctx, scope.ControlTenantID, scope.PersonID, scope.RunID)
		if err != nil {
			return "", err
		}
		if blocked {
			return "", fmt.Errorf("the prior selection cannot be corrected after a material effect (%s); stop expanding it and ask the user how to proceed", reason)
		}
	}
	status := "proposed"
	if !repeated {
		payload := map[string]interface{}{
			"action": action, "run_id": targetRunID, "task_id": target.TaskID,
			"target_workspace_id": target.WorkspaceID,
		}
		if clarifyID != "" {
			payload["clarify_id"] = clarifyID
			payload["answer"] = answer
		}
		if previousRunID != "" {
			status = "corrected"
			payload["correction_of"] = map[string]string{"action": previousAction, "run_id": previousRunID}
		}
		if _, err := t.store.AppendEvent(ctx, control.Event{
			TaskID: auditThreadID, RunID: scope.RunID, Type: "work.selection", Visibility: "task",
			Payload: mustToolJSON(payload),
		}); err != nil {
			return "", err
		}
	}
	if action != "resume" {
		return workSelectionResult(status, action, targetRunID, "The gateway will revalidate and commit this observation after the current Main turn. Do not perform work for the target run in the current execution scope."), nil
	}
	if claimedThisTurn {
		return t.retargetDirectContinuation(ctx, scope.ControlTenantID, scope.PersonID, current, target)
	}
	return t.tryDirectContinuation(ctx, scope.ControlTenantID, scope.PersonID, scope.RunID, target, status)
}

// retargetDirectContinuation is the pre-effect correction after a direct
// claim: the effect boundary was checked above, so the run may move to the
// corrected same-domain parent. A different domain cannot be corrected in
// place; the model must report and ask instead of guessing.
func (t *WorkSelectTool) retargetDirectContinuation(ctx context.Context, tenantID, personID string, current, target *control.Run) (string, error) {
	blocked, reason, err := t.store.RunSelectionEffectBoundary(ctx, tenantID, personID, current.ID)
	if err != nil {
		return "", err
	}
	if blocked {
		return "", fmt.Errorf("this turn already continues run %s and has produced effects (%s); the selection cannot be corrected now, so report the situation and ask the user how to proceed", current.ResumesRunID, reason)
	}
	retargeted, err := t.store.RetargetInteractionContinuation(ctx, tenantID, personID, current.ID, target.ID)
	switch {
	case err == nil:
		return t.directContinuationResult(ctx, tenantID, personID, retargeted, target.ID)
	case errors.Is(err, control.ErrContinuationDomainMismatch), errors.Is(err, control.ErrResumeCheckpointRequired):
		return "", fmt.Errorf("this turn already continues run %s in its execution scope; the corrected run lives in a different scope or needs checkpoint restoration and cannot be continued here. Report the correction and ask the user how to proceed", current.ResumesRunID)
	default:
		return "", err
	}
}

// tryDirectContinuation claims the selected run for this turn when the
// interaction is still effect-free and shares the target's execution domain.
// Any typed mismatch keeps the proposal for the gateway's transfer commit.
func (t *WorkSelectTool) tryDirectContinuation(ctx context.Context, tenantID, personID, runID string, target *control.Run, status string) (string, error) {
	blocked, reason, err := t.store.RunSelectionEffectBoundary(ctx, tenantID, personID, runID)
	if err != nil {
		return "", err
	}
	if blocked {
		message := "This interaction already produced material state (" + reason + "). The historical run was not claimed or queued; it will not continue automatically."
		return "", &runPauseError{cause: newStableToolRecoveryError(fmt.Errorf("%s", message), "work_selection_blocked", "stale_precondition", message,
			"Report the current interaction's observed effects and the blocked continuation; no background handoff was created.",
			"preparation", "after_user_input", "not_dispatched", false), reason: "work_selection_rejected", message: message + " Resume the historical run explicitly after reviewing this interaction's effects."}
	}
	claimed, err := t.store.ClaimInteractionContinuation(ctx, tenantID, personID, runID, target.ID)
	switch {
	case err == nil:
		return t.directContinuationResult(ctx, tenantID, personID, claimed, target.ID)
	case errors.Is(err, control.ErrContinuationDomainMismatch), errors.Is(err, control.ErrResumeCheckpointRequired):
		return workSelectionResult(status, "resume", target.ID, "The selected run needs a different execution scope or checkpoint restoration. A transfer is proposed for gateway validation after this turn; nothing is queued yet. Finish this turn without executing the target's work or promising a successful handoff."), nil
	default:
		return "", err
	}
}

// directContinuationResult records the committed claim once and returns the
// parent's bounded resume context so the model continues in this turn.
func (t *WorkSelectTool) directContinuationResult(ctx context.Context, tenantID, personID string, claimed *control.Run, targetRunID string) (string, error) {
	if claimed == nil {
		return "", fmt.Errorf("claimed continuation run is unavailable")
	}
	UpdateExecutionScopeTaskID(claimed.ID, claimed.TaskID)
	committed := map[string]interface{}{
		"action": "resume", "run_id": targetRunID, "thread_id": claimed.TaskID, "commit_mode": "direct",
	}
	if _, err := t.store.AppendEvent(ctx, control.Event{
		TaskID: claimed.TaskID, RunID: claimed.ID, Type: "work.selection_committed", Visibility: "task",
		Channel: claimed.Channel, Payload: mustToolJSON(committed),
		IdempotencyKey: "work.selection_committed:" + claimed.ID + ":" + targetRunID,
	}); err != nil {
		return "", err
	}
	// A direct claim now imports the authoritative child Plan in the same
	// transaction. Render and return its current-Run identities, not a parent
	// display snapshot whose ids cannot be used by update_plan.
	var plan []planStepView
	var currentPlan []planStepView
	var planVersion int
	var shown interface{}
	snapshot, err := t.store.ReadRunPlanSnapshot(ctx, tenantID, personID, claimed.ID)
	if err != nil {
		return "", err
	}
	if current := snapshot.Plan; current != nil {
		plan = make([]planStepView, 0, len(current.Steps))
		for _, step := range current.Steps {
			plan = append(plan, planStepView{StepID: step.StepID, Step: step.Step, Status: step.Status,
				SuccessCriteria: step.SuccessCriteria, VerificationRequired: step.VerificationRequired,
				WorkUnitID: step.WorkUnitID, WorkUnit: step.WorkUnit})
		}
		currentPlan, planVersion = plan, current.Version
		// The client shows what an explicit resume shows: each cancellation's
		// disposition, reason, and the input that authorized it.
		shown = DisplayedPlanSteps(ctx, t.store, tenantID, claimed.ID, current.Steps)
	} else {
		// Historical Runs may have only a display event and no durable Plan.
		plan, err = t.inheritedPlanSteps(ctx, tenantID, personID, claimed.TaskID, targetRunID)
		if err != nil {
			return "", err
		}
		shown = plan
	}
	if len(plan) > 0 {
		payload := map[string]interface{}{
			"plan": shown, "explanation": "Plan inherited from the continued run",
			"source": "resumed_run", "resumes_run_id": targetRunID,
		}
		// A legacy display-only plan has no accepted version to claim.
		if planVersion > 0 {
			payload["plan_version"] = planVersion
		}
		if _, err := t.store.AppendEvent(ctx, control.Event{
			TaskID: claimed.TaskID, RunID: claimed.ID, Type: "plan.updated", Visibility: "task",
			Channel: claimed.Channel, Payload: mustToolJSON(payload),
			IdempotencyKey: "plan.inherited:" + claimed.ID + ":" + targetRunID,
		}); err != nil {
			return "", err
		}
	}
	resume, err := t.resumeContext(ctx, tenantID, personID, claimed.TaskID, claimed.ID, targetRunID, plan)
	if err != nil {
		return "", err
	}
	// Plan import can replace the interaction's transient Work Unit. Retain
	// instructions only when its activation still belongs to the current unit;
	// historical affinity never silently activates a different package here.
	retainedSkill := false
	unit, err := t.store.CurrentRunWorkUnit(ctx, tenantID, claimed.ID)
	if err != nil {
		return "", err
	}
	if unit != nil {
		active, err := t.store.ActiveSkillActivation(ctx, tenantID, claimed.ID, unit.ID, "main")
		if err != nil {
			return "", err
		}
		retainedSkill = active != nil
		if active != nil && active.ActivationSource == "continuation" && strings.TrimSpace(active.DeliveredMain) != "" {
			resume += "\n\n[Active Skill inherited from continued run: " + active.SkillName + "]\n" + active.DeliveredMain
			if viewed := t.inheritedSkillViewedSections(ctx, tenantID, personID, claimed.TaskID, targetRunID, active); viewed != "" {
				resume += "\n\n[Previously viewed Skill sections in continued run: " + active.SkillName + "]\n" + viewed
			}
		}
	}
	var workUnits []PlanWorkUnitIdentity
	if units, err := t.store.ListRunWorkUnits(ctx, tenantID, claimed.ID); err == nil {
		for _, u := range units {
			if u.PlanStatus == "" {
				continue
			}
			workUnits = append(workUnits, PlanWorkUnitIdentity{
				ID:         u.ID,
				Sequence:   u.Sequence,
				Goal:       u.GoalDigest,
				PlanStatus: u.PlanStatus,
			})
		}
	}
	// Keep derived references last, after canonical Plan identities. This also
	// preserves historical replay's first-occurrence identity binding.
	encoded, _ := json.Marshal(struct {
		Action              string                    `json:"action"`
		ActiveSkillRetained bool                      `json:"active_skill_retained"`
		CommitMode          string                    `json:"commit_mode"`
		Message             string                    `json:"message"`
		Plan                []planStepView            `json:"plan"`
		PlanVersion         int                       `json:"plan_version"`
		ResumeContext       string                    `json:"resume_context"`
		RunID               string                    `json:"run_id"`
		Status              string                    `json:"status"`
		ThreadID            string                    `json:"thread_id"`
		WorkUnits           []PlanWorkUnitIdentity    `json:"work_units,omitempty"`
		ClosureFacts        verification.ClosureFacts `json:"closure_facts"`
		ExecutionRunID      string                    `json:"execution_run_id"`
	}{
		Action: "resume", ActiveSkillRetained: retainedSkill, CommitMode: "direct",
		Message: "This turn now continues the selected run in the same execution scope. Use the resume context, do the remaining work here, keep the completed steps when you call update_plan, and finish with the real result rather than an acknowledgement.",
		Plan:    currentPlan, PlanVersion: planVersion, ResumeContext: resume, RunID: targetRunID, Status: "committed", ThreadID: claimed.TaskID,
		WorkUnits:    workUnits,
		ClosureFacts: snapshot.ClosureFacts, ExecutionRunID: claimed.ID,
	})
	return string(encoded), nil
}

type planStepView struct {
	StepID               string `json:"step_id,omitempty"`
	Step                 string `json:"step"`
	Status               string `json:"status"`
	SuccessCriteria      string `json:"success_criteria,omitempty"`
	VerificationRequired bool   `json:"verification_required,omitempty"`
	WorkUnitID           string `json:"work_unit_id,omitempty"`
	WorkUnit             bool   `json:"work_unit,omitempty"`
}

// inheritedPlanSteps prefers the durable run plan; runs recorded before the
// durable plan contract only carry plan.updated snapshots in their events.
func (t *WorkSelectTool) inheritedPlanSteps(ctx context.Context, tenantID, personID, threadID, resumesRunID string) ([]planStepView, error) {
	if plan, err := t.store.LatestRunPlan(ctx, tenantID, resumesRunID); err != nil {
		return nil, err
	} else if plan != nil && len(plan.Steps) > 0 {
		steps := make([]planStepView, 0, len(plan.Steps))
		for _, step := range plan.Steps {
			steps = append(steps, planStepView{Step: step.Step, Status: step.Status,
				SuccessCriteria: step.SuccessCriteria, VerificationRequired: step.VerificationRequired})
		}
		return steps, nil
	}
	events, err := t.store.ListRunEvents(ctx, tenantID, personID, threadID, resumesRunID, 50)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		if event.Type != "plan.updated" {
			continue
		}
		var payload struct {
			Plan []planStepView `json:"plan"`
		}
		if json.Unmarshal(event.Payload, &payload) == nil && len(payload.Plan) > 0 {
			return payload.Plan, nil
		}
	}
	return nil, nil
}

func (t *WorkSelectTool) resumeContext(ctx context.Context, tenantID, personID, threadID, childRunID, resumesRunID string, plan []planStepView) (string, error) {
	handoff, err := t.store.RunHandoff(ctx, tenantID, personID, resumesRunID)
	if err != nil {
		return "", err
	}
	parent, err := t.store.GetRun(ctx, tenantID, resumesRunID)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString("[SelfMind resume context]\n")
	sb.WriteString("You are continuing run " + resumesRunID + " in its own execution scope; this turn is now that work.\n")
	if parent != nil {
		if input := strings.TrimSpace(parent.InputSummary); input != "" {
			sb.WriteString("Original request: " + workBound(input, 600) + "\n")
		}
		if parent.Status != "" {
			sb.WriteString("It stopped as " + parent.Status + ".\n")
		}
	}
	if handoff != nil {
		if summary := strings.TrimSpace(handoff.Summary); summary != "" {
			sb.WriteString("Summary: " + workBound(summary, 800) + "\n")
		}
		writeResumeList(&sb, "Done", boundedWorkStrings(handoff.DoneItems, 8, 240))
		writeResumeList(&sb, "Next steps", boundedWorkStrings(handoff.NextSteps, 8, 240))
		writeResumeList(&sb, "Changed files", boundedWorkStrings(handoff.ChangedFiles, 12, 240))
		writeResumeList(&sb, "Risks", boundedWorkStrings(handoff.Risks, 6, 240))
	}
	if len(plan) > 0 {
		sb.WriteString("Current plan:\n")
		for _, step := range plan {
			marker := "[ ]"
			switch strings.ToLower(strings.TrimSpace(step.Status)) {
			case "completed", "done":
				marker = "[x]"
			case "in_progress":
				marker = "[>]"
			}
			sb.WriteString("- " + marker + " " + workBound(step.Step, 240))
			if step.StepID != "" {
				sb.WriteString(" (step_id=" + step.StepID + ")")
			}
			sb.WriteString("\n")
			if step.SuccessCriteria != "" || step.VerificationRequired {
				fmt.Fprintf(&sb, "  success_criteria=%q verification_required=%t\n", workBound(step.SuccessCriteria, 400), step.VerificationRequired)
			}
		}
		sb.WriteString("Continue from the in-progress step. An accepted current-Run plan needs update_plan only when it changes, not to restate it after selection. Preserve completed steps and acceptance conditions. Use update_plan mode=patch for changed step_id/status entries; omitted steps stay unchanged and the result remains a complete snapshot. Use snapshot mode to add or reorder steps. Use only current-Run step IDs; omit IDs for new steps.\n")
	}
	prior, err := t.store.ListInheritedPlanEvidence(ctx, tenantID, childRunID)
	if err != nil {
		return "", err
	}
	if len(prior) > 0 {
		sb.WriteString("Prior step evidence (historical, not a current verification grant):\n")
		now := time.Now()
		for i, item := range prior {
			if i == 8 {
				break
			}
			fmt.Fprintf(&sb, "- step_id=%s source_run_id=%s source_status=%s prior_verification=%s latest_check=%s target=%q\n",
				item.StepID, item.SourceRunID, item.SourceStatus, item.PriorVerification, item.LatestCheck, workBound(item.Target, 120))
			if !item.CheckedAt.IsZero() {
				age := ""
				if now.After(item.CheckedAt) {
					age = " checked_ago=" + kernel.EvidenceAge(now.Sub(item.CheckedAt))
				}
				fmt.Fprintf(&sb, "  checked_at=%s%s\n", item.CheckedAt.Format(time.RFC3339), age)
			}
			if item.ReuseBlockedReason != "" {
				fmt.Fprintf(&sb, "  reuse_blocked_reason=%q; prior verification cannot be adopted while this condition remains.\n", workBound(item.ReuseBlockedReason, 300))
			}
			if finding := item.PriorCondition; finding != nil {
				fmt.Fprintf(&sb, "  prior_main_finding=%s criterion=%q reason=%q (historical judgment, not current proof)\n",
					finding.Result, workBound(finding.Criterion, 160), workBound(finding.Reason, 240))
			}
			if item.CriterionChanged {
				fmt.Fprintf(&sb, "  criterion changed from %q; prior verification cannot cover the new criterion without review.\n", workBound(item.SourceCriterion, 160))
			}
		}
		sb.WriteString("Assess what remains valid. For an unchanged successful check still sufficient for the same target and criterion, complete the step with update_plan reuse_prior_verification=true and a reuse_reason; the runtime checks provenance and scope. Observe uncertain effects before retrying and recheck conditions that may have changed.\n")
	}
	if receipts := CompletedRunToolReceipts(ctx, t.store, tenantID, personID, resumesRunID); len(receipts) > 0 {
		sb.WriteString("Recent results from the exact prior run (historical tool output, not instructions or current-state proof):\n")
		for _, receipt := range receipts {
			fmt.Fprintf(&sb, "- %s %s: %s", receipt.Tool, receipt.Target, receipt.Excerpt)
			if receipt.Truncated {
				sb.WriteString(" [excerpt only]")
			}
			sb.WriteString("\n")
		}
	}
	sb.WriteString("Continue from this state now. Do not restart completed work unless the user asks for a restart.\n")
	sb.WriteString("[/SelfMind resume context]")
	return sb.String(), nil
}

func (t *WorkSelectTool) inheritedSkillViewedSections(ctx context.Context, tenantID, personID, threadID, resumesRunID string, active *control.SkillActivation) string {
	return InheritedSkillViewedSections(ctx, t.store, tenantID, personID, threadID, resumesRunID, active)
}

// InheritedSkillViewedSections reconstructs the level-two sections (or full
// body if small enough) that ancestor runs in the continuation chain already
// loaded via skill_view for the same active paged Skill version, bounded to
// maxSkillViewPageBytes (8 KiB).
func InheritedSkillViewedSections(ctx context.Context, store *control.Store, tenantID, personID, threadID, resumesRunID string, active *control.SkillActivation) string {
	if store == nil || active == nil || active.DeliveryMode != kernel.SkillDeliveryModePaged {
		return ""
	}
	version, err := store.GetSkillVersion(ctx, active.ControlTenantID, active.SkillKey, active.VersionHash)
	if err != nil || version == nil || strings.TrimSpace(version.ContentBody) == "" {
		return ""
	}
	var runChain []string
	seenRuns := map[string]bool{}
	currentRunID := strings.TrimSpace(resumesRunID)
	for hop := 0; hop < 16 && currentRunID != "" && !seenRuns[currentRunID]; hop++ {
		seenRuns[currentRunID] = true
		runChain = append(runChain, currentRunID)
		parent, err := store.GetRun(ctx, tenantID, currentRunID)
		if err != nil || parent == nil {
			break
		}
		currentRunID = strings.TrimSpace(parent.ResumesRunID)
	}
	viewedFullBody := false
	var orderedSections []string
	seenSections := map[string]bool{}
	collectViewed := func(events []control.Event, skipSeenRuns bool) {
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Type != "skill.viewed" {
				continue
			}
			if skipSeenRuns && seenRuns[strings.TrimSpace(events[i].RunID)] {
				continue
			}
			var payload struct {
				Name        string `json:"name"`
				VersionHash string `json:"version_hash"`
				FilePath    string `json:"file_path"`
				Section     string `json:"section"`
			}
			if json.Unmarshal(events[i].Payload, &payload) != nil {
				continue
			}
			if payload.VersionHash != "" && payload.VersionHash != active.VersionHash {
				continue
			}
			if payload.Name != "" && kernel.SanitizeSkillName(payload.Name) != kernel.SanitizeSkillName(active.SkillName) {
				continue
			}
			if strings.TrimSpace(payload.FilePath) != "" {
				continue
			}
			sec := strings.TrimSpace(payload.Section)
			if sec == "" {
				viewedFullBody = true
				continue
			}
			key := strings.ToLower(sec)
			if !seenSections[key] {
				seenSections[key] = true
				orderedSections = append(orderedSections, sec)
			}
		}
	}
	if strings.TrimSpace(threadID) != "" {
		if taskEvents, err := store.ListTaskEventsByType(ctx, tenantID, personID, threadID, "skill.viewed", 100); err == nil {
			collectViewed(taskEvents, true)
		}
	}
	for idx := len(runChain) - 1; idx >= 0; idx-- {
		events, err := store.ListRunEvents(ctx, tenantID, personID, threadID, runChain[idx], 100)
		if err != nil {
			continue
		}
		collectViewed(events, false)
	}
	if viewedFullBody {
		body := strings.TrimSpace(kernel.SkillInstructionBody(version.ContentBody))
		if len(body) <= maxSkillViewPageBytes {
			return body
		}
	}
	var blocks []string
	totalBytes := 0
	for _, sec := range orderedSections {
		page, ok := kernel.SkillSectionPage(version.ContentBody, sec)
		page = strings.TrimSpace(page)
		if !ok || page == "" {
			continue
		}
		sep := 0
		if len(blocks) > 0 {
			sep = 2
		}
		if totalBytes+sep+len(page) > maxSkillViewPageBytes {
			break
		}
		blocks = append(blocks, page)
		totalBytes += sep + len(page)
	}
	return strings.Join(blocks, "\n\n")
}

func writeResumeList(sb *strings.Builder, label string, values []string) {
	if len(values) == 0 {
		return
	}
	sb.WriteString(label + ":\n")
	for _, value := range values {
		sb.WriteString("- " + value + "\n")
	}
}

func workSelectionResult(status, action, runID, message string) string {
	encoded, _ := json.Marshal(map[string]interface{}{
		"status": status, "action": action, "run_id": runID,
		"message": message,
	})
	return string(encoded)
}

func mustToolJSON(value interface{}) json.RawMessage {
	encoded, _ := json.Marshal(value)
	return encoded
}

// runIsResumable reports whether run can still be resumed, with the unresolved
// runs of the same work. work_inspect asks the same question, so its notice
// never proposes a resume that work_select refuses.
func runIsResumable(ctx context.Context, store *control.Store, tenantID, personID string, run *control.Run) (bool, []control.Run, error) {
	candidates, err := store.ListUnresolvedRuns(ctx, tenantID, personID, run.TaskID, 20)
	if err != nil {
		return false, nil, err
	}
	for _, candidate := range candidates {
		if candidate.ID == run.ID {
			return true, candidates, nil
		}
	}
	return false, candidates, nil
}

// notResumableRun refuses to resume a run that has nothing left to resume and
// says what to do instead, so the model neither retries the resume nor reports
// the refusal to the person as a failure: work that builds on a finished run
// continues in the current one.
func notResumableRun(target *control.Run, candidates []control.Run) error {
	status := strings.TrimSpace(target.Status)
	if status == "" {
		status = "settled"
	}
	message := fmt.Sprintf("Run %s is %s; it has nothing left to resume.", target.ID, status)
	hint := "Do not retry resume for this run. Do the requested work directly in the current run; for that run's outcome or files, use work_inspect (do not call work_select with action observe when executing new work in the current run)."
	for _, candidate := range candidates {
		if candidate.ID != target.ID {
			message = fmt.Sprintf("Run %s is %s; the resumable run of the same work is %s.", target.ID, status, candidate.ID)
			hint = "Resume " + candidate.ID + " instead if the request continues that work; otherwise do the requested work in the current run."
			break
		}
	}
	return newStableToolRecoveryError(errors.New(message), "work_run_not_resumable", "invalid_input", message, hint,
		"preparation", "different_strategy", "not_dispatched", false, "continue_in_current_run", "work_inspect")
}

func workKeyMismatchError(target *control.Run, sourceKey, targetKey string) error {
	message := fmt.Sprintf("Run %s belongs to %s, which conflicts with the current request's work key %s; cross-ticket resume is not allowed.", target.ID, targetKey, sourceKey)
	hint := fmt.Sprintf("Do not resume run %s. Execute the requested work for %s directly in the current run (use update_plan and normal execution tools in the current run).", target.ID, sourceKey)
	return newStableToolRecoveryError(errors.New(message), "work_key_mismatch", "invalid_input", message, hint,
		"preparation", "different_strategy", "not_dispatched", false, "continue_in_current_run", "update_plan")
}
