package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"selfmind/internal/verification"
)

// Adoption records Main's explicit association, not a new execution. Source
// identity, original cursor and observed process facts are re-read on every
// projection. Historical unversioned ordinary output never gains this ability.
type observationAdoption struct {
	Version      int    `json:"version"`
	SourceCursor int64  `json:"source_cursor"`
	SourceCallID string `json:"source_call_id"`
	StepID       string `json:"step_id"`
	Criterion    string `json:"criterion"`
}

func observationCheckTx(ctx context.Context, tx *sql.Tx, runID string, adoption observationAdoption) (verification.Check, error) {
	var raw string
	if adoption.Version != 1 && adoption.Version != 2 {
		return verification.Check{}, fmt.Errorf("unsupported observation adoption")
	}
	if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM task_events WHERE run_id=? AND cursor=? AND type='evidence.recorded'`, runID, adoption.SourceCursor).Scan(&raw); err != nil {
		return verification.Check{}, err
	}
	var payload struct {
		Evidence workUnitEvidence `json:"evidence"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil {
		return verification.Check{}, fmt.Errorf("observation source is unreadable")
	}
	fact := payload.Evidence
	if fact.Version != 1 || fact.ToolCallID != adoption.SourceCallID || fact.Invoked == nil || !*fact.Invoked || fact.FinishedAt < fact.StartedAt || fact.StartedAt <= 0 {
		return verification.Check{}, fmt.Errorf("observation has no supported runtime provenance")
	}
	binding := &verification.Binding{Version: 3, StepID: adoption.StepID, Criterion: adoption.Criterion, Target: adoption.StepID}
	check := verification.Check{ToolCallID: fact.ToolCallID, Binding: binding, Status: fact.Status, StartedAt: fact.StartedAt, FinishedAt: fact.FinishedAt, Invoked: fact.Invoked, EffectState: fact.EffectState}
	switch {
	case fact.Kind == "command" && fact.ToolName == "terminal" && fact.Command != nil && fact.Process != nil && fact.Process.Started && fact.Process.ExitCode != nil:
		check.Command, check.CWD, check.Kind = fact.Command.Command, fact.Command.CWD, fact.Command.Kind
		check.ExitCode = *fact.Process.ExitCode
		check.ProcessStarted = &fact.Process.Started
		check.NetworkDecision, check.NetworkPermission = fact.Process.NetworkDecision, fact.Process.NetworkPermission
		check.Observation = &verification.Observation{Kind: "command", CWD: check.CWD}
		check = verification.WithDispatchFacts(check, fact.Process.ExitCode)
	case fact.Kind == "observation" && (fact.ToolName == "read_file" || fact.ToolName == "search_files") && fact.Observation != nil && fact.Observation.Kind == "file" && fact.Observation.Target != "" && fact.Status == "succeeded":
		check.Observation = fact.Observation
		// A condition can rely on several separately scoped reads. New
		// associations keep its logical identity separate from physical inputs;
		// old recorded associations retain their original target semantics.
		if adoption.Version == 1 {
			binding.Target = fact.Observation.Target
		}
		binding.LocalDependencies = fact.Observation.LocalDependencies
		binding.ResolvedLocalDependencies = fact.Observation.ResolvedLocalDependencies
		binding.UnresolvedLocalDependencies = fact.Observation.UnresolvedLocalDependencies
		check.CWD = fact.Observation.CWD
	default:
		return verification.Check{}, fmt.Errorf("reference %q (%s) lacks a confirmed command result or file read; use the exact tool_call_id of a successful read_file/search_files item, not a batch or mutation receipt", adoption.SourceCallID, fact.ToolName)
	}
	if fact.EffectState == "unknown" || fact.EffectState == "not_dispatched" {
		return verification.Check{}, fmt.Errorf("unconfirmed observation cannot support a condition")
	}
	return check, nil
}

