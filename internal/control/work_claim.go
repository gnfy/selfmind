package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"selfmind/internal/executionenv"
)

// ErrContinuationDomainMismatch reports that the interaction Run and the
// selected parent Run do not share one frozen execution domain (workspace and
// execution roots). Execution authority never changes in place, so the caller
// must continue through a transfer child instead.
var ErrContinuationDomainMismatch = errors.New("interaction and parent runs are in different execution domains")

// ErrResumeCheckpointRequired reports that the parent Run stopped inside an
// unfinished loop checkpoint. Only a fresh child kernel can restore that
// checkpoint, so the continuation must be a transfer child.
var ErrResumeCheckpointRequired = errors.New("parent run requires checkpoint restoration in a fresh run")

// ClaimInteractionContinuation turns a still-running, effect-free interaction
// Run into the direct child of one exact historical Run when both already share
// the same frozen execution domain. It runs at work_select time so the same
// Main turn continues the selected work: parent ownership, run/thread
// re-pointing, dependent rows, blocker settlement, and placeholder cleanup
// commit together. A domain or checkpoint mismatch is reported with a typed
// error and the caller creates a transfer child instead.
func (s *Store) ClaimInteractionContinuation(ctx context.Context, tenantID, personID, sourceRunID, resumesRunID string) (*Run, error) {
	return s.continuationClaimWithRetry(ctx, tenantID, personID, sourceRunID, resumesRunID, false)
}

// RetargetInteractionContinuation moves a running interaction that already
// claimed one parent in this turn onto a different same-domain parent. It is
// the pre-effect correction path; the caller has verified the run produced no
// material effect. The previous parent becomes unclaimed again because the
// edge lives on the child, and the run's dependent rows follow it.
func (s *Store) RetargetInteractionContinuation(ctx context.Context, tenantID, personID, runID, newResumesRunID string) (*Run, error) {
	return s.continuationClaimWithRetry(ctx, tenantID, personID, runID, newResumesRunID, true)
}

func (s *Store) continuationClaimWithRetry(ctx context.Context, tenantID, personID, sourceRunID, resumesRunID string, retarget bool) (*Run, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("control store is unavailable")
	}
	tenantID = normalizeTenant(tenantID)
	personID = strings.TrimSpace(personID)
	sourceRunID = strings.TrimSpace(sourceRunID)
	resumesRunID = strings.TrimSpace(resumesRunID)
	if personID == "" || sourceRunID == "" || resumesRunID == "" || sourceRunID == resumesRunID {
		return nil, fmt.Errorf("person, interaction run, and distinct parent run are required")
	}
	srcKey, dstKey, conflict := s.CheckContinuationWorkKeyConflict(ctx, tenantID, sourceRunID, resumesRunID)
	if conflict {
		return nil, fmt.Errorf("%w: current run targets %s while continuation target %s belongs to %s", ErrWorkKeyMismatch, srcKey, resumesRunID, dstKey)
	}
	inheritedWorkKey := strings.ToUpper(strings.TrimSpace(dstKey))
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = s.claimInteractionContinuationOnce(ctx, tenantID, personID, sourceRunID, resumesRunID, inheritedWorkKey, retarget)
		if err == nil {
			return s.GetRun(ctx, tenantID, sourceRunID)
		}
		if !isSQLiteBusy(err) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(25*(attempt+1)) * time.Millisecond):
		}
	}
	return nil, err
}

type continuationRunDomain struct {
	threadID, personID, workspaceID, rootsJSON, status, parentID string
}

func loadContinuationRunDomainTx(ctx context.Context, tx *sql.Tx, tenantID, runID string) (continuationRunDomain, error) {
	var domain continuationRunDomain
	err := tx.QueryRowContext(ctx, `SELECT thread_id, person_id, COALESCE(workspace_id, ''),
		COALESCE(execution_roots_json, '[]'), status, COALESCE(resumes_run_id, '')
		FROM runs WHERE tenant_id = ? AND id = ?`, tenantID, runID).
		Scan(&domain.threadID, &domain.personID, &domain.workspaceID, &domain.rootsJSON, &domain.status, &domain.parentID)
	return domain, err
}

