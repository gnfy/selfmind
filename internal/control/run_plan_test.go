package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"selfmind/internal/verification"
	"strings"
	"testing"
)

func TestUnreviewedCancellationPreservesNecessaryWork(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{{Step: "Inspect live state", Status: "in_progress", SuccessCriteria: "live observation"}, {Step: "Inspect local records", Status: "pending"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SyncRunPlan(ctx, identity.TenantID, run.ID, "live access blocked; only local records read", []RunPlanStepInput{{StepID: first.Plan.Steps[0].StepID, Status: "cancelled"}, {StepID: first.Plan.Steps[1].StepID, Status: "completed"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = store.ValidateRunCompletion(ctx, identity.TenantID, run.ID); err == nil {
		t.Fatal("unreviewed cancellation erased an unfinished obligation")
	}
	snapshot, err := store.RunRecoveryState(ctx, identity.TenantID, run.ID)
	if err != nil || len(snapshot.UnresolvedStepIDs) != 1 || snapshot.UnresolvedStepIDs[0] != first.Plan.Steps[0].StepID {
		t.Fatalf("unfinished work is not resumable: %+v err=%v", snapshot, err)
	}
}

func interruptForAutomaticRecoveryTest(t *testing.T, store *Store, identity *IdentityContext, task *Task, run *Run) {
	t.Helper()
	ctx := context.Background()
	if err := store.FinishRun(ctx, identity.TenantID, run.ID, "interrupted"); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"outcome": map[string]interface{}{
			"completion_reason": "provider_or_transport_error", "resumable": true,
		},
	})
	if _, err := store.AppendEvent(ctx, Event{TaskID: task.ID, RunID: run.ID, Type: "run.interrupted", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticRunRecoveryDecisionSeparatesSafeUnknownAndKnownEffects(t *testing.T) {
	t.Run("safe pre-effect continuation", func(t *testing.T) {
		store, identity, task, run := newRecoveryFixture(t)
		interruptForAutomaticRecoveryTest(t, store, identity, task, run)
		decision, err := store.AutomaticRunRecoveryDecisionForRun(context.Background(), identity.TenantID, run.ID)
		if err != nil || !decision.Eligible || decision.Mode != RunRecoveryModeContinue {
			t.Fatalf("decision=%+v err=%v", decision, err)
		}
	})

	t.Run("unknown effect is verification only", func(t *testing.T) {
		store, identity, task, run := newRecoveryFixture(t)
		if err := store.RecordToolDispatch(context.Background(), identity.TenantID, ToolLedgerEntry{
			RunID: run.ID, ToolCallID: "call-unknown", ToolName: "terminal", ArgsHash: "hash",
			RetryClass: "side_effect", EffectID: "effect-unknown", Strategy: "mutate",
		}); err != nil {
			t.Fatal(err)
		}
		interruptForAutomaticRecoveryTest(t, store, identity, task, run)
		decision, err := store.AutomaticRunRecoveryDecisionForRun(context.Background(), identity.TenantID, run.ID)
		if err != nil || !decision.Eligible || decision.Mode != RunRecoveryModeVerifyOnly || len(decision.UncertainEffects) != 1 {
			t.Fatalf("decision=%+v err=%v", decision, err)
		}
	})

	t.Run("known mutation requires user resume", func(t *testing.T) {
		store, identity, task, run := newRecoveryFixture(t)
		if err := store.RecordToolDispatch(context.Background(), identity.TenantID, ToolLedgerEntry{
			RunID: run.ID, ToolCallID: "call-known", ToolName: "terminal", ArgsHash: "hash",
			RetryClass: "side_effect", EffectID: "effect-known", Strategy: "mutate",
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordToolOutcome(context.Background(), identity.TenantID, run.ID, "call-known", true); err != nil {
			t.Fatal(err)
		}
		interruptForAutomaticRecoveryTest(t, store, identity, task, run)
		decision, err := store.AutomaticRunRecoveryDecisionForRun(context.Background(), identity.TenantID, run.ID)
		if err != nil || decision.Eligible || decision.Reason != "known_effect_requires_user_resume" {
			t.Fatalf("decision=%+v err=%v", decision, err)
		}
	})
}

func TestAutomaticRunRecoveryDecisionDoesNotStealSpecialistOrHistoricalRuns(t *testing.T) {
	store, identity, task, run := newRecoveryFixture(t)
	if _, err := store.CreateApprovalRequest(context.Background(), ApprovalRequest{
		TenantID: identity.TenantID, PersonID: identity.PersonID, TaskID: task.ID, RunID: run.ID, ActionType: "tool_call",
	}); err != nil {
		t.Fatal(err)
	}
	interruptForAutomaticRecoveryTest(t, store, identity, task, run)
	decision, err := store.AutomaticRunRecoveryDecisionForRun(context.Background(), identity.TenantID, run.ID)
	if err != nil || decision.Eligible || decision.Reason != "approval_recovery_owns_run" {
		t.Fatalf("specialist decision=%+v err=%v", decision, err)
	}

	store2, identity2, task2, run2 := newRecoveryFixture(t)
	if _, err := store2.db.Exec(`UPDATE runs SET recovery_contract_version=0 WHERE id=?`, run2.ID); err != nil {
		t.Fatal(err)
	}
	interruptForAutomaticRecoveryTest(t, store2, identity2, task2, run2)
	decision, err = store2.AutomaticRunRecoveryDecisionForRun(context.Background(), identity2.TenantID, run2.ID)
	if err != nil || decision.Eligible || decision.Reason != "historical_recovery_contract" {
		t.Fatalf("historical decision=%+v err=%v", decision, err)
	}
}

func TestRunPlanIssuesStableStepIDsAndVersionsCompleteSnapshots(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	if run.RecoveryContractVersion != CurrentRunRecoveryContractVersion {
		t.Fatalf("new run recovery contract=%d, want %d", run.RecoveryContractVersion, CurrentRunRecoveryContractVersion)
	}

	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "start", []RunPlanStepInput{
		{Step: "Inspect state", Status: "completed", SuccessCriteria: "inputs recorded"},
		{Step: "Apply change", Status: "in_progress"},
		{Step: "Verify behavior", Status: "pending"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Changed || first.Plan.Version != 1 || len(first.Plan.Steps) != 3 {
		t.Fatalf("first projection=%+v", first)
	}
	for _, step := range first.Plan.Steps {
		if step.StepID == "" {
			t.Fatalf("server did not issue a step id: %+v", step)
		}
	}
	ids := map[string]string{}
	for _, step := range first.Plan.Steps {
		ids[step.Step] = step.StepID
	}

	second, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "reorder", []RunPlanStepInput{
		{StepID: ids["Inspect state"], Step: "Inspect state", Status: "completed", SuccessCriteria: "inputs recorded", WorkUnitID: first.Plan.Steps[0].WorkUnitID, WorkUnit: true},
		{StepID: ids["Verify behavior"], Step: "Verify behavior", Status: "in_progress"},
		{StepID: ids["Apply change"], Step: "Apply change", Status: "completed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !second.Changed || second.Plan.Version != 2 {
		t.Fatalf("second projection=%+v", second)
	}
	if second.Plan.Steps[1].StepID != ids["Verify behavior"] || second.Plan.Steps[2].StepID != ids["Apply change"] {
		t.Fatalf("reorder retargeted stable step ids: %+v", second.Plan.Steps)
	}

	// Exact wording preserves ids when a provider omits them, whatever the
	// order. Position is only a fallback for a reworded open step; see
	// TestRewordedPlanKeepsOpenStepsByPosition.
	third, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "same steps", []RunPlanStepInput{
		{Step: "Inspect state", Status: "completed", SuccessCriteria: "inputs recorded", WorkUnitID: second.Plan.Steps[0].WorkUnitID, WorkUnit: true},
		{Step: "Verify behavior", Status: "completed"},
		{Step: "Apply change", Status: "completed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if third.Plan.Steps[1].StepID != ids["Verify behavior"] || third.Plan.Steps[2].StepID != ids["Apply change"] {
		t.Fatalf("semantic compatibility changed ids: %+v", third.Plan.Steps)
	}
	var versions int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_plan_versions WHERE run_id=?`, run.ID).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 3 {
		t.Fatalf("plan versions=%d, want complete history of 3", versions)
	}
}

func TestRunPlanEvidenceRevisionUsesCurrentBoundSuccessfulChecks(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{Step: "Check the result", Status: "in_progress", SuccessCriteria: "result is correct", VerificationRequired: true},
		{Step: "Check the independent report", Status: "pending", SuccessCriteria: "report is correct", VerificationRequired: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	requested := []string{first.Plan.Steps[0].StepID}
	initial, err := store.RunPlanEvidenceRevision(ctx, identity.TenantID, run.ID, requested)
	if err != nil {
		t.Fatal(err)
	}
	appendCheck := func(stepID, status string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]interface{}{"evidence": map[string]interface{}{
			"kind": "verification", "status": status, "command": map[string]interface{}{
				"binding": map[string]interface{}{"step_id": stepID},
			},
		}})
		if _, err := store.AppendEvent(ctx, Event{RunID: run.ID, Type: "evidence.recorded", Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	appendCheck(first.Plan.Steps[0].StepID, "failed")
	appendCheck("step_from_other_plan", "succeeded")
	appendCheck(first.Plan.Steps[1].StepID, "succeeded")
	unchanged, err := store.RunPlanEvidenceRevision(ctx, identity.TenantID, run.ID, requested)
	if err != nil || unchanged != initial {
		t.Fatalf("unrelated evidence changed revision: before=%q after=%q err=%v", initial, unchanged, err)
	}
	appendCheck(first.Plan.Steps[0].StepID, "succeeded")
	changed, err := store.RunPlanEvidenceRevision(ctx, identity.TenantID, run.ID, requested)
	if err != nil || changed == initial {
		t.Fatalf("bound successful check did not change revision: before=%q after=%q err=%v", initial, changed, err)
	}
}

func TestRunPlanReportsEveryMissingRequiredCheckInRejectedSnapshot(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{Step: "Check build", Status: "in_progress", SuccessCriteria: "build succeeded", VerificationRequired: true, WorkUnit: true},
		{Step: "Check deployment", Status: "pending", SuccessCriteria: "deployment healthy", VerificationRequired: true, WorkUnit: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{StepID: first.Plan.Steps[0].StepID, Step: "Check build", Status: "completed", WorkUnit: true},
		{StepID: first.Plan.Steps[1].StepID, Step: "Check deployment", Status: "completed", WorkUnit: true},
	})
	if err == nil || !strings.Contains(err.Error(), "2 plan step(s)") || !strings.Contains(err.Error(), "Check build") || !strings.Contains(err.Error(), "Check deployment") {
		t.Fatalf("missing checks were not reported together: %v", err)
	}
	latest, err := store.LatestRunPlan(ctx, identity.TenantID, run.ID)
	if err != nil || latest.Version != first.Plan.Version {
		t.Fatalf("rejected snapshot changed the plan: %+v err=%v", latest, err)
	}
}

func TestFirstRunPlanIgnoresUntrustedClientStepIDs(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)

	projection, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "start", []RunPlanStepInput{
		{StepID: "read-docs", Step: "Read repository instructions", Status: "completed"},
		{StepID: "start-builds", Step: "Start the builds", Status: "in_progress"},
	})
	if err != nil {
		t.Fatalf("first plan must normalize model-authored ids instead of rejecting the snapshot: %v", err)
	}
	if len(projection.Plan.Steps) != 2 {
		t.Fatalf("first plan steps=%d, want 2", len(projection.Plan.Steps))
	}
	for _, step := range projection.Plan.Steps {
		if !strings.HasPrefix(step.StepID, "step_") {
			t.Fatalf("first plan retained untrusted client step id %q", step.StepID)
		}
	}
}

func TestRunPlanExactStepIDInheritsRuntimeOwnedText(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "start", []RunPlanStepInput{
		{Step: "Inspect the exact artifact", Status: "in_progress", SuccessCriteria: "artifact is understood"},
	})
	if err != nil {
		t.Fatal(err)
	}
	stepID := first.Plan.Steps[0].StepID
	next, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "complete", []RunPlanStepInput{
		{StepID: stepID, Status: "completed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := next.Plan.Steps[0]; got.Step != "Inspect the exact artifact" || got.SuccessCriteria != "artifact is understood" {
		t.Fatalf("exact-id update lost runtime-owned fields: %+v", got)
	}
	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "new", []RunPlanStepInput{{Status: "pending"}}); err == nil || !strings.Contains(err.Error(), "step is required") {
		t.Fatalf("new step without text was accepted: %v", err)
	}
}

func TestRunPlanRejectsForeignStepID(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{{Step: "Inspect", Status: "in_progress"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{{StepID: "step_foreign", Step: "Replace a different step", Status: "completed"}})
	var stale *StalePlanStepReferenceError
	if !errors.As(err, &stale) || len(stale.CurrentPlanStepIDs()) != 1 || stale.CurrentPlanStepIDs()[0] != first.Plan.Steps[0].StepID {
		t.Fatalf("foreign step id error=%T %+v", err, err)
	}
}

// A model that lost track of an id needs to know which legal id is which step:
// opaque ids alone leave it guessing, and a guess is another failed call.
func TestRunPlanStaleStepErrorMapsLegalIdsToSteps(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	input := make([]RunPlanStepInput, 0, 14)
	for i := 0; i < 14; i++ {
		status := "pending"
		switch i {
		case 0:
			status = "completed"
		case 1:
			status = "in_progress"
		}
		title := fmt.Sprintf("Step %02d of the plan", i)
		if i == 1 {
			title = "Edit the parser\n  and keep   the tests green " + strings.Repeat("long ", 30)
		}
		input = append(input, RunPlanStepInput{Step: title, Status: status})
	}
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", input)
	if err != nil {
		t.Fatal(err)
	}
	// An invented id can be arbitrarily long; the receipt echoes at most 64 runes of it.
	madeUp := "step_" + strings.Repeat("x", 100)
	_, err = store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{StepID: first.Plan.Steps[0].StepID, Status: "completed"},
		{StepID: madeUp, Status: "in_progress"},
	})
	var stale *StalePlanStepReferenceError
	if !errors.As(err, &stale) {
		t.Fatalf("foreign step id error=%T %v", err, err)
	}
	if index, supplied := stale.StalePlanEntry(); index != 1 || supplied != madeUp[:64]+"…" {
		t.Fatalf("stale entry = %d %q, want plan[1] and the id cut at 64 characters", index, supplied)
	}
	if len(stale.CurrentPlanStepIDs()) != 14 {
		t.Fatalf("legal ids must stay complete: %v", stale.CurrentPlanStepIDs())
	}
	listing := stale.CurrentPlanStepListing()
	for i := 0; i < 12; i++ {
		if !strings.Contains(listing, first.Plan.Steps[i].StepID+" ["+first.Plan.Steps[i].Status+"]") {
			t.Fatalf("step %d missing from the listing:\n%s", i, listing)
		}
	}
	if strings.Contains(listing, first.Plan.Steps[12].StepID) || !strings.HasSuffix(listing, "… and 2 more") {
		t.Fatalf("listing is not bounded to 12 steps with a remainder:\n%s", listing)
	}
	collapsed := strings.Join(strings.Fields(input[1].Step), " ")
	bounded := string([]rune(collapsed)[:60]) + "…"
	if strings.Contains(listing, "\\n") || strings.Contains(listing, "  ") || !strings.Contains(listing, `"`+bounded+`"`) {
		t.Fatalf("a long multi-line title must be one bounded line %q:\n%s", bounded, listing)
	}
	// A Run with no durable plan has nothing to list; ids are not invented.
	if empty := (&StalePlanStepReferenceError{StepID: "x"}); empty.CurrentPlanStepListing() != "" {
		t.Fatalf("empty listing = %q", empty.CurrentPlanStepListing())
	}
}

// An entry with no text is refused as a typed error that knows whether the Run
// had a plan: in a first plan no id exists and the ids sent are ignored, so an
// id alone has nothing to keep; later, an id the Run issued keeps its text and
// an invented one is the stale-id refusal, not this one.
func TestRunPlanTextlessEntryIsATypedRefusalThatKnowsWhetherThereWasAPlan(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)

	_, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{Step: "Inspect", Status: "in_progress"},
		{StepID: "s2", Status: "pending"},
	})
	var textRequired *PlanStepTextRequiredError
	if !errors.As(err, &textRequired) {
		t.Fatalf("an id with no text in a first plan = %T %v", err, err)
	}
	if index, firstPlan := textRequired.PlanStepTextRequired(); index != 1 || !firstPlan {
		t.Fatalf("first-plan refusal = entry %d firstPlan %v", index, firstPlan)
	}
	if !strings.Contains(err.Error(), "plan[1].step is required for a new or unmatched step") {
		t.Fatalf("the refusal text changed: %v", err)
	}

	// The refused attempt stored nothing: the next plan is still the first one.
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{Step: "Inspect", Status: "in_progress"}, {Step: "Edit", Status: "pending"},
	})
	if err != nil || first.Plan.Version != 1 {
		t.Fatalf("first plan after a refusal: version %d err %v", first.Plan.Version, err)
	}

	// With a plan, an entry that has neither id nor text is a new step without text.
	_, err = store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{StepID: first.Plan.Steps[0].StepID, Status: "completed"}, {Status: "pending"},
	})
	if !errors.As(err, &textRequired) {
		t.Fatalf("an entry with no id and no text under a plan = %T %v", err, err)
	}
	if index, firstPlan := textRequired.PlanStepTextRequired(); index != 1 || firstPlan {
		t.Fatalf("later refusal = entry %d firstPlan %v", index, firstPlan)
	}

	// An id the Run issued keeps its text; an invented one is the stale-id refusal.
	if _, err = store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{StepID: first.Plan.Steps[0].StepID, Status: "completed"}, {StepID: first.Plan.Steps[1].StepID, Status: "in_progress"},
	}); err != nil {
		t.Fatalf("issued ids must keep their text: %v", err)
	}
	var stale *StalePlanStepReferenceError
	if _, err = store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{StepID: first.Plan.Steps[0].StepID, Status: "completed"}, {StepID: "s9", Status: "pending"},
	}); !errors.As(err, &stale) {
		t.Fatalf("an invented id under a plan = %T %v", err, err)
	}
}

func TestRunPlanRecoversStaleAliasOnlyFromUniqueExactStep(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{Step: "Inspect", Status: "in_progress"},
		{Step: "Apply", Status: "pending"},
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{
		{StepID: "step_1", Step: "Inspect", Status: "completed"},
		{StepID: "step_2", Step: "Apply", Status: "in_progress"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Plan.Steps[0].StepID != first.Plan.Steps[0].StepID || updated.Plan.Steps[1].StepID != first.Plan.Steps[1].StepID {
		t.Fatalf("stale aliases changed runtime step identity: before=%+v after=%+v", first.Plan.Steps, updated.Plan.Steps)
	}
}

func TestRunCompletionUsesDurablePlanAndEffectState(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	projection, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{{Step: "Apply", Status: "in_progress"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateRunCompletion(ctx, identity.TenantID, run.ID); err == nil {
		t.Fatal("unresolved durable plan must reject completion")
	}
	_, err = store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{{
		StepID: projection.Plan.Steps[0].StepID, Step: "Apply", Status: "completed",
		WorkUnit: true, WorkUnitID: projection.Plan.Steps[0].WorkUnitID,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordToolDispatch(ctx, identity.TenantID, ToolLedgerEntry{
		RunID: run.ID, ToolCallID: "call-crash", ToolName: "terminal", ArgsHash: "hash",
		RetryClass: "side_effect", EffectID: "effect-crash", PlanVersion: 2,
		PlanStepID: projection.Plan.Steps[0].StepID, Strategy: "mutate", EffectClass: "side_effect",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateRunCompletion(ctx, identity.TenantID, run.ID); err == nil {
		t.Fatal("uncertain side effect must reject completion")
	}
	if err := store.RecordToolOutcomeWithRef(ctx, identity.TenantID, run.ID, "call-crash", true, "result-evidence"); err != nil {
		t.Fatal(err)
	}
	var resultRef, verification string
	if err := store.db.QueryRowContext(ctx, `SELECT result_ref, verification_state FROM tool_ledger WHERE run_id=? AND tool_call_id='call-crash'`, run.ID).Scan(&resultRef, &verification); err != nil {
		t.Fatal(err)
	}
	if resultRef != "result-evidence" || verification != "recorded" {
		t.Fatalf("durable tool outcome ref=%q verification=%q", resultRef, verification)
	}
	if err := store.ValidateRunCompletion(ctx, identity.TenantID, run.ID); err != nil {
		t.Fatalf("resolved durable plan/effect rejected completion: %v", err)
	}
}

func TestRunCompletionRequiresDeclaredVerificationEvidence(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	projection, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{{
		Step: "Verify change", Status: "in_progress", SuccessCriteria: "the change behaves as requested", VerificationRequired: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateRunCompletion(ctx, identity.TenantID, run.ID); err == nil {
		t.Fatal("required verification without evidence must reject completion")
	}
	step := RunPlanStepInput{StepID: projection.Plan.Steps[0].StepID, Step: "Verify change", Status: "completed", VerificationRequired: true}
	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{step}); err == nil {
		t.Fatal("a required check must run before the work-unit evidence window closes")
	}
	plan, err := store.LatestRunPlan(ctx, identity.TenantID, run.ID)
	if err != nil || plan.Steps[0].Status != "in_progress" || plan.Version != projection.Plan.Version {
		t.Fatalf("rejected completion changed the plan: %+v err=%v", plan, err)
	}
	evidence, _ := json.Marshal(map[string]interface{}{"evidence": map[string]interface{}{
		"tool_call_id": "check-pass", "kind": "verification", "status": "succeeded", "started_at_unix_nano": 10, "finished_at_unix_nano": 11,
		"command": map[string]interface{}{"command": "check", "kind": "test", "cwd": "/workspace", "binding": map[string]interface{}{
			"version": 3, "step_id": projection.Plan.Steps[0].StepID, "criterion": "the change behaves as requested", "target": projection.Plan.Steps[0].StepID,
		}},
	}})
	if _, err := store.AppendEvent(ctx, Event{RunID: run.ID, Type: "evidence.recorded", Payload: evidence}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "", []RunPlanStepInput{step}); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateRunCompletion(ctx, identity.TenantID, run.ID); err != nil {
		t.Fatalf("declared verification evidence rejected completion: %v", err)
	}
}

func TestFirstPlanKeepsPrematureVerifiedCompletionOpen(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	projection, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "already worked", []RunPlanStepInput{
		{Step: "Inspect", Status: "completed"},
		{Step: "Verify output", Status: "completed", SuccessCriteria: "output matches the request", VerificationRequired: true},
		{Step: "Report", Status: "in_progress"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(projection.VerificationDeferred) != 1 || projection.Plan.Steps[1].Status != "pending" || projection.Plan.Steps[2].Status != "in_progress" {
		t.Fatalf("first snapshot lost its verification obligation or reordered independent progress: %+v", projection)
	}
	if store.ValidateRunCompletion(ctx, identity.TenantID, run.ID) == nil {
		t.Fatal("normalization erased a necessary verification")
	}
	binding, err := store.ResolveVerificationBinding(ctx, identity.TenantID, run.ID, verification.Binding{StepID: projection.Plan.Steps[1].StepID, Criterion: "output is exact", Target: "output.txt"}, "/workspace")
	if err != nil || binding == nil || binding.StepID != projection.Plan.Steps[1].StepID {
		t.Fatalf("verification was not bound to normalized step: binding=%+v err=%v", binding, err)
	}
}

func TestRunPlanRequiresCriterionForVerificationObligation(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "missing criterion", []RunPlanStepInput{{
		Step: "Verify output", Status: "in_progress", VerificationRequired: true,
	}}); err == nil || !strings.Contains(err.Error(), "success_criteria") {
		t.Fatalf("empty verification obligation was accepted: %v", err)
	}
}

func TestRunPlanProgressPreservesAcceptance(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "start", []RunPlanStepInput{{Step: "Export records", Status: "in_progress", SuccessCriteria: "Every input row is present in report.csv", VerificationRequired: true}})
	if err != nil {
		t.Fatal(err)
	}
	next, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "still working", []RunPlanStepInput{{StepID: first.Plan.Steps[0].StepID, Step: "Export records", Status: "in_progress"}})
	if err != nil {
		t.Fatal(err)
	}
	if next.Plan.Steps[0].SuccessCriteria != first.Plan.Steps[0].SuccessCriteria || !next.Plan.Steps[0].VerificationRequired {
		t.Fatalf("progress erased acceptance: %+v", next.Plan.Steps[0])
	}
}

func TestSecondWorkUnitStartedCursorBoundsWindowFromFirstWorkUnitFailure(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "start", []RunPlanStepInput{
		{Step: "Phase 1", Status: "in_progress", WorkUnit: true},
		{Step: "Phase 2", Status: "pending", SuccessCriteria: "Phase 2 verified", VerificationRequired: true, WorkUnit: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	s1, s2 := first.Plan.Steps[0].StepID, first.Plan.Steps[1].StepID
	u1, u2 := first.Plan.Steps[0].WorkUnitID, first.Plan.Steps[1].WorkUnitID

	fail1, _ := json.Marshal(map[string]interface{}{"evidence": map[string]interface{}{
		"tool_call_id": "unit1-planless-fail", "kind": "verification", "status": "failed", "started_at_unix_nano": 10, "finished_at_unix_nano": 11,
		"command": map[string]interface{}{"command": "check1", "kind": "test", "cwd": "/workspace", "binding": map[string]interface{}{
			"version": 1, "criterion": "Phase 1 check", "target": "doc1.md",
		}},
	}})
	if _, err := store.AppendEvent(ctx, Event{RunID: run.ID, Type: "evidence.recorded", Payload: fail1}); err != nil {
		t.Fatal(err)
	}
	pass1, _ := json.Marshal(map[string]interface{}{"evidence": map[string]interface{}{
		"tool_call_id": "unit1-planless-pass", "kind": "verification", "status": "succeeded", "started_at_unix_nano": 20, "finished_at_unix_nano": 21,
		"command": map[string]interface{}{"command": "check1-fixed", "kind": "test", "cwd": "/workspace", "binding": map[string]interface{}{
			"version": 1, "criterion": "Phase 1 check", "target": "doc1.md",
		}},
	}})
	if _, err := store.AppendEvent(ctx, Event{RunID: run.ID, Type: "evidence.recorded", Payload: pass1}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "unit 1 done, unit 2 active", []RunPlanStepInput{
		{StepID: s1, Step: "Phase 1", Status: "completed", WorkUnitID: u1, WorkUnit: true},
		{StepID: s2, Step: "Phase 2", Status: "in_progress", SuccessCriteria: "Phase 2 verified", VerificationRequired: true, WorkUnitID: u2, WorkUnit: true},
	}); err != nil {
		t.Fatal(err)
	}

	pass2, _ := json.Marshal(map[string]interface{}{"evidence": map[string]interface{}{
		"tool_call_id": "unit2-step-pass", "kind": "verification", "status": "succeeded", "started_at_unix_nano": 30, "finished_at_unix_nano": 31,
		"command": map[string]interface{}{"command": "check2", "kind": "test", "cwd": "/workspace", "binding": map[string]interface{}{
			"version": 3, "step_id": s2, "criterion": "Phase 2 verified", "target": s2,
		}},
	}})
	if _, err := store.AppendEvent(ctx, Event{RunID: run.ID, Type: "evidence.recorded", Payload: pass2}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "all done", []RunPlanStepInput{
		{StepID: s1, Step: "Phase 1", Status: "completed", WorkUnitID: u1, WorkUnit: true},
		{StepID: s2, Step: "Phase 2", Status: "completed", SuccessCriteria: "Phase 2 verified", VerificationRequired: true, WorkUnitID: u2, WorkUnit: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateRunCompletion(ctx, identity.TenantID, run.ID); err != nil {
		t.Fatalf("ValidateRunCompletion failed: %v", err)
	}
}

func TestSecondWorkUnitIncludesPendingStepBoundVerification(t *testing.T) {
	ctx := context.Background()
	store, identity, _, run := newRecoveryFixture(t)
	first, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "start", []RunPlanStepInput{
		{Step: "Phase 1", Status: "in_progress", WorkUnit: true},
		{Step: "Phase 2", Status: "pending", SuccessCriteria: "Phase 2 verified", VerificationRequired: true, WorkUnit: true},
		{Step: "Phase 2 follow-up", Status: "pending", SuccessCriteria: "Phase 2 follow-up verified", VerificationRequired: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	s1, s2, s3 := first.Plan.Steps[0].StepID, first.Plan.Steps[1].StepID, first.Plan.Steps[2].StepID
	u1, u2 := first.Plan.Steps[0].WorkUnitID, first.Plan.Steps[1].WorkUnitID

	// Verify s2 while u2 is still pending, before update_plan transitions u1 -> completed and u2 -> in_progress.
	pass2, _ := json.Marshal(map[string]interface{}{"evidence": map[string]interface{}{
		"tool_call_id": "unit2-pending-step-pass", "kind": "verification", "status": "succeeded", "started_at_unix_nano": 20, "finished_at_unix_nano": 21,
		"command": map[string]interface{}{"command": "check2", "kind": "test", "cwd": "/workspace", "binding": map[string]interface{}{
			"version": 3, "step_id": s2, "criterion": "Phase 2 verified", "target": s2,
		}},
	}})
	if _, err := store.AppendEvent(ctx, Event{RunID: run.ID, Type: "evidence.recorded", Payload: pass2}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "unit 1 done, unit 2 active", []RunPlanStepInput{
		{StepID: s1, Step: "Phase 1", Status: "completed", WorkUnitID: u1, WorkUnit: true},
		{StepID: s2, Step: "Phase 2", Status: "completed", SuccessCriteria: "Phase 2 verified", VerificationRequired: true, WorkUnitID: u2, WorkUnit: true},
		{StepID: s3, Step: "Phase 2 follow-up", Status: "in_progress", SuccessCriteria: "Phase 2 follow-up verified", VerificationRequired: true},
	}); err != nil {
		t.Fatal(err)
	}

	pass3, _ := json.Marshal(map[string]interface{}{"evidence": map[string]interface{}{
		"tool_call_id": "unit2-followup-step-pass", "kind": "verification", "status": "succeeded", "started_at_unix_nano": 30, "finished_at_unix_nano": 31,
		"command": map[string]interface{}{"command": "check3", "kind": "test", "cwd": "/workspace", "binding": map[string]interface{}{
			"version": 3, "step_id": s3, "criterion": "Phase 2 follow-up verified", "target": s3,
		}},
	}})
	if _, err := store.AppendEvent(ctx, Event{RunID: run.ID, Type: "evidence.recorded", Payload: pass3}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.SyncRunPlan(ctx, identity.TenantID, run.ID, "all done", []RunPlanStepInput{
		{StepID: s1, Step: "Phase 1", Status: "completed", WorkUnitID: u1, WorkUnit: true},
		{StepID: s2, Step: "Phase 2", Status: "completed", SuccessCriteria: "Phase 2 verified", VerificationRequired: true, WorkUnitID: u2, WorkUnit: true},
		{StepID: s3, Step: "Phase 2 follow-up", Status: "completed", SuccessCriteria: "Phase 2 follow-up verified", VerificationRequired: true},
	}); err != nil {
		t.Fatalf("expected pending-step check to remain in unit 2 window, got: %v", err)
	}
	if err := store.ValidateRunCompletion(ctx, identity.TenantID, run.ID); err != nil {
		t.Fatalf("ValidateRunCompletion failed: %v", err)
	}
}