func adoptCompletionObservationsTx(ctx context.Context, tx *sql.Tx, tenant, person, runID string, plan *RunPlan, findings []verification.Assessment) error {
	if plan == nil {
		return nil
	}
	steps := map[string]RunPlanStep{}
	unitID := ""
	for _, step := range plan.Steps {
		if step.WorkUnitID != "" {
			unitID = step.WorkUnitID
		}
		step.WorkUnitID = unitID
		steps[step.StepID] = step
	}
	var lastCursor int64
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(cursor),0) FROM task_events WHERE run_id=?`, runID).Scan(&lastCursor)
	mutations, _, _ := workUnitVerificationChecksTx(ctx, tx, runID, 0, lastCursor)
	for i := range findings {
		finding := &findings[i]
		if len(finding.EvidenceRefs) == 0 {
			if finding.StepID != "" && finding.Result == "met" {
				if step, exists := steps[finding.StepID]; exists {
					if allVerRefs := stepAllPassingVerificationRefsTx(ctx, tx, runID, step, mutations, findings, i); len(allVerRefs) > 1 {
						finding.EvidenceRefs = allVerRefs
					}
				}
			}
			continue
		}
		if len(finding.EvidenceRefs) > 8 {
			return &conditionAssessmentInputError{fmt.Errorf("a finding needs at most 8 observation references")}
		}
		step, exists := steps[finding.StepID]
		if !exists {
			if finding.StepID == "" && len(findings) > 1 && len(steps) > 0 {
				var verRefs []string
				var nonVerObs int
				for _, ref := range finding.EvidenceRefs {
					var cursor int64
					var kind string
					if err := tx.QueryRowContext(ctx, `SELECT cursor,COALESCE(json_extract(payload_json,'$.evidence.kind'),'') FROM task_events WHERE run_id=? AND type='evidence.recorded' AND json_extract(payload_json,'$.evidence.tool_call_id')=? ORDER BY cursor DESC LIMIT 1`, runID, ref).Scan(&cursor, &kind); err == nil {
						if kind == "verification" {
							verRefs = append(verRefs, ref)
						} else if kind == "command" || kind == "observation" {
							nonVerObs++
						}
					} else if errors.Is(err, sql.ErrNoRows) {
						nonVerObs++
					}
				}
				if len(verRefs) > 0 && nonVerObs > 0 {
					finding.EvidenceRefs = verRefs
				} else if len(verRefs) == 0 && nonVerObs == len(finding.EvidenceRefs) {
					hasStepPeer := false
					for j, peer := range findings {
						if j != i && peer.Result == "met" && (peer.StepID != "" || len(peer.EvidenceRefs) > 0) {
							hasStepPeer = true
							break
						}
					}
					if hasStepPeer {
						finding.EvidenceRefs = nil
					}
				}
			}
			continue
		}
		hasVerifyCheck, err := runStepHasCheckTx(ctx, tx, runID, step.StepID)
		if err != nil {
			return err
		}
		var verRefs []string
		var missingRefs []string
		for _, ref := range finding.EvidenceRefs {
			var cursor int64
			var kind string
			err := tx.QueryRowContext(ctx, `SELECT cursor,COALESCE(json_extract(payload_json,'$.evidence.kind'),'') FROM task_events WHERE run_id=? AND type='evidence.recorded' AND json_extract(payload_json,'$.evidence.tool_call_id')=? ORDER BY cursor DESC LIMIT 1`, runID, ref).Scan(&cursor, &kind)
			if kind == "verification" {
				verRefs = append(verRefs, ref)
			} else if errors.Is(err, sql.ErrNoRows) {
				missingRefs = append(missingRefs, ref)
			}
		}
		if (hasVerifyCheck || step.ReusePriorVerification) && (finding.Result == "not_met" || finding.Result == "unknown") {
			hasMetStepPeer := false
			for j, peer := range findings {
				if j != i && peer.StepID == step.StepID && peer.Result == "met" {
					hasMetStepPeer = true
					break
				}
			}
			if hasMetStepPeer {
				finding.EvidenceRefs = nil
				continue
			}
		}
		if len(verRefs) > 0 {
			if finding.Result == "met" {
				if allVerRefs := stepAllPassingVerificationRefsTx(ctx, tx, runID, step, mutations, findings, i); len(allVerRefs) > len(verRefs) {
					finding.EvidenceRefs = allVerRefs
					continue
				}
			}
			finding.EvidenceRefs = verRefs
			continue
		}
		if (hasVerifyCheck || step.ReusePriorVerification) && len(missingRefs) > 0 {
			finding.EvidenceRefs = missingRefs
			continue
		}
		if hasVerifyCheck || step.ReusePriorVerification {
			for j, peer := range findings {
				if j != i && peer.StepID == step.StepID {
					finding.EvidenceRefs = nil
					break
				}
			}
			if len(finding.EvidenceRefs) == 0 {
				if finding.Result == "met" {
					if allVerRefs := stepAllPassingVerificationRefsTx(ctx, tx, runID, step, mutations, findings, i); len(allVerRefs) > 1 {
						finding.EvidenceRefs = allVerRefs
					}
				}
				continue
			}
		}
		if finding.Result == "not_met" || finding.Result == "unknown" {
			claimedByMetPeer := map[string]bool{}
			for j, peer := range findings {
				if j != i && peer.StepID != step.StepID && peer.Result == "met" {
					for _, ref := range peer.EvidenceRefs {
						claimedByMetPeer[ref] = true
					}
				}
			}
			start, end, winErr := workUnitEvidenceWindowTx(ctx, tx, runID, step.WorkUnitID)
			var filtered []string
			for _, ref := range finding.EvidenceRefs {
				if claimedByMetPeer[ref] {
					continue
				}
				var cursor int64
				var kind string
				if err := tx.QueryRowContext(ctx, `SELECT cursor,COALESCE(json_extract(payload_json,'$.evidence.kind'),'') FROM task_events WHERE run_id=? AND type='evidence.recorded' AND json_extract(payload_json,'$.evidence.tool_call_id')=? ORDER BY cursor DESC LIMIT 1`, runID, ref).Scan(&cursor, &kind); err == nil && kind != "verification" {
					if winErr != nil || cursor <= start || cursor > end {
						continue
					}
				}
				filtered = append(filtered, ref)
			}
			if len(filtered) < len(finding.EvidenceRefs) {
				finding.EvidenceRefs = filtered
				if len(finding.EvidenceRefs) == 0 {
					continue
				}
			}
		}
		if len(finding.EvidenceRefs) >= 1 {
			start, end, err := workUnitEvidenceWindowTx(ctx, tx, runID, step.WorkUnitID)
			if err == nil {
				var freshRefs []string
				for _, ref := range finding.EvidenceRefs {
					var cursor int64
					var kind string
					if err := tx.QueryRowContext(ctx, `SELECT cursor,COALESCE(json_extract(payload_json,'$.evidence.kind'),'') FROM task_events WHERE run_id=? AND type='evidence.recorded' AND json_extract(payload_json,'$.evidence.tool_call_id')=? ORDER BY cursor DESC LIMIT 1`, runID, ref).Scan(&cursor, &kind); err != nil || kind == "verification" || cursor <= start || cursor > end {
						continue
					}
					adoption := observationAdoption{Version: 2, SourceCursor: cursor, SourceCallID: ref, StepID: step.StepID, Criterion: step.SuccessCriteria}
					check, err := observationCheckTx(ctx, tx, runID, adoption)
					if err != nil {
						continue
					}
					if step.VerificationRequired && finding.Result == "met" && (check.Observation.Kind == "file" || check.Status != "succeeded" || check.ExitCode != 0) {
						continue
					}
					if check.StartedAt >= verification.RelevantMutationAt(check, mutations) {
						freshRefs = append(freshRefs, ref)
					}
				}
				if len(freshRefs) > 0 && len(freshRefs) < len(finding.EvidenceRefs) {
					finding.EvidenceRefs = freshRefs
				} else if len(freshRefs) == 0 && (hasVerifyCheck || step.ReusePriorVerification || (!step.VerificationRequired && finding.Result == "met" && len(findings) > 1)) {
					hasMetPeer := hasVerifyCheck || step.ReusePriorVerification
					for j, peer := range findings {
						if j != i && peer.StepID != step.StepID && peer.Result == "met" && (peer.StepID != "" || len(peer.EvidenceRefs) > 0) {
							hasMetPeer = true
							break
						}
					}
					if hasMetPeer {
						finding.EvidenceRefs = nil
						if finding.Result == "met" {
							if allVerRefs := stepAllPassingVerificationRefsTx(ctx, tx, runID, step, mutations, findings, i); len(allVerRefs) > 1 {
								finding.EvidenceRefs = allVerRefs
							}
						}
						continue
					}
				}
			}
		}
		for _, ref := range finding.EvidenceRefs {
			var cursor int64
			var kind string
			err := tx.QueryRowContext(ctx, `SELECT cursor,COALESCE(json_extract(payload_json,'$.evidence.kind'),'') FROM task_events WHERE run_id=? AND type='evidence.recorded' AND json_extract(payload_json,'$.evidence.tool_call_id')=? ORDER BY cursor DESC LIMIT 1`, runID, ref).Scan(&cursor, &kind)
			if errors.Is(err, sql.ErrNoRows) || kind == "verification" {
				continue
			}
			if err != nil {
				return err
			}
			start, end, err := workUnitEvidenceWindowTx(ctx, tx, runID, step.WorkUnitID)
			if err != nil {
				return err
			}
			if cursor <= start || cursor > end {
				return &conditionAssessmentInputError{fmt.Errorf("observation %q is outside this step's frozen evidence window", ref)}
			}
			adoption := observationAdoption{Version: 2, SourceCursor: cursor, SourceCallID: ref, StepID: step.StepID, Criterion: step.SuccessCriteria}
			check, err := observationCheckTx(ctx, tx, runID, adoption)
			if err != nil {
				return &conditionAssessmentInputError{err}
			}
			if step.VerificationRequired && finding.Result == "met" && (check.Observation.Kind == "file" || check.Status != "succeeded" || check.ExitCode != 0) {
				return &conditionAssessmentInputError{fmt.Errorf("step %q requires a successful executed check; this observation cannot prove it", step.StepID)}
			}
			key := fmt.Sprintf("observation:%s:%d:%s", runID, cursor, step.StepID)
			var existing string
			err = tx.QueryRowContext(ctx, `SELECT payload_json FROM task_events WHERE run_id=? AND idempotency_key=?`, runID, key).Scan(&existing)
			raw, _ := json.Marshal(adoption)
			if err == nil {
				if existing != string(raw) {
					return &conditionAssessmentInputError{fmt.Errorf("observation %q is already bound under another criterion", ref)}
				}
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			var thread, channel string
			if err = tx.QueryRowContext(ctx, `SELECT thread_id,channel FROM runs WHERE tenant_id=? AND person_id=? AND id=?`, tenant, person, runID).Scan(&thread, &channel); err != nil {
				return err
			}
			if _, err = insertScopedEventsTx(ctx, tx, tenant, person, runID, thread, channel, []Event{{Type: "evidence.adopted", Payload: raw, IdempotencyKey: key}}); err != nil {
				return err
			}
		}
	}
	return nil
}

// CurrentRunObservationChecks reads accepted associations through the same
// window projection used by Plan and completion. It never adopts on read.
func (s *Store) CurrentRunObservationChecks(ctx context.Context, tenant, runID string) ([]verification.Check, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	plan, err := latestRunPlanTx(ctx, tx, normalizeTenant(tenant), runID)
	if err != nil || plan == nil {
		return nil, err
	}
	checks, _, _, err := conditionEvidenceTx(ctx, tx, normalizeTenant(tenant), runID, plan)
	if err != nil {
		return nil, err
	}
	var adopted []verification.Check
	for _, check := range checks {
		if check.Observation != nil {
			adopted = append(adopted, check)
		}
	}
	return adopted, tx.Commit()
}

func stepAllPassingVerificationRefsTx(ctx context.Context, tx *sql.Tx, runID string, step RunPlanStep, mutations []verification.Mutation, findings []verification.Assessment, selfIndex int) []string {
	start, end, err := workUnitEvidenceWindowTx(ctx, tx, runID, step.WorkUnitID)
	if err != nil {
		return nil
	}
	_, bound, err := workUnitVerificationChecksTx(ctx, tx, runID, start, end, step.StepID)
	if err != nil || len(bound) == 0 {
		return nil
	}
	latest := verification.Latest(bound)
	if len(latest) <= 1 || len(latest) > 8 {
		return nil
	}
	refs := make([]string, 0, len(latest))
	refSet := make(map[string]bool, len(latest))
	for _, check := range latest {
		if check.Observation != nil || check.ToolCallID == "" || check.Status != "succeeded" || check.ExitCode != 0 || check.StartedAt < verification.RelevantMutationAt(check, mutations) {
			return nil
		}
		refs = append(refs, check.ToolCallID)
		refSet[check.ToolCallID] = true
	}
	for j, peer := range findings {
		if j == selfIndex {
			continue
		}
		if peer.StepID == step.StepID && (peer.Result == "not_met" || peer.Result == "unknown") {
			return nil
		}
		for _, r := range peer.EvidenceRefs {
			if refSet[r] {
				return nil
			}
		}
	}
	return refs
}

