package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"selfmind/internal/verification"
	"strings"
	"time"

	"github.com/google/uuid"
)

type RunWorkUnit struct {
	ID                string          `json:"id"`
	IdentityTenantID  string          `json:"identity_tenant_id"`
	PersonID          string          `json:"person_id"`
	WorkspaceID       string          `json:"workspace_id,omitempty"`
	RunID             string          `json:"run_id"`
	Sequence          int             `json:"sequence"`
	PrimaryTaskID     string          `json:"primary_task_id"`
	RelatedTaskID     string          `json:"related_task_id,omitempty"`
	GoalDigest        string          `json:"goal_digest,omitempty"`
	PlanStatus        string          `json:"plan_status,omitempty"`
	Status            string          `json:"status"`
	OutcomeSummary    string          `json:"outcome_summary,omitempty"`
	VerificationState string          `json:"verification_state,omitempty"`
	VerificationRefs  json.RawMessage `json:"verification_refs,omitempty"`
	StartedAt         *time.Time      `json:"started_at,omitempty"`
	CreatedAt         time.Time       `json:"created_at"`
	FinishedAt        *time.Time      `json:"finished_at,omitempty"`
	StartedCursor     int64           `json:"started_cursor,omitempty"`
	FinishedCursor    int64           `json:"finished_cursor,omitempty"`
}

type WorkUnitPlanInput struct {
	WorkUnitID    string
	GoalDigest    string
	PlanStatus    string
	RelatedTaskID string
	StepIDs       []string
}

// StaleWorkUnitReferenceError preserves the local rejected id while exposing
// the current run's legal ids to the tool layer for a stable recovery message.
// It is intentionally typed: callers must not parse error prose to recover.
type StaleWorkUnitReferenceError struct {
	WorkUnitID string
	RunID      string
	Current    []string
}

func (e *StaleWorkUnitReferenceError) Error() string {
	return fmt.Sprintf("work unit %s does not belong to run %s", e.WorkUnitID, e.RunID)
}

func (e *StaleWorkUnitReferenceError) CurrentWorkUnitIDs() []string {
	return append([]string(nil), e.Current...)
}

