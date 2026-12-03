package control

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"selfmind/internal/verification"
)

const RunRecoveryContractVersion = 1

// Historical Runs retain their declared recovery authority.
const assessedPlanCancellationContractVersion = 2
const scopeEvidencePlanContractVersion = 3
const independentPlanProgressContractVersion = 4
const CurrentRunRecoveryContractVersion = independentPlanProgressContractVersion

// completionPreconditionError distinguishes a correctable verdict from a
// storage failure. No completion state was committed when this is returned.
type completionPreconditionError struct{ message string }

func (e *completionPreconditionError) Error() string              { return e.message }
func (*completionPreconditionError) CompletionPrecondition() bool { return true }

// planPatchInputError is a Plan change the model corrects by resubmitting
// different fields. No new observation or state change can make it valid.
type planPatchInputError struct{ message string }

func (e *planPatchInputError) Error() string      { return e.message }
func (*planPatchInputError) PlanPatchInput() bool { return true }

// priorReuseClaimProblem names the one field change that makes a reuse claim
// well-formed, so a single correction suffices. Whether the source observation
// still holds is judged separately, against stored evidence.
func priorReuseClaimProblem(step RunPlanStep) string {
	switch {
	case !step.VerificationRequired:
		return "the step does not require verification; omit reuse_prior_verification and reuse_reason"
	case step.Status != "completed":
		return fmt.Sprintf("the step is %q; reuse applies only when marking it completed", step.Status)
	case strings.TrimSpace(step.ReuseReason) == "":
		return "reuse_reason is required"
	}
	return ""
}

type RunPlanStepInput struct {
	CancellationDisposition string `json:"cancellation_disposition,omitempty"`
	CancellationReason      string `json:"cancellation_reason,omitempty"`
	UserTakeoverQuote       string `json:"user_takeover_quote,omitempty"`
	ReplacementStepID       string `json:"replacement_step_id,omitempty"`
	ScopeChangeQuote        string `json:"scope_change_quote,omitempty"`

	StepID                 string `json:"step_id,omitempty"`
	Step                   string `json:"step"`
	Status                 string `json:"status"`
	SuccessCriteria        string `json:"success_criteria,omitempty"`
	VerificationRequired   bool   `json:"verification_required,omitempty"`
	ReusePriorVerification bool   `json:"reuse_prior_verification,omitempty"`
	ReuseReason            string `json:"reuse_reason,omitempty"`
	RelatedTaskID          string `json:"related_task_id,omitempty"`
	WorkUnitID             string `json:"work_unit_id,omitempty"`
	WorkUnit               bool   `json:"work_unit,omitempty"`

	implicitPriorReuse bool
}

type RunPlanStep struct {
	RunPlanStepInput
	// Projection-only explanation; never persisted or accepted as Plan input.
	verificationDeferralReason string
	Sequence                   int    `json:"sequence"`
	SourceStepID               string `json:"source_step_id,omitempty"`
	SourcePlanVersion          int    `json:"source_plan_version,omitempty"`
	// CancellationQuoteSource is the durable identity of the person input the
	// step's validated quote matched: steering:<mailbox id>, run_started:<run
	// id>, or run_input:<run id>. Only the runtime records it, when it
	// validates the quote, so no snapshot input can carry one; empty records
	// none.
	CancellationQuoteSource string `json:"cancellation_quote_source,omitempty"`
}

type RunPlan struct {
	RunID       string        `json:"run_id"`
	Version     int           `json:"version"`
	Explanation string        `json:"explanation,omitempty"`
	ContentHash string        `json:"content_hash"`
	Steps       []RunPlanStep `json:"steps"`
	CreatedAt   time.Time     `json:"created_at"`
}

type RunPlanProjection struct {
	Plan                 RunPlan       `json:"plan"`
	Changed              bool          `json:"changed"`
	WorkUnits            []RunWorkUnit `json:"work_units,omitempty"`
	VerificationDeferred []RunPlanStep `json:"verification_deferred,omitempty"`
	// CriteriaRestated names steps this snapshot marks completed whose
	// success_criteria differs from the bar FIRST declared for them. Restating a
	// criterion can be honest replanning, so this is a fact and not a verdict:
	// a run once moved a step's criterion from "gh api confirms the file exists
	// with the right content" to "a PR is created with the right content" while
	// the step was still pending, completed it snapshots later, and nothing
	// recorded that the bar had moved.
	CancellationDeferred []RunPlanCancellationDeferral `json:"cancellation_deferred,omitempty"`
	CriteriaRestated     []RunPlanCriteriaChange       `json:"criteria_restated,omitempty"`
}

// RunPlanCriteriaChange is one step's acceptance bar before and after.
type RunPlanCriteriaChange struct {
	StepID string `json:"step_id"`
	Step   string `json:"step"`
	From   string `json:"from"`
	To     string `json:"to"`
}

type RunRecoverySnapshot struct {
	ContractVersion    int      `json:"contract_version"`
	PlanVersion        int      `json:"plan_version,omitempty"`
	CurrentPlanStepID  string   `json:"current_plan_step_id,omitempty"`
	UnresolvedStepIDs  []string `json:"unresolved_step_ids,omitempty"`
	UncertainEffectIDs []string `json:"uncertain_effect_ids,omitempty"`
}

// RunPlanEvidenceRevision changes only for a successful check bound to a step
// this exact update asks to complete. An unrelated sibling check must not
// release the repeated-failure guard for a still-invalid plan update.
// SyncRunPlan remains the authority that validates every transition.
func (s *Store) RunPlanEvidenceRevision(ctx context.Context, tenantID, runID string, completedStepIDs []string) (string, error) {
	var planVersion int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM run_plan_versions
		WHERE tenant_id=? AND run_id=?`, normalizeTenant(tenantID), runID).Scan(&planVersion); err != nil {
		return "", err
	}
	var evidenceCursor int64
	stepIDsJSON, err := json.Marshal(completedStepIDs)
	if err != nil {
		return "", err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(e.cursor),0) FROM task_events e
		WHERE e.run_id=? AND e.type='evidence.recorded'
		  AND json_extract(e.payload_json,'$.evidence.kind')='verification'
		  AND json_extract(e.payload_json,'$.evidence.status')='succeeded'
		  AND EXISTS (SELECT 1 FROM run_plan_steps p
		    WHERE p.tenant_id=? AND p.run_id=? AND p.plan_version=?
		      AND p.step_id=json_extract(e.payload_json,'$.evidence.command.binding.step_id')
		      AND p.step_id IN (SELECT value FROM json_each(?)))`,
		runID, normalizeTenant(tenantID), runID, planVersion, string(stepIDsJSON)).Scan(&evidenceCursor); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d", planVersion, evidenceCursor), nil
}