func (s *Store) claimInteractionContinuationOnce(ctx context.Context, tenantID, personID, sourceRunID, resumesRunID, inheritedWorkKey string, retarget bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	source, err := loadContinuationRunDomainTx(ctx, tx, tenantID, sourceRunID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("interaction run not found")
	}
	if err != nil {
		return err
	}
	parent, err := loadContinuationRunDomainTx(ctx, tx, tenantID, resumesRunID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("parent run not found")
	}
	if err != nil {
		return err
	}
	if source.personID != personID || parent.personID != personID {
		return fmt.Errorf("runs are unavailable for the current person")
	}
	if source.status != "running" {
		return fmt.Errorf("interaction run is no longer eligible for a direct continuation claim")
	}
	if retarget {
		if source.parentID == "" || source.parentID == resumesRunID {
			return fmt.Errorf("interaction run has no different parent to correct")
		}
	} else if source.parentID != "" {
		return fmt.Errorf("interaction run is no longer eligible for a direct continuation claim")
	}
	var sourceRoots, parentRoots []executionenv.RootBinding
	if json.Unmarshal([]byte(source.rootsJSON), &sourceRoots) != nil || json.Unmarshal([]byte(parent.rootsJSON), &parentRoots) != nil ||
		source.workspaceID != parent.workspaceID || !reflect.DeepEqual(sourceRoots, parentRoots) {
		return ErrContinuationDomainMismatch
	}
	var checkpointCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM loop_checkpoints
		WHERE tenant_id = ? AND run_id = ? AND outcome <> 'complete_turn'`, tenantID, resumesRunID).Scan(&checkpointCount); err != nil {
		return err
	}
	if checkpointCount > 0 {
		return ErrResumeCheckpointRequired
	}
	var pendingClarifyCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM clarify_requests
		WHERE tenant_id = ? AND person_id = ? AND run_id = ? AND status = 'pending'`, tenantID, personID, resumesRunID).Scan(&pendingClarifyCount); err != nil {
		return err
	}
	if pendingClarifyCount > 0 {
		return ErrResumeCheckpointRequired
	}
	if !retarget {
		var sourceRunCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE tenant_id = ? AND thread_id = ?`, tenantID, source.threadID).Scan(&sourceRunCount); err != nil {
			return err
		}
		if sourceRunCount != 1 {
			return fmt.Errorf("direct continuation requires a single-run interaction thread")
		}
	}
	child := &Run{ID: sourceRunID, TenantID: tenantID, PersonID: personID, TaskID: parent.threadID, ResumesRunID: resumesRunID, WorkKey: inheritedWorkKey}
	if err := validateResumeClaimTx(ctx, tx, child); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE runs SET thread_id = ?, resumes_run_id = ?,
		work_key = CASE WHEN COALESCE(work_key, '') = '' THEN ? ELSE work_key END
		WHERE tenant_id = ? AND person_id = ? AND id = ? AND status = 'running' AND COALESCE(resumes_run_id, '') = ?`,
		parent.threadID, resumesRunID, child.WorkKey, tenantID, personID, sourceRunID, source.parentID)
	if err != nil {
		if strings.Contains(err.Error(), "parent_once") {
			return ErrResumeTargetClaimed
		}
		return err
	}
	if changed, _ := result.RowsAffected(); changed != 1 {
		return fmt.Errorf("interaction run changed before continuation commit")
	}
	if err := moveRunDependentsTx(ctx, tx, tenantID, personID, sourceRunID, source.threadID, parent.threadID); err != nil {
		return err
	}
	if err := resolveOriginRunBlockersTx(ctx, tx, tenantID, parent.threadID, resumesRunID, sourceRunID); err != nil {
		return err
	}
	// A direct claim must establish the same durable child Plan as a queued
	// continuation before this transaction can expose the new parent edge.
	// Retargeting discards only the transient execution identity: the previous
	// plan versions remain audit history while fresh step/work-unit ids prevent
	// evidence from the abandoned parent being attributed to the new one.
	childPlan, err := latestRunPlanTx(ctx, tx, tenantID, sourceRunID)
	if err != nil {
		return err
	}
	if _, err := s.inheritRunPlanTx(ctx, tx, tenantID, sourceRunID, resumesRunID, retarget || childPlan != nil, false); err != nil {
		return err
	}
	now := time.Now().Unix()
	if !retarget && childPlan == nil {
		if err := inheritParentSkillActivationTx(ctx, tx, tenantID, sourceRunID, resumesRunID, now); err != nil {
			return err
		}
	}
	// The person deliberately continued this work: the parent thread is
	// listed work again even if it had been archived, mirroring explicit
	// /resume. Presentation only; execution authority already matched.
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET kind = 'work', visibility = 'listed',
		last_activity_at = ?, updated_at = ? WHERE tenant_id = ? AND person_id = ? AND id = ?`,
		now, now, tenantID, personID, parent.threadID); err != nil {
		return err
	}
	if retarget {
		if _, err := tx.ExecContext(ctx, `UPDATE threads SET updated_at = ? WHERE tenant_id = ? AND person_id = ? AND id = ?`,
			now, tenantID, personID, source.threadID); err != nil {
			return err
		}
		return tx.Commit()
	}
	// The interaction placeholder is empty now. Remove it unless a governed
	// reference still points at it; then keep it as unlisted history.
	if _, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE tenant_id = ? AND person_id = ? AND id = ?
		AND NOT EXISTS (SELECT 1 FROM runs WHERE tenant_id = ? AND thread_id = ?)`,
		tenantID, personID, source.threadID, tenantID, source.threadID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET visibility = 'unlisted', updated_at = ?
		WHERE tenant_id = ? AND person_id = ? AND id = ? AND NOT EXISTS
		(SELECT 1 FROM runs WHERE tenant_id = ? AND thread_id = ?)`,
		now, tenantID, personID, source.threadID, tenantID, source.threadID); err != nil {
		return err
	}
	return tx.Commit()
}

// moveRunDependentsTx re-points every row that belongs to one run from its old
// thread to the thread it now continues. Rows keyed only by thread (channel
// messages of the interaction placeholder) follow on the first claim, when the
// old thread held nothing but this run.
func moveRunDependentsTx(ctx context.Context, tx *sql.Tx, tenantID, personID, runID, oldThreadID, newThreadID string) error {
	updates := []struct {
		query string
		args  []interface{}
	}{
		{`UPDATE task_events SET thread_id = ? WHERE run_id = ?`, []interface{}{newThreadID, runID}},
		{`UPDATE task_artifacts SET thread_id = ? WHERE run_id = ?`, []interface{}{newThreadID, runID}},
		{`UPDATE task_handoffs SET thread_id = ? WHERE run_id = ?`, []interface{}{newThreadID, runID}},
		{`UPDATE loop_checkpoints SET thread_id = ? WHERE tenant_id = ? AND person_id = ? AND run_id = ?`, []interface{}{newThreadID, tenantID, personID, runID}},
		{`UPDATE approval_requests SET thread_id = ? WHERE tenant_id = ? AND person_id = ? AND run_id = ?`, []interface{}{newThreadID, tenantID, personID, runID}},
		{`UPDATE clarify_requests SET thread_id = ? WHERE tenant_id = ? AND person_id = ? AND run_id = ?`, []interface{}{newThreadID, tenantID, personID, runID}},
		{`UPDATE task_blockers SET thread_id = ? WHERE tenant_id = ? AND person_id = ? AND origin_run_id = ?`, []interface{}{newThreadID, tenantID, personID, runID}},
		{`UPDATE steering_mailbox SET thread_id = ? WHERE tenant_id = ? AND person_id = ? AND run_id = ?`, []interface{}{newThreadID, tenantID, personID, runID}},
		{`UPDATE workflow_profiles SET thread_id = ? WHERE tenant_id = ? AND person_id = ? AND run_id = ?`, []interface{}{newThreadID, tenantID, personID, runID}},
		{`UPDATE channel_messages SET thread_id = ? WHERE tenant_id = ? AND person_id = ? AND thread_id = ?
			AND NOT EXISTS (SELECT 1 FROM runs WHERE tenant_id = ? AND thread_id = ? AND id <> ?)`,
			[]interface{}{newThreadID, tenantID, personID, oldThreadID, tenantID, oldThreadID, runID}},
	}
	for _, update := range updates {
		if _, err := tx.ExecContext(ctx, update.query, update.args...); err != nil {
			return err
		}
	}
	for _, table := range []string{"run_work_units", "run_skill_activations"} {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET primary_task_id = ?,
			related_task_id = CASE WHEN related_task_id = ? THEN ? ELSE related_task_id END
			WHERE identity_tenant_id = ? AND run_id = ?`, newThreadID, oldThreadID, newThreadID, tenantID, runID); err != nil {
			return err
		}
	}
	return nil
}