// SyncRunWorkUnits projects the model's complete work-unit snapshot. Plan
// status closes the execution window; verification is independently derived
// from durable evidence inside that window rather than trusted from plan prose.
// Stable ids returned by update_plan win, followed by deterministic task/goal
// identity. Array position is never allowed to silently retarget an old unit.
func (s *Store) SyncRunWorkUnits(ctx context.Context, tenantID, runID string, plan []WorkUnitPlanInput) ([]RunWorkUnit, error) {
	if s == nil || s.db == nil || strings.TrimSpace(runID) == "" || len(plan) == 0 {
		return nil, nil
	}
	tenant := normalizeTenant(tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	units, err := s.syncRunWorkUnitsTx(ctx, tx, tenant, runID, plan, false)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return units, nil
}

// syncRunWorkUnitsTx is the transactional seam shared by the public
// compatibility API and the durable Run-plan projection. Keeping plan steps
// and their coarser work-unit attribution in one transaction prevents a crash
// from publishing only half of the execution structure.
func (s *Store) syncRunWorkUnitsTx(ctx context.Context, tx *sql.Tx, tenant, runID string, plan []WorkUnitPlanInput, replace bool) ([]RunWorkUnit, error) {
	var personID, workspaceID, primaryTaskID string
	if err := tx.QueryRowContext(ctx, `SELECT person_id, COALESCE(workspace_id,''), thread_id FROM runs WHERE tenant_id=? AND id=?`, tenant, runID).
		Scan(&personID, &workspaceID, &primaryTaskID); err != nil {
		return nil, err
	}
	existing, err := listRunWorkUnitsTx(ctx, tx, tenant, runID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*RunWorkUnit, len(existing))
	for i := range existing {
		byID[existing[i].ID] = &existing[i]
	}
	// Free the positive sequence namespace before applying the new complete
	// snapshot. This lets explicit stable ids survive insertions and reordering.
	if _, err := tx.ExecContext(ctx, `UPDATE run_work_units SET sequence=-sequence WHERE run_id=? AND sequence>0`, runID); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	currentCursor, err := maxRunEventCursorTx(ctx, tx, runID)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	matched := map[string]bool{}
	for i, item := range plan {
		sequence := i + 1
		item.WorkUnitID = strings.TrimSpace(item.WorkUnitID)
		item.GoalDigest = strings.TrimSpace(item.GoalDigest)
		item.PlanStatus = strings.TrimSpace(item.PlanStatus)
		item.RelatedTaskID = strings.TrimSpace(item.RelatedTaskID)
		if sequence == 1 && item.RelatedTaskID == "" {
			item.RelatedTaskID = primaryTaskID
		}
		if item.RelatedTaskID != "" {
			var owned int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE tenant_id=? AND person_id=? AND id=?`, tenant, personID, item.RelatedTaskID).Scan(&owned); err != nil {
				return nil, err
			}
			if owned != 1 {
				return nil, fmt.Errorf("related task %s is not owned by run person", item.RelatedTaskID)
			}
		}
		var unit *RunWorkUnit
		var err error
		if !replace {
			unit, err = resolvePlanWorkUnit(runID, item, existing, byID, matched)
		}
		if err != nil {
			return nil, err
		}
		var reopened bool
		var reopenedAfterCursor int64
		if unit != nil {
			if matched[unit.ID] {
				return nil, fmt.Errorf("work unit %s appears more than once in the plan snapshot", unit.ID)
			}
			matched[unit.ID] = true
			// Reopening an obligation starts a new execution window. Keep
			// the closed unit available to exact historical evidence references.
			if workUnitTerminal(unit.Status) && (item.PlanStatus == "pending" || item.PlanStatus == "in_progress") {
				reopened = true
				reopenedAfterCursor = unit.FinishedCursor
				if reopenedAfterCursor == 0 {
					reopenedAfterCursor = currentCursor
				}
				unit = nil
			}
		}
		if unit == nil {
			unit = &RunWorkUnit{
				ID: "wu_" + uuid.NewString(), IdentityTenantID: tenant, PersonID: personID,
				WorkspaceID: workspaceID, RunID: runID, PrimaryTaskID: primaryTaskID,
				CreatedAt: time.Unix(now, 0), Status: WorkUnitPending,
			}
			byID[unit.ID] = unit
		}
		if used[unit.ID] {
			return nil, fmt.Errorf("work unit %s appears more than once in the plan snapshot", unit.ID)
		}
		used[unit.ID] = true
		unit.Sequence = sequence
		unit.RelatedTaskID = item.RelatedTaskID
		unit.GoalDigest = item.GoalDigest
		unit.PlanStatus = item.PlanStatus
		if err := upsertProjectedWorkUnitTx(ctx, tx, unit, currentCursor, now, item.StepIDs, reopened, reopenedAfterCursor); err != nil {
			return nil, err
		}
	}
	remainingSequence := len(plan)
	for i := range existing {
		unit := &existing[i]
		if used[unit.ID] {
			continue
		}
		remainingSequence++
		unit.Sequence = remainingSequence
		if !workUnitTerminal(unit.Status) {
			unit.PlanStatus = "cancelled"
		}
		if err := upsertProjectedWorkUnitTx(ctx, tx, unit, currentCursor, now, nil, false, 0); err != nil {
			return nil, err
		}
	}
	return listRunWorkUnitsTx(ctx, tx, tenant, runID)
}

func resolvePlanWorkUnit(runID string, item WorkUnitPlanInput, existing []RunWorkUnit, byID map[string]*RunWorkUnit, used map[string]bool) (*RunWorkUnit, error) {
	if item.WorkUnitID != "" {
		unit := byID[item.WorkUnitID]
		if unit == nil {
			current := make([]string, 0, len(existing))
			for _, candidate := range existing {
				current = append(current, candidate.ID)
			}
			return nil, &StaleWorkUnitReferenceError{WorkUnitID: item.WorkUnitID, RunID: runID, Current: current}
		}
		return unit, nil
	}
	if item.RelatedTaskID != "" {
		for i := range existing {
			if !used[existing[i].ID] && existing[i].PlanStatus != "cancelled" && existing[i].RelatedTaskID == item.RelatedTaskID {
				return &existing[i], nil
			}
		}
	}
	goal := normalizeWorkUnitGoal(item.GoalDigest)
	if goal != "" {
		for i := range existing {
			if !used[existing[i].ID] && existing[i].PlanStatus != "cancelled" && normalizeWorkUnitGoal(existing[i].GoalDigest) == goal {
				return &existing[i], nil
			}
		}
	}
	return nil, nil
}

func normalizeWorkUnitGoal(goal string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(goal))), " ")
}

func upsertProjectedWorkUnitTx(ctx context.Context, tx *sql.Tx, unit *RunWorkUnit, finishCursor, now int64, stepIDs []string, reopened bool, reopenedAfterCursor int64) error {
	status := unit.Status
	startedAt := nullableUnix(unit.StartedAt)
	finishedAt := nullableUnix(unit.FinishedAt)
	startedCursor := unit.StartedCursor
	finishedCursor := unit.FinishedCursor
	verification := unit.VerificationState
	refs := string(unit.VerificationRefs)
	if refs == "" {
		refs = "[]"
	}
	closedBeforeCursor := closedStepWorkUnitCursorTx(ctx, tx, unit.RunID, stepIDs, reopenedAfterCursor)
	switch unit.PlanStatus {
	case "in_progress":
		if !workUnitTerminal(status) {
			status = WorkUnitActive
			if startedAt == nil {
				startedAt = now
				startedCursor = finishCursor
				if !reopened {
					if checkCursor := earliestStepBoundVerificationCursorTx(ctx, tx, unit.RunID, stepIDs, closedBeforeCursor, finishCursor); checkCursor > 0 && checkCursor <= startedCursor {
						startedCursor = checkCursor - 1
					}
				}
			}
		}
	case "pending":
		if !workUnitTerminal(status) {
			status = WorkUnitPending
		}
	case "completed", "cancelled":
		if !workUnitTerminal(status) {
			if unit.PlanStatus == "completed" {
				status = WorkUnitCompleted
				if startedCursor == 0 && unit.Sequence > 1 {
					var prevCursor int64
					if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(finished_cursor), 0) FROM run_work_units WHERE run_id=? AND sequence < ? AND finished_cursor < ?`, unit.RunID, unit.Sequence, finishCursor).Scan(&prevCursor); err == nil && prevCursor > 0 {
						startedCursor = prevCursor
					}
				}
				if !reopened && startedCursor > 0 {
					if checkCursor := earliestStepBoundVerificationCursorTx(ctx, tx, unit.RunID, stepIDs, closedBeforeCursor, finishCursor); checkCursor > 0 && checkCursor <= startedCursor {
						startedCursor = checkCursor - 1
					}
				}
				verification, refs, _, _ = workUnitEvidenceProjectionTx(ctx, tx, unit.RunID, startedCursor, finishCursor)
			} else {
				status = WorkUnitCancelled
				verification, refs = "", "[]"
			}
			finishedAt = now
			finishedCursor = finishCursor
			activationState := SkillActivationCompleted
			reason := ""
			if status == WorkUnitCancelled {
				activationState = SkillActivationCancelled
				reason = "work unit cancelled by plan"
			}
			if _, err := tx.ExecContext(ctx, `UPDATE run_skill_activations SET state=?, fallback_reason=?, finished_at=?
				WHERE run_id=? AND work_unit_id=? AND state IN ('selected','active')`, activationState, reason, now, unit.RunID, unit.ID); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO run_work_units
		(id, identity_tenant_id, person_id, workspace_id, run_id, sequence, primary_task_id,
		 related_task_id, goal_digest, plan_status, status, outcome_summary, verification_state,
		 verification_refs_json, started_at, created_at, finished_at, started_cursor, finished_cursor)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET sequence=excluded.sequence, related_task_id=excluded.related_task_id,
		 goal_digest=excluded.goal_digest, plan_status=excluded.plan_status, status=excluded.status,
		 outcome_summary=CASE WHEN excluded.status='completed' AND run_work_units.outcome_summary='' THEN excluded.goal_digest ELSE run_work_units.outcome_summary END,
		 verification_state=excluded.verification_state, verification_refs_json=excluded.verification_refs_json,
		 started_at=COALESCE(run_work_units.started_at, excluded.started_at), finished_at=excluded.finished_at,
		 started_cursor=CASE WHEN run_work_units.started_cursor=0 OR (excluded.started_cursor>0 AND excluded.started_cursor<run_work_units.started_cursor) THEN excluded.started_cursor ELSE run_work_units.started_cursor END,
		 finished_cursor=excluded.finished_cursor`,
		unit.ID, unit.IdentityTenantID, unit.PersonID, unit.WorkspaceID, unit.RunID, unit.Sequence,
		unit.PrimaryTaskID, unit.RelatedTaskID, unit.GoalDigest, unit.PlanStatus, status,
		unit.OutcomeSummary, verification, refs, startedAt, unit.CreatedAt.Unix(), finishedAt,
		startedCursor, finishedCursor)
	if err != nil {
		return err
	}
	if workUnitTerminal(status) {
		_, err = tx.ExecContext(ctx, `DELETE FROM skill_candidate_refs
			WHERE identity_tenant_id=? AND run_id=? AND work_unit_id=?`,
			unit.IdentityTenantID, unit.RunID, unit.ID)
	}
	return err
}

func nullableUnix(value *time.Time) interface{} {
	if value == nil {
		return nil
	}
	return value.Unix()
}

func workUnitTerminal(status string) bool {
	switch status {
	case WorkUnitCompleted, WorkUnitParked, WorkUnitFallback, WorkUnitFailed, WorkUnitCancelled:
		return true
	default:
		return false
	}
}

func maxRunEventCursorTx(ctx context.Context, tx *sql.Tx, runID string) (int64, error) {
	var cursor int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(cursor),0) FROM task_events WHERE run_id=?`, runID).Scan(&cursor)
	return cursor, err
}