// StalePlanStepReferenceError is returned when a model echoes an id not issued
// for the current Run. The tool layer renders the legal ids without parsing
// error prose.
type StalePlanStepReferenceError struct {
	StepID  string
	RunID   string
	Current []string
	// Index is the position of the offending entry in the submitted snapshot.
	Index int
	// Steps describes the Run's current steps in plan order, so the receipt
	// can say which legal id belongs to which step.
	Steps []StalePlanStepRef
}

// StalePlanStepRef is one current step as a stale-id receipt shows it.
type StalePlanStepRef struct{ StepID, Status, Step string }

// PlanStepTextRequiredError refuses an entry that carries no step text where the
// runtime has none stored to keep: a new step, or any step of a Run's first
// plan, where no step id exists yet and the ids a model sends are ignored.
type PlanStepTextRequiredError struct {
	// Index is the position of the offending entry in the submitted snapshot.
	Index int
	// FirstPlan reports that the Run had no plan, so no id could have kept text.
	FirstPlan bool
}

func (e *PlanStepTextRequiredError) Error() string {
	return fmt.Sprintf("plan[%d].step is required for a new or unmatched step", e.Index)
}

// PlanStepTextRequired names the entry and whether it was the Run's first plan.
func (e *PlanStepTextRequiredError) PlanStepTextRequired() (int, bool) {
	return e.Index, e.FirstPlan
}

const (
	staleStepListLimit  = 12
	staleStepTitleRunes = 60
)

type planVerificationBlock struct {
	stepID, step, criterion, state, blockers string
	// checks counts the plan-bound checks for this step in its work unit, or
	// is -1 when the evidence could not be read.
	checks int
	// A legal option, not an adoption: Main must still assess sufficiency and
	// submit the explicit judgment through the normal provenance validator.
	priorReuseAvailable bool
}

type planVerificationPreconditionError struct{ blocked []planVerificationBlock }

// Error names the next action for each blocked step from the evidence
// projection. Main can bind a missing check directly to any owned step, while
// a stale or failed check retains its obligation through an explicit replacement.
func (e *planVerificationPreconditionError) Error() string {
	var lines []string
	for i, block := range e.blocked {
		if i >= 8 {
			lines = append(lines, fmt.Sprintf("… and %d more", len(e.blocked)-i))
			break
		}
		line := fmt.Sprintf("step %q: criterion %q; ", block.step, boundedPlanErrorText(block.criterion, 240))
		switch {
		case block.checks == 0:
			line += "no check is bound to this step; next: run verify with step_id=" + block.stepID + "; no Plan transition is needed"
			if block.priorReuseAvailable {
				line += "; alternatively assess the unchanged prior observation and submit this completed step with reuse_prior_verification=true and reuse_reason; explanation alone does not adopt evidence"
			}
		case block.checks > 0:
			state := block.state
			if state == "not_run" {
				// The work-unit projection reports stale evidence as not_run.
				state = "stale"
			}
			line += fmt.Sprintf("step_id=%s; verification %s; %s; next: recheck with verify replaces=<evidence id> and a reason, which stays bound to this step",
				block.stepID, state, boundedPlanErrorText(block.blockers, 640))
			if state == "stale" {
				line += "; declare local_dependencies: [] only when the check reads no local files"
			}
			line += "; no Plan transition is needed"
		default:
			line += fmt.Sprintf("step_id=%s; verification %s; %s", block.stepID, block.state, boundedPlanErrorText(block.blockers, 640))
		}
		lines = append(lines, line)
	}
	return fmt.Sprintf("%d plan step(s) require successful verification before their work units can complete; the previous plan is unchanged. %s", len(e.blocked), strings.Join(lines, " | "))
}

func boundedPlanErrorText(value string, maxRunes int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) <= maxRunes {
		return string(runes)
	}
	return string(runes[:maxRunes]) + "…"
}

func (*planVerificationPreconditionError) PlanVerificationPrecondition() bool { return true }

func (e *StalePlanStepReferenceError) Error() string {
	return fmt.Sprintf("plan step %s does not belong to run %s", e.StepID, e.RunID)
}

func (e *StalePlanStepReferenceError) CurrentPlanStepIDs() []string {
	return append([]string(nil), e.Current...)
}

// StalePlanEntry names the offending snapshot entry and the id it carried.
func (e *StalePlanStepReferenceError) StalePlanEntry() (int, string) {
	return e.Index, boundedPlanErrorText(e.StepID, 64)
}

// CurrentPlanStepListing pairs each legal id with its status and a short
// title, bounded in count and length, so a model that lost track of an id can
// pick the right one by what the step is rather than guess among opaque ids.
func (e *StalePlanStepReferenceError) CurrentPlanStepListing() string {
	parts := make([]string, 0, len(e.Steps))
	for i, step := range e.Steps {
		if i >= staleStepListLimit {
			parts = append(parts, fmt.Sprintf("… and %d more", len(e.Steps)-i))
			break
		}
		title := boundedPlanErrorText(strings.Join(strings.Fields(step.Step), " "), staleStepTitleRunes)
		parts = append(parts, fmt.Sprintf("%s [%s] %q", step.StepID, step.Status, title))
	}
	return strings.Join(parts, "; ")
}

// SyncRunPlan owns the durable complete-snapshot contract for one Run. It
// resolves server-issued step ids, versions the plan, and updates the coarser
// work-unit attribution in the same transaction.
func (s *Store) SyncRunPlan(ctx context.Context, tenantID, runID, explanation string, input []RunPlanStepInput) (RunPlanProjection, error) {
	if s == nil || s.db == nil {
		return RunPlanProjection{}, fmt.Errorf("control store is unavailable")
	}
	if strings.TrimSpace(runID) == "" || len(input) == 0 {
		return RunPlanProjection{}, fmt.Errorf("run id and at least one plan step are required")
	}
	tenant := normalizeTenant(tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RunPlanProjection{}, err
	}
	defer tx.Rollback()
	projection, err := s.syncRunPlanTx(ctx, tx, tenant, runID, explanation, input, nil, false, false)
	if err != nil {
		return RunPlanProjection{}, err
	}
	if err := tx.Commit(); err != nil {
		return RunPlanProjection{}, err
	}
	return projection, nil
}