// threadIDForRun returns the thread a run currently belongs to, or "" when the
// run is unknown. Control objects created for a run derive their thread from
// it: a tool scope frozen at run start still names the interaction placeholder
// after a same-domain direct claim moved the run onto the continued thread, and
// an approval, clarification, or watcher filed under that stale id would never
// join the run in Attention.
func (s *Store) threadIDForRun(ctx context.Context, tenantID, runID string) string {
	if s == nil || s.db == nil || strings.TrimSpace(runID) == "" {
		return ""
	}
	var threadID string
	if err := s.db.QueryRowContext(ctx, `SELECT thread_id FROM runs WHERE tenant_id = ? AND id = ?`,
		normalizeTenant(tenantID), strings.TrimSpace(runID)).Scan(&threadID); err != nil {
		return ""
	}
	return strings.TrimSpace(threadID)
}

func inheritableSkillActivationState(act *SkillActivation) bool {
	if act == nil {
		return false
	}
	switch act.State {
	case SkillActivationSelected, SkillActivationActive, SkillActivationParked, SkillActivationCompleted:
		return true
	case SkillActivationFallback:
		return act.FallbackReason == "run ended with status interrupted"
	default:
		return false
	}
}

// LatestInheritableSkillActivation returns the parent run's latest main-lane
// Skill activation eligible for continuation inheritance, walking up the
// resumes_run_id chain when an intermediate run recorded no activation row at
// all, or nil when the latest activation was abandoned/quarantined.
func (s *Store) LatestInheritableSkillActivation(ctx context.Context, tenantID, runID string) (*SkillActivation, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	tenantID = normalizeTenant(tenantID)
	currentRunID := strings.TrimSpace(runID)
	seen := map[string]bool{}
	for hop := 0; hop < 16 && currentRunID != "" && !seen[currentRunID]; hop++ {
		seen[currentRunID] = true
		row := s.db.QueryRowContext(ctx, `SELECT id, identity_tenant_id, control_tenant_id, person_id,
			workspace_id, run_id, sequence, work_unit_id, execution_lane, primary_task_id,
			related_task_id, skill_key, skill_name, version_hash, activation_source, attachment_mode,
			state, fallback_reason, selected_at, finished_at, package_hash, delivery_contract_version,
			delivery_mode, delivered_main, delivered_main_hash, delivered_main_bytes, resource_manifest_json
			FROM run_skill_activations
			WHERE identity_tenant_id = ? AND run_id = ? AND execution_lane = 'main'
			ORDER BY sequence DESC LIMIT 1`, tenantID, currentRunID)
		act, err := scanSkillActivation(row)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if err == nil && act != nil {
			if !inheritableSkillActivationState(act) {
				return nil, nil
			}
			var versionState string
			if err := s.db.QueryRowContext(ctx, `SELECT state FROM skill_versions
				WHERE control_tenant_id = ? AND skill_key = ? AND version_hash = ?`,
				act.ControlTenantID, act.SkillKey, act.VersionHash).Scan(&versionState); err != nil && err != sql.ErrNoRows {
				return nil, err
			}
			if versionState == "quarantined" {
				return nil, nil
			}
			return act, nil
		}
		var parentRunID string
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(resumes_run_id, '') FROM runs WHERE tenant_id = ? AND id = ?`,
			tenantID, currentRunID).Scan(&parentRunID); err != nil {
			break
		}
		currentRunID = strings.TrimSpace(parentRunID)
	}
	return nil, nil
}

// InheritParentSkillActivation copies the parent run's active/parked/completed
// Skill activation onto childRunID's active or pending work unit with
// activation_source="continuation", idempotently returning the child's active
// main-lane Skill activation.
func (s *Store) InheritParentSkillActivation(ctx context.Context, tenantID, childRunID, parentRunID string) (*SkillActivation, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	tenantID = normalizeTenant(tenantID)
	childRunID = strings.TrimSpace(childRunID)
	parentRunID = strings.TrimSpace(parentRunID)
	if childRunID == "" || parentRunID == "" {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := inheritParentSkillActivationTx(ctx, tx, tenantID, childRunID, parentRunID, time.Now().Unix()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	unit, err := s.CurrentRunWorkUnit(ctx, tenantID, childRunID)
	if err != nil || unit == nil {
		return nil, err
	}
	return s.ActiveSkillActivation(ctx, tenantID, childRunID, unit.ID, "main")
}

func inheritParentSkillActivationTx(ctx context.Context, tx *sql.Tx, tenantID, childRunID, parentRunID string, now int64) error {
	var childCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_skill_activations WHERE identity_tenant_id = ? AND run_id = ?`,
		tenantID, childRunID).Scan(&childCount); err != nil {
		return err
	}
	if childCount > 0 {
		return nil
	}
	var parentAct *SkillActivation
	currentRunID := strings.TrimSpace(parentRunID)
	seen := map[string]bool{}
	for hop := 0; hop < 16 && currentRunID != "" && !seen[currentRunID]; hop++ {
		seen[currentRunID] = true
		row := tx.QueryRowContext(ctx, `SELECT id, identity_tenant_id, control_tenant_id, person_id,
			workspace_id, run_id, sequence, work_unit_id, execution_lane, primary_task_id,
			related_task_id, skill_key, skill_name, version_hash, activation_source, attachment_mode,
			state, fallback_reason, selected_at, finished_at, package_hash, delivery_contract_version,
			delivery_mode, delivered_main, delivered_main_hash, delivered_main_bytes, resource_manifest_json
			FROM run_skill_activations
			WHERE identity_tenant_id = ? AND run_id = ? AND execution_lane = 'main'
			ORDER BY sequence DESC LIMIT 1`, tenantID, currentRunID)
		act, err := scanSkillActivation(row)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && act != nil {
			if !inheritableSkillActivationState(act) {
				return nil
			}
			parentAct = act
			break
		}
		var nextParentID string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(resumes_run_id, '') FROM runs WHERE tenant_id = ? AND id = ?`,
			tenantID, currentRunID).Scan(&nextParentID); err != nil {
			break
		}
		currentRunID = strings.TrimSpace(nextParentID)
	}
	if parentAct == nil {
		return nil
	}
	var versionState string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM skill_versions
		WHERE control_tenant_id = ? AND skill_key = ? AND version_hash = ?`,
		parentAct.ControlTenantID, parentAct.SkillKey, parentAct.VersionHash).Scan(&versionState); err != nil && err != sql.ErrNoRows {
		return err
	}
	if versionState == "quarantined" {
		return nil
	}
	unit, err := scanRunWorkUnit(tx.QueryRowContext(ctx, `SELECT id, identity_tenant_id, person_id, workspace_id, run_id, sequence,
		primary_task_id, related_task_id, goal_digest, plan_status, status, outcome_summary,
		verification_state, verification_refs_json, started_at, created_at, finished_at,
		started_cursor, finished_cursor
		FROM run_work_units
		WHERE identity_tenant_id = ? AND run_id = ? AND status IN ('pending', 'active')
		ORDER BY CASE WHEN plan_status = 'in_progress' THEN 0 ELSE 1 END, sequence LIMIT 1`,
		tenantID, childRunID))
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO run_skill_activations
		(id, identity_tenant_id, control_tenant_id, person_id, workspace_id, run_id, sequence,
		 work_unit_id, execution_lane, primary_task_id, related_task_id, skill_key, skill_name,
		 version_hash, package_hash, activation_source, attachment_mode, delivery_contract_version,
		 delivery_mode, delivered_main, delivered_main_hash, delivered_main_bytes, resource_manifest_json,
		 state, selected_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"activation_"+uuid.NewString(), tenantID, parentAct.ControlTenantID, unit.PersonID, unit.WorkspaceID,
		childRunID, 1, unit.ID, "main", unit.PrimaryTaskID, unit.RelatedTaskID, parentAct.SkillKey,
		parentAct.SkillName, parentAct.VersionHash, parentAct.PackageHash, "continuation",
		parentAct.AttachmentMode, parentAct.DeliveryContractVersion, parentAct.DeliveryMode,
		parentAct.DeliveredMain, parentAct.DeliveredMainHash, parentAct.DeliveredMainBytes,
		parentAct.ResourceManifestJSON, SkillActivationActive, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE run_work_units SET status = 'active' WHERE id = ? AND status = 'pending'`, unit.ID)
	return err
}