// A zero cursor may also be a closed empty window. Openness comes from the
// durable finish marker, never from assuming that zero means "keep reading".
func workUnitEvidenceWindowTx(ctx context.Context, tx *sql.Tx, runID, unitID string) (start, end int64, err error) {
	var closed bool
	var sequence int
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(started_cursor,0),COALESCE(finished_cursor,0),COALESCE(finished_at,0)>0,COALESCE(sequence,0) FROM run_work_units WHERE run_id=? AND id=?`, runID, unitID).Scan(&start, &end, &closed, &sequence)
	if err == nil && end == 0 {
		if !closed {
			end, err = maxRunEventCursorTx(ctx, tx, runID)
		} else {
			// Released finalizers recorded a finish time without a cursor. The exact
			// terminal receipt is an upper bound; never expand to later Run events.
			err = tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(cursor),0) FROM task_events WHERE run_id=? AND (idempotency_key=? OR type='run.finished')`, runID, "run:"+runID+":terminal").Scan(&end)
		}
	}
	if err == nil && start == 0 && sequence > 1 && end > 0 {
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(finished_cursor), 0) FROM run_work_units WHERE run_id=? AND sequence > 0 AND sequence < ? AND finished_cursor < ?`, runID, sequence, end).Scan(&start)
		if start > 0 {
			stepIDs := workUnitPlanStepIDsTx(ctx, tx, runID, unitID)
			closedBefore := closedStepWorkUnitCursorTx(ctx, tx, runID, stepIDs, 0)
			if checkCursor := earliestStepBoundVerificationCursorTx(ctx, tx, runID, stepIDs, closedBefore, end); checkCursor > 0 && checkCursor <= start {
				start = checkCursor - 1
			}
		}
	}
	return
}

func workUnitPlanStepIDsTx(ctx context.Context, tx *sql.Tx, runID, unitID string) []string {
	rows, err := tx.QueryContext(ctx, `SELECT step_id FROM run_plan_steps
		WHERE run_id=? AND work_unit_id=? AND plan_version=(SELECT COALESCE(MAX(version),0) FROM run_plan_versions WHERE run_id=?)
		ORDER BY sequence`, runID, unitID, runID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var stepIDs []string
	for rows.Next() {
		var stepID string
		if rows.Scan(&stepID) == nil && strings.TrimSpace(stepID) != "" {
			stepIDs = append(stepIDs, strings.TrimSpace(stepID))
		}
	}
	return stepIDs
}

func closedStepWorkUnitCursorTx(ctx context.Context, tx *sql.Tx, runID string, stepIDs []string, minCursor int64) int64 {
	closedCursor := minCursor
	for _, rawID := range stepIDs {
		stepID := strings.TrimSpace(rawID)
		if stepID == "" {
			continue
		}
		var cursor int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(u.finished_cursor), 0)
			FROM run_plan_steps s
			JOIN run_work_units u ON u.run_id = s.run_id AND u.id = s.work_unit_id
			WHERE s.run_id = ? AND s.step_id = ? AND COALESCE(u.finished_cursor, 0) > 0`, runID, stepID).Scan(&cursor); err == nil && cursor > closedCursor {
			closedCursor = cursor
		}
	}
	return closedCursor
}