// syncRunPlanTx is shared by ordinary complete snapshots and exact-parent
// imports. Importing inside the continuation claim keeps the parent edge,
// child plan, and source step identities in one transaction.
func (s *Store) syncRunPlanTx(ctx context.Context, tx *sql.Tx, tenant, runID, explanation string, input []RunPlanStepInput, inherited *RunPlan, replace, carry bool) (RunPlanProjection, error) {
	var contractVersion int
	if err := tx.QueryRowContext(ctx, `SELECT recovery_contract_version FROM runs WHERE tenant_id=? AND id=?`, tenant, runID).Scan(&contractVersion); err != nil {
		return RunPlanProjection{}, err
	}
	if contractVersion < RunRecoveryContractVersion {
		return RunPlanProjection{}, fmt.Errorf("run %s does not opt into recovery contract v%d", runID, RunRecoveryContractVersion)
	}

	previous, err := latestRunPlanTx(ctx, tx, tenant, runID)
	if err != nil {
		return RunPlanProjection{}, err
	}
	identityPrevious := previous
	if replace {
		identityPrevious = nil
	}
	if identityPrevious != nil {
		input, err = translateInheritedWorkUnitIDsTx(ctx, tx, tenant, runID, input, identityPrevious)
		if err != nil {
			return RunPlanProjection{}, err
		}
	}
	reservedIDs, err := runPlanStepIDsTx(ctx, tx, tenant, runID)
	if err != nil {
		return RunPlanProjection{}, err
	}
	steps, err := resolveRunPlanSteps(runID, input, identityPrevious, reservedIDs)
	if err != nil {
		return RunPlanProjection{}, err
	}
	if inherited != nil {
		if len(inherited.Steps) != len(steps) {
			return RunPlanProjection{}, fmt.Errorf("inherited plan step count changed before import")
		}
		for i := range steps {
			// A step remains the same logical obligation across an exact Run
			// continuation. Its id is scoped by run_id in durable storage, so
			// retaining it lets Main update the resumed Plan without translating
			// ids from a just-completed turn.
			steps[i].StepID = inherited.Steps[i].StepID
			steps[i].SourceStepID = inherited.Steps[i].StepID
			steps[i].SourcePlanVersion = inherited.Version
			steps[i].ReusePriorVerification = false
			steps[i].ReuseReason = ""
		}
	}
	var retained []RunPlanStep
	if contractVersion >= assessedPlanCancellationContractVersion {
		steps, retained = retainOmittedOpenSteps(steps, identityPrevious)
	}
	verificationPrevious := identityPrevious
	if verificationPrevious != nil && len(verificationPrevious.Steps) == 0 {
		verificationPrevious = nil
	}
	var verificationDeferred []RunPlanStep
	if inherited != nil && carry {
		verificationDeferred = carryInheritedVerificationTx(ctx, tx, tenant, runID, steps)
	} else {
		verificationDeferred = normalizeFirstPlanVerification(steps, verificationPrevious, inherited == nil && contractVersion >= independentPlanProgressContractVersion)
	}
	cancellationDeferred, err := assessRunPlanCancellationsTx(ctx, tx, tenant, runID, contractVersion, steps)
	if err != nil {
		return RunPlanProjection{}, err
	}
	for _, step := range retained {
		cancellationDeferred = append(cancellationDeferred, RunPlanCancellationDeferral{Step: step, Reason: CancellationDeferredOmitted})
	}
	firstReopened := -1
	for i := range steps {
		if steps[i].ReusePriorVerification {
			// A step whose check this Run has since made stands on that current
			// check; the saved plan stops claiming the older observation.
			checked, err := runStepHasCheckTx(ctx, tx, runID, steps[i].StepID)
			if err != nil {
				return RunPlanProjection{}, err
			}
			if checked {
				steps[i].ReusePriorVerification, steps[i].ReuseReason = false, ""
			}
		}
		if !steps[i].ReusePriorVerification {
			continue
		}
		if problem := priorReuseClaimProblem(steps[i]); problem != "" {
			return RunPlanProjection{}, &planPatchInputError{fmt.Sprintf("plan[%d] (%s) cannot claim reuse_prior_verification: %s", i, steps[i].StepID, problem)}
		}
		if err := validatePriorVerificationReuseTx(ctx, tx, tenant, runID, steps[i]); err != nil {
			if steps[i].ReuseReason == carriedVerificationReason || steps[i].implicitPriorReuse {
				steps[i].verificationDeferralReason = err.Error()
				steps[i].Status = "pending"
				steps[i].ReusePriorVerification, steps[i].ReuseReason = false, ""
				verificationDeferred = append(verificationDeferred, steps[i])
				if firstReopened < 0 {
					firstReopened = i
				}
				continue
			}
			return RunPlanProjection{}, fmt.Errorf("plan[%d] (%s) cannot reuse prior verification: %w", i, steps[i].StepID, err)
		}
	}
	if firstReopened >= 0 {
		hasActive := false
		for i := range steps {
			if steps[i].Status == "in_progress" {
				hasActive = true
				break
			}
		}
		if !hasActive {
			steps[firstReopened].Status = "in_progress"
		}
	}
	workInput, boundaries := projectRunPlanWorkUnits(steps)
	units, err := s.syncRunWorkUnitsTx(ctx, tx, tenant, runID, workInput, replace)
	if err != nil {
		return RunPlanProjection{}, err
	}
	stepWorkUnits := make([]string, len(steps))
	for i, start := range boundaries {
		if i >= len(units) {
			break
		}
		end := len(steps)
		if i+1 < len(boundaries) {
			end = boundaries[i+1]
		}
		for sequence := start; sequence < end; sequence++ {
			stepWorkUnits[sequence] = units[i].ID
		}
		steps[start].WorkUnit = true
		steps[start].WorkUnitID = units[i].ID
	}
	// Completing a work unit freezes its evidence window. Reject a premature
	// close transactionally so a subsequent check can still belong to that unit.
	var blockedChecks []planVerificationBlock
	for i, step := range steps {
		if step.Status != "completed" || !step.VerificationRequired {
			continue
		}
		for _, unit := range units {
			if unit.ID == stepWorkUnits[i] && unit.Status == WorkUnitCompleted {
				if block := planStepVerificationBlockTx(ctx, tx, tenant, runID, step, unit); block != nil {
					blockedChecks = append(blockedChecks, *block)
				}
			}
		}
	}
	if len(blockedChecks) > 0 {
		return RunPlanProjection{}, &planVerificationPreconditionError{blocked: blockedChecks}
	}
	// A prior check is accepted only after Main explicitly states why it still
	// satisfies the unchanged criterion and the runtime verifies its lineage.
	// Keep the work-unit projection truthful: its passed state points to the
	// inherited Run/step rather than pretending a command ran in this Run.
	for i := range units {
		unit := &units[i]
		if unit.Status != WorkUnitCompleted || unit.VerificationState == "passed" {
			continue
		}
		var refs []string
		for sequence, step := range steps {
			if stepWorkUnits[sequence] != unit.ID || !step.VerificationRequired || step.Status != "completed" {
				continue
			}
			if !step.ReusePriorVerification {
				refs = nil
				break
			}
			refs = append(refs, fmt.Sprintf("inherited:%s:%d", step.SourceStepID, step.SourcePlanVersion))
		}
		if len(refs) == 0 || (unit.VerificationState != "not_applicable" && unit.VerificationState != "not_run") {
			continue
		}
		if unit.VerificationState == "not_run" {
			// This state also represents stale current observations. Historical
			// adoption may fill an empty window, never erase a current check.
			_, _, _, checks := workUnitEvidenceProjectionTx(ctx, tx, runID, unit.StartedCursor, unit.FinishedCursor)
			if checks != 0 { // Includes unreadable evidence (-1).
				continue
			}
		}
		encoded, err := json.Marshal(refs)
		if err != nil {
			return RunPlanProjection{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE run_work_units SET verification_state='passed', verification_refs_json=?
			WHERE identity_tenant_id=? AND run_id=? AND id=?`, string(encoded), tenant, runID, unit.ID); err != nil {
			return RunPlanProjection{}, err
		}
		unit.VerificationState = "passed"
		unit.VerificationRefs = encoded
	}

	original, err := originalPlanCriteriaTx(ctx, tx, tenant, runID)
	if err != nil {
		return RunPlanProjection{}, err
	}
	restated := restatedCompletedCriteria(original, previous, steps)
	// A step's recorded quote source comes from its own previous record: the
	// imported parent step on a continuation, else this Run's previous plan.
	recorded := identityPrevious
	if inherited != nil {
		recorded = inherited
	}
	if err := keepCancellationQuoteSources(steps, recorded); err != nil {
		return RunPlanProjection{}, err
	}
	hash := hashRunPlanSteps(steps, stepWorkUnits)
	if previous != nil && previous.ContentHash == hash {
		if err := promoteThreadForRunTx(ctx, tx, tenant, runID); err != nil {
			return RunPlanProjection{}, err
		}
		return RunPlanProjection{Plan: *previous, Changed: false, WorkUnits: units, VerificationDeferred: verificationDeferred, CancellationDeferred: cancellationDeferred}, nil
	}
	version := 1
	if previous != nil {
		version = previous.Version + 1
	}
	now := time.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO run_plan_versions
		(run_id, tenant_id, version, explanation, content_hash, created_at) VALUES(?,?,?,?,?,?)`,
		runID, tenant, version, strings.TrimSpace(explanation), hash, now.Unix()); err != nil {
		return RunPlanProjection{}, err
	}
	for i, step := range steps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_plan_steps
			(run_id, tenant_id, plan_version, step_id, sequence, step_text, status, success_criteria,
			 verification_required, related_task_id, work_unit_id, work_unit_boundary, source_step_id, source_plan_version,
			 prior_verification_reused, reuse_reason, cancellation_disposition, cancellation_reason, user_takeover_quote, replacement_step_id, scope_change_quote,
			 cancellation_quote_source, created_at)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, runID, tenant, version, step.StepID, i+1,
			step.Step, step.Status, step.SuccessCriteria, boolInt(step.VerificationRequired), step.RelatedTaskID, stepWorkUnits[i],
			boolInt(isRunPlanBoundary(steps, i)), step.SourceStepID, step.SourcePlanVersion,
			boolInt(step.ReusePriorVerification), step.ReuseReason, step.CancellationDisposition, step.CancellationReason, step.UserTakeoverQuote, step.ReplacementStepID, step.ScopeChangeQuote,
			step.CancellationQuoteSource, now.Unix()); err != nil {
			return RunPlanProjection{}, err
		}
	}
	// A durable MULTI-STEP Plan is deterministic evidence that this interaction
	// represents ongoing work; one snapshotted step is not, or a one-shot answer
	// that records its lone step would enter the work list. Promotion is part of
	// the same transaction as the plan snapshot, so the work list cannot miss
	// committed planned work. runWorkEvidenceSQL applies the same step bound.
	if len(steps) > 1 {
		if err := promoteThreadForRunTx(ctx, tx, tenant, runID); err != nil {
			return RunPlanProjection{}, err
		}
	}
	plan := RunPlan{RunID: runID, Version: version, Explanation: strings.TrimSpace(explanation), ContentHash: hash, Steps: steps, CreatedAt: now}
	return RunPlanProjection{Plan: plan, Changed: true, WorkUnits: units, VerificationDeferred: verificationDeferred, CriteriaRestated: restated, CancellationDeferred: cancellationDeferred}, nil
}