// earliestStepBoundVerificationCursorTx finds the earliest verification event
// in (afterCursor, upToCursor] explicitly bound to one of stepIDs. Because the
// runtime permits verify(step_id=...) on a pending step before update_plan
// transitions its work unit, starting the work unit's window at checkCursor-1
// keeps that explicit check inside the work unit's evidence window without
// crossing any prior closed work unit for those steps.
func earliestStepBoundVerificationCursorTx(ctx context.Context, tx *sql.Tx, runID string, stepIDs []string, afterCursor, upToCursor int64) int64 {
	if len(stepIDs) == 0 || upToCursor <= afterCursor {
		return 0
	}
	targetSteps := make(map[string]bool, len(stepIDs))
	for _, rawID := range stepIDs {
		if id := strings.TrimSpace(rawID); id != "" {
			targetSteps[id] = true
		}
	}
	if len(targetSteps) == 0 {
		return 0
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(cursor,0), type, COALESCE(payload_json,'{}') FROM task_events
		WHERE run_id=? AND ((type='evidence.recorded' AND COALESCE(cursor,0)>? AND COALESCE(cursor,0)<=?) OR type='evidence.adopted')
		ORDER BY COALESCE(cursor,0), rowid`, runID, afterCursor, upToCursor)
	if err != nil {
		return 0
	}
	defer rows.Close()
	var earliest int64
	for rows.Next() {
		var cursor int64
		var eventType, raw string
		if rows.Scan(&cursor, &eventType, &raw) != nil {
			continue
		}
		if eventType == "evidence.adopted" {
			var adoption observationAdoption
			if json.Unmarshal([]byte(raw), &adoption) != nil {
				continue
			}
			if adoption.SourceCursor <= afterCursor || adoption.SourceCursor > upToCursor || !targetSteps[strings.TrimSpace(adoption.StepID)] {
				continue
			}
			if earliest == 0 || adoption.SourceCursor < earliest {
				earliest = adoption.SourceCursor
			}
			continue
		}
		var payload struct {
			Evidence workUnitEvidence `json:"evidence"`
		}
		if json.Unmarshal([]byte(raw), &payload) != nil || payload.Evidence.Kind != "verification" || payload.Evidence.Command == nil {
			continue
		}
		binding := payload.Evidence.Command.Binding
		if !verification.ValidBinding(binding) {
			continue
		}
		stepID := strings.TrimSpace(binding.StepID)
		if stepID == "" && targetSteps[strings.TrimSpace(binding.Target)] {
			stepID = strings.TrimSpace(binding.Target)
		}
		if !targetSteps[stepID] {
			continue
		}
		if cursor > afterCursor && (earliest == 0 || cursor < earliest) {
			earliest = cursor
		}
	}
	return earliest
}

type workUnitEvidence struct {
	ToolName    string                    `json:"tool_name"`
	Version     int                       `json:"version,omitempty"`
	Observation *verification.Observation `json:"observation,omitempty"`
	ToolCallID  string                    `json:"tool_call_id"`
	Kind        string                    `json:"kind"`
	Status      string                    `json:"status"`
	StartedAt   int64                     `json:"started_at_unix_nano"`
	FinishedAt  int64                     `json:"finished_at_unix_nano"`
	Invoked     *bool                     `json:"invoked,omitempty"`
	EffectState string                    `json:"effect_state,omitempty"`
	Process     *struct {
		Started           bool   `json:"started"`
		ExitCode          *int   `json:"exit_code,omitempty"`
		NetworkDecision   string `json:"network_decision,omitempty"`
		NetworkPermission string `json:"network_permission,omitempty"`
	} `json:"process,omitempty"`
	Files []struct {
		Path         string `json:"path"`
		ResolvedPath string `json:"resolved_path"`
		BeforeSHA256 string `json:"before_sha256"`
		AfterSHA256  string `json:"after_sha256"`
	} `json:"files"`
	Command *struct {
		Binding  *verification.Binding `json:"binding,omitempty"`
		Command  string                `json:"command"`
		CWD      string                `json:"cwd"`
		Kind     string                `json:"kind"`
		ExitCode int                   `json:"exit_code"`
	} `json:"command"`
}

// workUnitEvidenceProjectionTx also reports how many plan-bound checks it
// considered, or -1 when the evidence could not be read. With a step filter,
// zero means no check in the window is bound to that step.
func workUnitEvidenceProjectionTx(ctx context.Context, tx *sql.Tx, runID string, startedCursor, finishedCursor int64, stepIDs ...string) (string, string, string, int) {
	mutations, checks, err := workUnitVerificationChecksTx(ctx, tx, runID, startedCursor, finishedCursor, stepIDs...)
	if err != nil {
		return "blocked", "[]", err.Error(), -1
	}
	state, summary := verification.StateWithMutations(mutations, checks)
	refs := []string{}
	for _, check := range verification.Latest(checks) {
		if check.StartedAt >= verification.RelevantMutationAt(check, mutations) && strings.TrimSpace(check.Command) != "" {
			refs = append(refs, check.Command)
		}
	}
	refsJSON, _ := json.Marshal(refs)
	// The work-unit API historically calls stale evidence not_run.
	if state == "stale" {
		state = "not_run"
	}
	return state, string(refsJSON), summary, len(checks)
}

// Both completion and continuation read this exact evidence window. Later
// observations from another work unit cannot replace its frozen obligations.
func workUnitVerificationChecksTx(ctx context.Context, tx *sql.Tx, runID string, startedCursor, finishedCursor int64, stepIDs ...string) ([]verification.Mutation, []verification.Check, error) {
	knownPlanSteps := map[string]bool{}
	stepRows, stepErr := tx.QueryContext(ctx, `SELECT DISTINCT step_id FROM run_plan_steps WHERE run_id=?`, runID)
	if stepErr != nil {
		return nil, nil, fmt.Errorf("Verification obligation identities are unavailable.")
	}
	for stepRows.Next() {
		var stepID string
		if stepRows.Scan(&stepID) != nil {
			_ = stepRows.Close()
			return nil, nil, fmt.Errorf("Verification obligation identities are unreadable.")
		}
		knownPlanSteps[stepID] = true
	}
	if err := stepRows.Err(); err != nil {
		_ = stepRows.Close()
		return nil, nil, fmt.Errorf("Verification obligation identities are unavailable.")
	}
	if err := stepRows.Close(); err != nil {
		return nil, nil, fmt.Errorf("Verification obligation identities are unavailable.")
	}
	rows, err := tx.QueryContext(ctx, `SELECT type,COALESCE(payload_json,'{}') FROM task_events
		WHERE run_id=? AND ((type='evidence.recorded' AND COALESCE(cursor,0)>? AND COALESCE(cursor,0)<=?) OR type='evidence.adopted')
		ORDER BY COALESCE(cursor,0), rowid`, runID, startedCursor, finishedCursor)
	if err != nil {
		return nil, nil, fmt.Errorf("Verification evidence is unavailable.")
	}
	defer rows.Close()
	var mutations []verification.Mutation
	checks := []verification.Check{}
	for rows.Next() {
		var eventType, raw string
		if rows.Scan(&eventType, &raw) != nil {
			return nil, nil, fmt.Errorf("Verification evidence is unreadable.")
		}
		if eventType == "evidence.adopted" {
			var adoption observationAdoption
			if err := json.Unmarshal([]byte(raw), &adoption); err != nil {
				return nil, nil, err
			}
			if adoption.SourceCursor <= startedCursor || adoption.SourceCursor > finishedCursor {
				continue
			}
			check, err := observationCheckTx(ctx, tx, runID, adoption)
			if err != nil {
				return nil, nil, err
			}
			if len(stepIDs) > 0 && check.Binding.StepID != stepIDs[0] {
				continue
			}
			checks = append(checks, check)
			continue
		}
		var payload struct {
			Evidence workUnitEvidence `json:"evidence"`
		}
		if json.Unmarshal([]byte(raw), &payload) != nil || payload.Evidence.Kind == "" || (payload.Evidence.Kind == "verification" && payload.Evidence.Command == nil) {
			return nil, nil, fmt.Errorf("Verification evidence is malformed.")
		}
		evidence := payload.Evidence
		if evidence.Kind == "mutation" {
			for _, file := range evidence.Files {
				if file.BeforeSHA256 != file.AfterSHA256 {
					mutations = append(mutations, verification.Mutation{Path: file.Path, FinishedAt: evidence.FinishedAt, ToolCallID: evidence.ToolCallID})
					if file.ResolvedPath != "" && file.ResolvedPath != file.Path {
						mutations = append(mutations, verification.Mutation{Path: file.ResolvedPath, FinishedAt: evidence.FinishedAt, ToolCallID: evidence.ToolCallID})
					}
				}
			}
		}
		if evidence.Kind != "verification" || evidence.Command == nil {
			continue
		}
		binding := evidence.Command.Binding
		// Versions 1 and 2 predate persisted plan-step identity. Their runtime
		// default target was the server-issued step id, which is enough to
		// restore the durable obligation without interpreting prose.
		if verification.ValidBinding(binding) && binding.StepID == "" && knownPlanSteps[binding.Target] {
			copy := *binding
			copy.Version = 3
			copy.StepID = binding.Target
			binding = &copy
		}
		if len(stepIDs) > 0 {
			if !verification.ValidBinding(binding) || binding.Version != 3 || binding.StepID != stepIDs[0] {
				continue
			}
		}
		check := verification.Check{ToolCallID: evidence.ToolCallID, Binding: binding, Kind: evidence.Command.Kind, Command: evidence.Command.Command, CWD: evidence.Command.CWD, Status: evidence.Status, ExitCode: evidence.Command.ExitCode, StartedAt: evidence.StartedAt, FinishedAt: evidence.FinishedAt, Invoked: evidence.Invoked, EffectState: evidence.EffectState}
		var exitCode *int
		if evidence.Process != nil {
			check.ProcessStarted, exitCode = &evidence.Process.Started, evidence.Process.ExitCode
			check.NetworkDecision, check.NetworkPermission = evidence.Process.NetworkDecision, evidence.Process.NetworkPermission
		}
		checks = append(checks, verification.WithDispatchFacts(check, exitCode))
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("Verification evidence is unavailable.")
	}
	return mutations, checks, nil
}

func (s *Store) ListRunWorkUnits(ctx context.Context, tenantID, runID string) ([]RunWorkUnit, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, identity_tenant_id, person_id, workspace_id,
		run_id, sequence, primary_task_id, related_task_id, goal_digest, plan_status, status,
		outcome_summary, verification_state, verification_refs_json, started_at, created_at, finished_at,
		started_cursor, finished_cursor
		FROM run_work_units WHERE identity_tenant_id=? AND run_id=? ORDER BY sequence`, normalizeTenant(tenantID), runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunWorkUnit
	for rows.Next() {
		unit, err := scanRunWorkUnit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *unit)
	}
	return out, rows.Err()
}

func listRunWorkUnitsTx(ctx context.Context, tx *sql.Tx, tenantID, runID string) ([]RunWorkUnit, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, identity_tenant_id, person_id, workspace_id,
		run_id, sequence, primary_task_id, related_task_id, goal_digest, plan_status, status,
		outcome_summary, verification_state, verification_refs_json, started_at, created_at, finished_at,
		started_cursor, finished_cursor
		FROM run_work_units WHERE identity_tenant_id=? AND run_id=? ORDER BY sequence`, tenantID, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunWorkUnit
	for rows.Next() {
		unit, err := scanRunWorkUnit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *unit)
	}
	return out, rows.Err()
}

func (s *Store) CurrentRunWorkUnit(ctx context.Context, tenantID, runID string) (*RunWorkUnit, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id, identity_tenant_id, person_id, workspace_id,
		run_id, sequence, primary_task_id, related_task_id, goal_digest, plan_status, status,
		outcome_summary, verification_state, verification_refs_json, started_at, created_at, finished_at,
		started_cursor, finished_cursor
		FROM run_work_units WHERE identity_tenant_id=? AND run_id=? AND status IN ('pending','active')
		ORDER BY CASE WHEN plan_status='in_progress' THEN 0 WHEN status='active' THEN 1 ELSE 2 END, sequence LIMIT 1`,
		normalizeTenant(tenantID), runID)
	unit, err := scanRunWorkUnit(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return unit, err
}

func scanRunWorkUnit(row skillLifecycleScanner) (*RunWorkUnit, error) {
	var unit RunWorkUnit
	var refs string
	var created int64
	var started, finished sql.NullInt64
	if err := row.Scan(&unit.ID, &unit.IdentityTenantID, &unit.PersonID, &unit.WorkspaceID,
		&unit.RunID, &unit.Sequence, &unit.PrimaryTaskID, &unit.RelatedTaskID, &unit.GoalDigest,
		&unit.PlanStatus, &unit.Status, &unit.OutcomeSummary, &unit.VerificationState, &refs,
		&started, &created, &finished, &unit.StartedCursor, &unit.FinishedCursor); err != nil {
		return nil, err
	}
	unit.VerificationRefs = json.RawMessage(refs)
	unit.CreatedAt = time.Unix(created, 0)
	if started.Valid {
		at := time.Unix(started.Int64, 0)
		unit.StartedAt = &at
	}
	if finished.Valid {
		at := time.Unix(finished.Int64, 0)
		unit.FinishedAt = &at
	}
	return &unit, nil
}