// carriedVerificationReason is the reason recorded on a step the runtime carried
// across an exact continuation. It is the runtime's statement that the source
// observation still validates, not a new judgment by Main.
const carriedVerificationReason = "Carried across an exact continuation; the source observation still validates."

// carryInheritedVerificationTx keeps an exact continuation's Plan as the parent
// left it. An approval or clarification answer, a watcher result and a recovery
// wake-up are the same work resuming, so progress must not move backwards: a
// completed step that required verification stays completed, adopted from its
// source, when the runtime's own provenance and freshness validation passes for
// it. Only a step whose source no longer validates (its check failed, was only
// partly conclusive, or its inputs changed) is reopened, alone, and listed. The
// parent's in-progress step is kept; with none, the earliest reopened step
// becomes the active one so the Plan never has nothing to do while steps remain.
//
// Nothing here grants completion: finish_run still validates every adopted step
// again. A validation that cannot be carried (including a storage error) reopens
// the step, which is the conservative outcome the import had for every step.
func carryInheritedVerificationTx(ctx context.Context, tx *sql.Tx, tenant, runID string, steps []RunPlanStep) []RunPlanStep {
	active := false
	hasPending := false
	for i := range steps {
		switch steps[i].Status {
		case "in_progress":
			active = true
		case "pending":
			hasPending = true
		}
	}
	var reopened []RunPlanStep
	firstReopened := -1
	for i := range steps {
		step := &steps[i]
		if step.Status != "completed" || !step.VerificationRequired {
			continue
		}
		candidate := *step
		candidate.ReusePriorVerification = true
		candidate.ReuseReason = carriedVerificationReason
		if err := validatePriorVerificationReuseTx(ctx, tx, tenant, runID, candidate); err == nil {
			step.ReusePriorVerification, step.ReuseReason = true, carriedVerificationReason
			continue
		}
		reopened = append(reopened, *step)
		step.Status = "pending"
		if firstReopened < 0 {
			firstReopened = i
		}
	}
	if !active && firstReopened >= 0 {
		steps[firstReopened].Status = "in_progress"
	} else if !active && !hasPending && len(steps) > 0 {
		for i := len(steps) - 1; i >= 0; i-- {
			if steps[i].Status == "completed" {
				reopened = append(reopened, steps[i])
				steps[i].Status = "in_progress"
				steps[i].ReusePriorVerification, steps[i].ReuseReason = false, ""
				break
			}
		}
	}
	return reopened
}

// normalizeFirstPlanVerification turns an impossible first snapshot into an
// executable one. A completed verification_required step has no server-issued
// identity yet, so earlier evidence cannot have been associated with it. Keep
// unproven obligations open. New contracts preserve Main's independent active
// work; historical imports retain their conservative ordering. This never
// grants completion; it gives Main the durable id needed to verify or associate
// a supported observation.
func normalizeFirstPlanVerification(steps []RunPlanStep, previous *RunPlan, independent bool) []RunPlanStep {
	if previous != nil {
		return nil
	}
	selected := -1
	for i := range steps {
		if steps[i].Status == "completed" && steps[i].VerificationRequired {
			selected = i
			break
		}
	}
	if selected < 0 {
		return nil
	}
	if independent {
		active := false
		var deferred []RunPlanStep
		for i := range steps {
			if steps[i].Status == "in_progress" {
				active = true
			}
			if steps[i].Status == "completed" && steps[i].VerificationRequired {
				deferred = append(deferred, steps[i])
				steps[i].Status = "pending"
			}
		}
		if !active {
			steps[selected].Status = "in_progress"
		}
		return deferred
	}
	deferred := []RunPlanStep{}
	for i := range steps {
		if steps[i].Status == "in_progress" || (steps[i].Status == "completed" && steps[i].VerificationRequired) {
			deferred = append(deferred, steps[i])
			steps[i].Status = "pending"
		}
	}
	steps[selected].Status = "in_progress"
	return deferred
}

// originalPlanCriteriaTx returns each step's acceptance bar as first declared
// for this run, keyed by step id.
//
// The comparison baseline has to be the ORIGINAL bar, not the previous
// snapshot's: the run that motivated this moved a step's criterion while the
// step was still pending and completed it several snapshots later, so a
// version-to-version diff saw a status change and nothing else.
func originalPlanCriteriaTx(ctx context.Context, tx *sql.Tx, tenant, runID string) (map[string]string, error) {
	return firstPlanCriteriaTx(ctx, tx, tenant, runID, false)
}

// establishedPlanCriteriaTx is each step's first non-empty acceptance bar. A
// step planned without one establishes none until a snapshot declares it.
func establishedPlanCriteriaTx(ctx context.Context, tx *sql.Tx, tenant, runID string) (map[string]string, error) {
	return firstPlanCriteriaTx(ctx, tx, tenant, runID, true)
}

func firstPlanCriteriaTx(ctx context.Context, tx *sql.Tx, tenant, runID string, declaredOnly bool) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT step_id, success_criteria FROM run_plan_steps
		 WHERE tenant_id=? AND run_id=? ORDER BY plan_version ASC, sequence ASC`, tenant, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	first := map[string]string{}
	for rows.Next() {
		var stepID, criteria string
		if err := rows.Scan(&stepID, &criteria); err != nil {
			return nil, err
		}
		if declaredOnly && strings.TrimSpace(criteria) == "" {
			continue
		}
		if _, seen := first[stepID]; !seen {
			first[stepID] = criteria
		}
	}
	return first, rows.Err()
}

// restatedCompletedCriteria reports steps that arrive completed under a
// different acceptance bar than the one first declared for them. The baseline
// stays the ORIGINAL bar (see originalPlanCriteriaTx). Each moved bar is
// reported once, when the step first arrives completed under it: a later
// snapshot that repeats the same completed text is the plan being echoed, not
// the bar moving again. Observed live: one write-back run re-reported three
// reworded completed steps on every update_plan, seventeen review lines in
// total, and the model reopened finished steps in response.
func restatedCompletedCriteria(original map[string]string, previous *RunPlan, steps []RunPlanStep) []RunPlanCriteriaChange {
	var changed []RunPlanCriteriaChange
	before := map[string]RunPlanStep{}
	if previous != nil {
		for _, step := range previous.Steps {
			before[step.StepID] = step
		}
	}
	for _, step := range steps {
		first, ok := original[step.StepID]
		if !ok || step.Status != "completed" {
			continue
		}
		if normalizeRunPlanText(first) == normalizeRunPlanText(step.SuccessCriteria) {
			continue
		}
		if prior, seen := before[step.StepID]; seen && prior.Status == "completed" &&
			normalizeRunPlanText(prior.SuccessCriteria) == normalizeRunPlanText(step.SuccessCriteria) {
			continue
		}
		changed = append(changed, RunPlanCriteriaChange{
			StepID: step.StepID, Step: step.Step,
			From: first, To: step.SuccessCriteria,
		})
	}
	return changed
}

func resolveRunPlanSteps(runID string, input []RunPlanStepInput, previous *RunPlan, reservedIDs map[string]bool) ([]RunPlanStep, error) {
	if reservedIDs == nil {
		reservedIDs = map[string]bool{}
	}
	byID := map[string]RunPlanStep{}
	currentIDs := make([]string, 0)
	var currentSteps []StalePlanStepRef
	if previous != nil {
		for _, step := range previous.Steps {
			reservedIDs[step.StepID] = true
			byID[step.StepID] = step
			currentIDs = append(currentIDs, step.StepID)
			currentSteps = append(currentSteps, StalePlanStepRef{StepID: step.StepID, Status: step.Status, Step: step.Step})
		}
	}
	// Identity first, for the whole snapshot: an explicit id, then unchanged
	// wording, then position. Resolving every exact match before any
	// positional one keeps position from taking a step that a later item
	// names word for word.
	items := make([]RunPlanStepInput, len(input))
	claimed := map[string]bool{}
	for i, item := range input {
		item.StepID = strings.TrimSpace(item.StepID)
		item.Step = strings.TrimSpace(item.Step)
		item.Status = strings.TrimSpace(item.Status)
		item.SuccessCriteria = strings.TrimSpace(item.SuccessCriteria)
		item.RelatedTaskID = strings.TrimSpace(item.RelatedTaskID)
		item.WorkUnitID = strings.TrimSpace(item.WorkUnitID)
		// A first snapshot has no server-issued identities for the model to
		// reference. Some providers still invent descriptive ids despite the
		// schema guidance; treating those strings as stale rejects the entire
		// plan and makes the first visible snapshot arrive only after work has
		// already happened. Normalize both identities to empty on version zero
		// and issue authoritative ids below. Once a plan exists, foreign ids
		// remain a hard stale-precondition error.
		if previous == nil {
			item.StepID = ""
			item.WorkUnitID = ""
		}
		if !validRunPlanStatus(item.Status) {
			return nil, fmt.Errorf("plan[%d].status is invalid", i)
		}
		if item.StepID != "" {
			if _, ok := byID[item.StepID]; !ok {
				// A provider may echo a descriptive or stale alias even though the
				// complete snapshot still names the exact durable step. Recover only
				// from a unique semantic identity; ambiguity or changed text remains
				// a stale-precondition error and cannot retarget another step.
				staleID := item.StepID
				item.StepID = uniqueRunPlanStepMatch(previous.Steps, item, claimed, i == 0)
				if item.StepID == "" {
					return nil, &StalePlanStepReferenceError{StepID: staleID, RunID: runID, Current: currentIDs, Index: i, Steps: currentSteps}
				}
			}
		} else if previous != nil {
			for _, candidate := range previous.Steps {
				if claimed[candidate.StepID] || !sameRunPlanIdentity(candidate, item, i == 0) {
					continue
				}
				item.StepID = candidate.StepID
				break
			}
		}
		if item.StepID != "" {
			claimed[item.StepID] = true
		}
		items[i] = item
	}
	// A reworded step without an id keeps the id of the step at its position,
	// provided that step is still open and no other item claimed it. Minting
	// a new id instead replaced an unfinished plan with steps born completed,
	// and the steps it replaced vanished unfinished. Position means something
	// only while the snapshot keeps the plan's length: an inserted or removed
	// step would shift every later match.
	for i := range items {
		if items[i].StepID != "" || items[i].Step == "" || previous == nil || len(items) != len(previous.Steps) {
			continue
		}
		candidate := previous.Steps[i]
		if claimed[candidate.StepID] || candidate.Status == "cancelled" {
			continue
		}
		if candidate.Status == "completed" {
			if !candidate.ReusePriorVerification || items[i].Status != "completed" ||
				(items[i].SuccessCriteria != "" && normalizeRunPlanText(items[i].SuccessCriteria) != normalizeRunPlanText(candidate.SuccessCriteria)) {
				continue
			}
			items[i].Step = candidate.Step
		} else if !sameRunPlanBoundary(candidate, items[i], i == 0) {
			continue
		}
		items[i].StepID = candidate.StepID
		claimed[candidate.StepID] = true
	}
	hasStepChange := previous != nil && len(previous.Steps) != len(items)
	if previous != nil && !hasStepChange {
		for _, it := range items {
			old, ok := byID[it.StepID]
			if !ok || old.Status != it.Status {
				hasStepChange = true
				break
			}
		}
	}
	used := map[string]bool{}
	nextID := int64(1)
	namespace := sha256.Sum256([]byte(runID))
	idPrefix := "step_" + hex.EncodeToString(namespace[:8]) + "_"
	out := make([]RunPlanStep, 0, len(items))
	for i, item := range items {
		if item.StepID == "" {
			// Identities are scoped by Run, not by snapshot position. Reserve
			// every historical id so deleting/replacing a step never retargets
			// an old evidence reference to a new obligation.
			for {
				id := idPrefix + strconv.FormatInt(nextID, 10)
				nextID++
				if !reservedIDs[id] {
					item.StepID = id
					reservedIDs[id] = true
					break
				}
			}
		}
		if old, ok := byID[item.StepID]; ok && item.Step == "" {
			item.Step = old.Step
		}
		if item.Step == "" {
			return nil, &PlanStepTextRequiredError{Index: i, FirstPlan: previous == nil}
		}
		// Progress snapshots preserve the established acceptance obligation.
		// Omission is not a user decision to remove verification or erase criteria.
		if old, ok := byID[item.StepID]; ok {
			if item.SuccessCriteria == "" {
				item.SuccessCriteria = old.SuccessCriteria
			}
			item.VerificationRequired = item.VerificationRequired || old.VerificationRequired
			if (item.Status == "cancelled" && old.Status == "cancelled" || item.Status == "pending" && old.Status == "pending") && item.CancellationDisposition == "" && item.CancellationReason == "" && item.UserTakeoverQuote == "" && item.ReplacementStepID == "" && item.ScopeChangeQuote == "" {
				item.CancellationDisposition, item.CancellationReason, item.UserTakeoverQuote = old.CancellationDisposition, old.CancellationReason, old.UserTakeoverQuote
				item.ReplacementStepID, item.ScopeChangeQuote = old.ReplacementStepID, old.ScopeChangeQuote
			}
		}
		// Execution attribution is already known for an existing step. A
		// normal progress update need not repeat the work-unit identity.
		if old, ok := byID[item.StepID]; ok && item.WorkUnitID == "" {
			item.WorkUnitID = old.WorkUnitID
			item.WorkUnit = item.WorkUnit || old.WorkUnit
		}
		if old, ok := byID[item.StepID]; ok && old.ReusePriorVerification &&
			item.Status == "completed" && normalizeRunPlanText(item.SuccessCriteria) == normalizeRunPlanText(old.SuccessCriteria) {
			if !item.ReusePriorVerification {
				item.ReusePriorVerification = true
				item.ReuseReason = old.ReuseReason
				if old.Status == "completed" && hasStepChange {
					item.implicitPriorReuse = true
				}
			} else if old.Status == "completed" && hasStepChange && normalizeRunPlanText(item.ReuseReason) == normalizeRunPlanText(old.ReuseReason) {
				item.implicitPriorReuse = true
			}
		}
		if item.VerificationRequired && item.SuccessCriteria == "" {
			return nil, fmt.Errorf("plan[%d].success_criteria is required when verification_required is true", i)
		}
		if used[item.StepID] {
			return nil, fmt.Errorf("plan step %s appears more than once in the snapshot", item.StepID)
		}
		used[item.StepID] = true
		step := RunPlanStep{RunPlanStepInput: item, Sequence: i + 1}
		if old, ok := byID[item.StepID]; ok {
			step.SourceStepID = old.SourceStepID
			step.SourcePlanVersion = old.SourcePlanVersion
		}
		out = append(out, step)
	}
	// Repeating the current unit's id describes membership, not another
	// independent objective. Keep one boundary and let ordinary steps omit it.
	unitID := ""
	for i := range out {
		if i > 0 && out[i].WorkUnitID != "" && out[i].WorkUnitID == unitID && !out[i].WorkUnit {
			out[i].WorkUnitID = ""
		}
		if isRunPlanBoundary(out, i) {
			unitID = out[i].WorkUnitID
		}
	}
	return out, nil
}

func uniqueRunPlanStepMatch(previous []RunPlanStep, next RunPlanStepInput, used map[string]bool, first bool) string {
	match := ""
	for _, candidate := range previous {
		if used[candidate.StepID] || !sameRunPlanIdentity(candidate, next, first) {
			continue
		}
		if match != "" {
			return ""
		}
		match = candidate.StepID
	}
	return match
}

func sameRunPlanIdentity(previous RunPlanStep, next RunPlanStepInput, first bool) bool {
	return normalizeRunPlanText(previous.Step) == normalizeRunPlanText(next.Step) && sameRunPlanBoundary(previous, next, first)
}

// sameRunPlanBoundary reports whether two steps sit alike in the work-unit
// structure: same related task, and both a boundary or both not.
func sameRunPlanBoundary(previous RunPlanStep, next RunPlanStepInput, first bool) bool {
	nextBoundary := first || next.WorkUnit || next.WorkUnitID != "" || next.RelatedTaskID != ""
	return previous.RelatedTaskID == next.RelatedTaskID && previous.WorkUnit == nextBoundary
}

func normalizeRunPlanText(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(value))), " ")
}

func validRunPlanStatus(status string) bool {
	switch status {
	case "pending", "in_progress", "completed", "cancelled":
		return true
	default:
		return false
	}
}

func projectRunPlanWorkUnits(steps []RunPlanStep) ([]WorkUnitPlanInput, []int) {
	if len(steps) == 0 {
		return nil, nil
	}
	boundaries := []int{0}
	for i := 1; i < len(steps); i++ {
		if isRunPlanBoundary(steps, i) {
			boundaries = append(boundaries, i)
		}
	}
	out := make([]WorkUnitPlanInput, 0, len(boundaries))
	for i, start := range boundaries {
		end := len(steps)
		if i+1 < len(boundaries) {
			end = boundaries[i+1]
		}
		stepIDs := make([]string, 0, end-start)
		for _, step := range steps[start:end] {
			if id := strings.TrimSpace(step.StepID); id != "" {
				stepIDs = append(stepIDs, id)
			}
		}
		out = append(out, WorkUnitPlanInput{
			WorkUnitID: steps[start].WorkUnitID, GoalDigest: steps[start].Step,
			PlanStatus: aggregateRunPlanStatus(steps[start:end]), RelatedTaskID: steps[start].RelatedTaskID,
			StepIDs: stepIDs,
		})
	}
	return out, boundaries
}

func isRunPlanBoundary(steps []RunPlanStep, index int) bool {
	if index == 0 {
		return true
	}
	step := steps[index]
	return step.WorkUnit || step.WorkUnitID != "" || step.RelatedTaskID != ""
}

func aggregateRunPlanStatus(steps []RunPlanStep) string {
	hasPending, hasCompleted := false, false
	for _, step := range steps {
		switch step.Status {
		case "in_progress":
			return "in_progress"
		case "pending":
			hasPending = true
		case "completed":
			hasCompleted = true
		}
	}
	if hasPending {
		return "pending"
	}
	if hasCompleted {
		return "completed"
	}
	return "cancelled"
}

func hashRunPlanSteps(steps []RunPlanStep, workUnitIDs []string) string {
	type hashStep struct {
		StepID, Step, Status, SuccessCriteria, RelatedTaskID, WorkUnitID, ReuseReason, CancellationDisposition, CancellationReason, UserTakeoverQuote, ReplacementStepID, ScopeChangeQuote string
		VerificationRequired, WorkUnit, ReusePriorVerification                                                                                                                             bool
		// Omitted while empty, so a step without a source hashes as it did
		// before the field existed and a repeated snapshot stays unchanged.
		CancellationQuoteSource string `json:",omitempty"`
	}
	canonical := make([]hashStep, 0, len(steps))
	for i, step := range steps {
		workUnitID := ""
		if i < len(workUnitIDs) {
			workUnitID = workUnitIDs[i]
		}
		canonical = append(canonical, hashStep{step.StepID, step.Step, step.Status, step.SuccessCriteria, step.RelatedTaskID, workUnitID,
			step.ReuseReason, step.CancellationDisposition, step.CancellationReason, step.UserTakeoverQuote, step.ReplacementStepID, step.ScopeChangeQuote, step.VerificationRequired, step.WorkUnit, step.ReusePriorVerification,
			step.CancellationQuoteSource})
	}
	data, _ := json.Marshal(canonical)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

func latestRunPlanTx(ctx context.Context, tx *sql.Tx, tenantID, runID string) (*RunPlan, error) {
	row := tx.QueryRowContext(ctx, `SELECT version, explanation, content_hash, created_at
		FROM run_plan_versions WHERE tenant_id=? AND run_id=? ORDER BY version DESC LIMIT 1`, tenantID, runID)
	var plan RunPlan
	var created int64
	if err := row.Scan(&plan.Version, &plan.Explanation, &plan.ContentHash, &created); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	plan.RunID = runID
	plan.CreatedAt = time.Unix(created, 0)
	rows, err := tx.QueryContext(ctx, `SELECT step_id, sequence, step_text, status, success_criteria, verification_required,
		related_task_id, work_unit_id, work_unit_boundary, source_step_id, source_plan_version,
		prior_verification_reused, reuse_reason, cancellation_disposition, cancellation_reason, user_takeover_quote, replacement_step_id, scope_change_quote,
		cancellation_quote_source FROM run_plan_steps
		WHERE tenant_id=? AND run_id=? AND plan_version=? ORDER BY sequence`, tenantID, runID, plan.Version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var step RunPlanStep
		var workUnitID string
		var verificationRequired, boundary, reused int
		if err := rows.Scan(&step.StepID, &step.Sequence, &step.Step, &step.Status, &step.SuccessCriteria, &verificationRequired,
			&step.RelatedTaskID, &workUnitID, &boundary, &step.SourceStepID, &step.SourcePlanVersion,
			&reused, &step.ReuseReason, &step.CancellationDisposition, &step.CancellationReason, &step.UserTakeoverQuote, &step.ReplacementStepID, &step.ScopeChangeQuote,
			&step.CancellationQuoteSource); err != nil {
			return nil, err
		}
		step.VerificationRequired = verificationRequired != 0
		step.ReusePriorVerification = reused != 0
		step.WorkUnit = boundary != 0
		if step.WorkUnit {
			step.WorkUnitID = workUnitID
		}
		plan.Steps = append(plan.Steps, step)
	}
	return &plan, rows.Err()
}

func (s *Store) LatestRunPlan(ctx context.Context, tenantID, runID string) (*RunPlan, error) {
	if s == nil || s.db == nil || strings.TrimSpace(runID) == "" {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	plan, err := latestRunPlanTx(ctx, tx, normalizeTenant(tenantID), runID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return plan, nil
}

func (s *Store) ValidateRunCompletion(ctx context.Context, tenantID, runID string) error {
	return s.ValidateRunCompletionWithAssessments(ctx, tenantID, runID, nil)
}

// Tentative judgments are checked in the completion snapshot without a separate
// write. The accepted finish result persists them with its durable outcome.
func (s *Store) ValidateRunCompletionWithAssessments(ctx context.Context, tenantID, runID string, assessments []verification.Assessment) error {
	if s == nil || s.db == nil || strings.TrimSpace(runID) == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := validateRunCompletionTx(ctx, tx, normalizeTenant(tenantID), runID, assessments); err != nil {
		return err
	}
	return tx.Commit()
}

func validateRunCompletionTx(ctx context.Context, tx *sql.Tx, tenant, runID string, assessments []verification.Assessment) error {
	var contractVersion int
	if err := tx.QueryRowContext(ctx, `SELECT recovery_contract_version FROM runs WHERE tenant_id=? AND id=?`, tenant, runID).Scan(&contractVersion); err != nil {
		return err
	}
	if contractVersion < RunRecoveryContractVersion {
		return nil
	}
	plan, err := latestRunPlanTx(ctx, tx, tenant, runID)
	if err != nil {
		return err
	}
	var unresolved []string
	if plan != nil {
		for _, step := range plan.Steps {
			if step.Status != "completed" && (step.Status != "cancelled" || (contractVersion >= assessedPlanCancellationContractVersion && !assessedCancellationForContract(step.RunPlanStepInput, contractVersion))) {
				unresolved = append(unresolved, step.Step)
			}
		}
	}
	if len(unresolved) > 0 {
		return &completionPreconditionError{fmt.Sprintf("successful run still has unresolved durable plan steps: %s", strings.Join(unresolved, "; "))}
	}
	if plan != nil {
		for _, step := range plan.Steps {
			if step.ReusePriorVerification {
				if err := validatePriorVerificationReuseTx(ctx, tx, tenant, runID, step); err != nil {
					if _, correctable := err.(*completionPreconditionError); !correctable {
						return err
					}
					return &completionPreconditionError{fmt.Sprintf("step %s cannot reuse prior verification: %v", step.StepID, err)}
				}
			}
		}
	}
	var unverified int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_plan_steps p
		LEFT JOIN run_work_units w ON w.run_id=p.run_id AND w.id=p.work_unit_id
		WHERE p.tenant_id=? AND p.run_id=?
		  AND p.plan_version=(SELECT MAX(version) FROM run_plan_versions WHERE tenant_id=? AND run_id=?)
		  AND p.status='completed' AND p.verification_required=1
		  AND COALESCE(w.verification_state,'')<>'passed'`, tenant, runID,
		tenant, runID).Scan(&unverified); err != nil {
		return err
	}
	if unverified > 0 {
		units, err := listRunWorkUnitsTx(ctx, tx, tenant, runID)
		if err != nil {
			return err
		}
		var blocks []planVerificationBlock
		var inconsistent []planVerificationBlock
		inconsistentUnits := map[string]bool{}
		unitID := ""
		for _, step := range plan.Steps {
			if step.WorkUnitID != "" {
				unitID = step.WorkUnitID
			}
			if step.Status != "completed" || !step.VerificationRequired {
				continue
			}
			found := false
			for _, unit := range units {
				if unit.ID != unitID {
					continue
				}
				found = true
				if unit.VerificationState == "passed" {
					break
				}
				unit.StartedCursor, unit.FinishedCursor, err = workUnitEvidenceWindowTx(ctx, tx, runID, unit.ID)
				if err != nil {
					return err
				}
				block := planStepVerificationBlockTx(ctx, tx, tenant, runID, step, unit)
				if block == nil {
					if !inconsistentUnits[unit.ID] {
						inconsistent = append(inconsistent, planVerificationBlock{stepID: step.StepID, step: step.Step, criterion: step.SuccessCriteria, state: "projection_inconsistent", blockers: "Step evidence is valid but its Work Unit is not verified; inspect the accepted projection rather than rerunning effects.", checks: -1})
						inconsistentUnits[unit.ID] = true
					}
					break
				}
				blocks = append(blocks, *block)
				break
			}
			if !found {
				blocks = append(blocks, planVerificationBlock{stepID: step.StepID, step: step.Step, criterion: step.SuccessCriteria, state: "unavailable", blockers: "Required Work Unit is missing.", checks: -1})
			}
		}
		if len(blocks) == 0 {
			blocks = inconsistent
		}
		return &completionVerificationPreconditionError{&planVerificationPreconditionError{blocked: blocks}}
	}
	var uncertain int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_ledger
		WHERE tenant_id=? AND run_id=? AND status IN (?, ?) AND retry_class=? AND verification_state<>'verified'`,
		tenant, runID, ToolLedgerStarted, ToolLedgerDispatched, "side_effect").Scan(&uncertain); err != nil {
		return err
	}
	if uncertain > 0 {
		return &completionPreconditionError{fmt.Sprintf("successful run still has %d uncertain side effect(s); verify their current state before finishing", uncertain)}
	}
	condition, err := resolveConditionAssessmentsTx(ctx, tx, tenant, runID, assessments)
	if err != nil {
		return err
	}
	if len(condition.Blockers) > 0 {
		return &completionPreconditionError{strings.Join(condition.Blockers, " ")}
	}
	return nil
}

func (s *Store) RunRecoveryState(ctx context.Context, tenantID, runID string) (RunRecoverySnapshot, error) {
	snapshot := RunRecoverySnapshot{}
	if s == nil || s.db == nil || strings.TrimSpace(runID) == "" {
		return snapshot, nil
	}
	if err := s.db.QueryRowContext(ctx, `SELECT recovery_contract_version FROM runs WHERE tenant_id=? AND id=?`,
		normalizeTenant(tenantID), runID).Scan(&snapshot.ContractVersion); err != nil {
		return snapshot, err
	}
	if snapshot.ContractVersion < RunRecoveryContractVersion {
		return snapshot, nil
	}
	plan, err := s.LatestRunPlan(ctx, tenantID, runID)
	if err != nil {
		return snapshot, err
	}
	if plan != nil {
		snapshot.PlanVersion = plan.Version
		for _, step := range plan.Steps {
			if step.Status == "in_progress" {
				snapshot.CurrentPlanStepID = step.StepID
			}
			if step.Status != "completed" && (step.Status != "cancelled" || (snapshot.ContractVersion >= assessedPlanCancellationContractVersion && !assessedCancellationForContract(step.RunPlanStepInput, snapshot.ContractVersion))) {
				snapshot.UnresolvedStepIDs = append(snapshot.UnresolvedStepIDs, step.StepID)
			}
		}
	}
	entries, err := s.ListUncertainToolEntries(ctx, tenantID, runID, 100)
	if err != nil {
		return snapshot, err
	}
	for _, entry := range entries {
		if entry.EffectID != "" {
			snapshot.UncertainEffectIDs = append(snapshot.UncertainEffectIDs, entry.EffectID)
		}
	}
	return snapshot, nil
}

// Both planning and completion diagnose a step through the same evidence window.
// Completion retains its additional whole-Run and aggregate preconditions.
func planStepVerificationBlockTx(ctx context.Context, tx *sql.Tx, tenant, runID string, step RunPlanStep, unit RunWorkUnit) *planVerificationBlock {
	state, _, blockers, checks := workUnitEvidenceProjectionTx(ctx, tx, runID, unit.StartedCursor, unit.FinishedCursor, step.StepID)
	if state == "passed" || step.ReusePriorVerification && checks == 0 {
		return nil
	}
	block := &planVerificationBlock{stepID: step.StepID, step: step.Step, criterion: step.SuccessCriteria, state: state, blockers: blockers, checks: checks}
	if checks == 0 && step.SourceStepID != "" && !step.ReusePriorVerification {
		candidate := step
		candidate.ReuseReason = "Eligibility probe only; Main must assess the prior observation."
		block.priorReuseAvailable = validatePriorVerificationReuseTx(ctx, tx, tenant, runID, candidate) == nil
	}
	return block
}

type completionVerificationPreconditionError struct {
	*planVerificationPreconditionError
}

func (*completionVerificationPreconditionError) CompletionPrecondition() bool { return true }
