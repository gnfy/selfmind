package control

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// ErrWorkKeyMismatch reports that the current turn's deterministic work key
// conflicts with the target run's work key, so continuing/resuming the target
// run would hijack a different ticket/issue.
var ErrWorkKeyMismatch = errors.New("work key mismatch between current request and continuation target")

// taskWorkKeyPattern extracts deterministic issue/ticket identifiers such as
// PROJ-123 or RUQX-1617.
var taskWorkKeyPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9]{1,9}-\d{1,6})\b`)

var nonTicketWorkKeyPrefixes = map[string]struct{}{
	"UTF":   {},
	"SHA":   {},
	"AES":   {},
	"RSA":   {},
	"ISO":   {},
	"RFC":   {},
	"HTTP":  {},
	"TLS":   {},
	"IPV":   {},
	"GPT":   {},
	"GLM":   {},
	"ARM":   {},
	"X86":   {},
	"WIN":   {},
	"MAC":   {},
	"EAST":  {},
	"WEST":  {},
	"NORTH": {},
	"SOUTH": {},
	"RUN":   {},
	"STEP":  {},
	"PART":  {},
	"LINE":  {},
	"PAGE":  {},
	"PORT":  {},
	"EXIT":  {},
	"CODE":  {},
}

func isChainDelimiter(b byte) bool {
	return b == '-' || b == '_' || b == '.'
}

// TaskWorkKeys extracts normalized uppercase ticket/issue keys from text while
// ignoring compound technical tokens like us-east-1, v1-alpha-2, or UTF-8.
func TaskWorkKeys(values ...string) map[string]struct{} {
	keys := make(map[string]struct{})
	for _, value := range values {
		indices := taskWorkKeyPattern.FindAllStringSubmatchIndex(value, -1)
		for _, idx := range indices {
			if len(idx) < 4 {
				continue
			}
			start, end := idx[0], idx[1]
			if start > 0 && isChainDelimiter(value[start-1]) {
				continue
			}
			if end < len(value) && isChainDelimiter(value[end]) {
				continue
			}
			token := strings.ToUpper(value[start:end])
			dash := strings.IndexByte(token, '-')
			if dash <= 0 {
				continue
			}
			prefix := token[:dash]
			if _, excluded := nonTicketWorkKeyPrefixes[prefix]; excluded {
				continue
			}
			keys[token] = struct{}{}
		}
	}
	return keys
}

// UniqueTaskWorkKey returns a key only when the evidence names exactly one.
// Ambiguous multi-ticket turns remain under model/human governance.
func UniqueTaskWorkKey(values ...string) string {
	keys := TaskWorkKeys(values...)
	if len(keys) != 1 {
		return ""
	}
	for key := range keys {
		return key
	}
	return ""
}

// RunWorkKey derives the deterministic single work key associated with a Run
// by inspecting its input summary, work units, latest plan, resume lineage,
// and parent task title.
func (s *Store) RunWorkKey(ctx context.Context, tenantID, runID string) string {
	if s == nil || s.db == nil {
		return ""
	}
	tenantID = normalizeTenant(tenantID)
	currentID := strings.TrimSpace(runID)
	if currentID == "" {
		return ""
	}
	visited := make(map[string]struct{}, 8)
	var rootTaskID string
	for hop := 0; hop < 8 && currentID != ""; hop++ {
		if _, seen := visited[currentID]; seen {
			break
		}
		visited[currentID] = struct{}{}
		run, err := s.GetRun(ctx, tenantID, currentID)
		if err != nil || run == nil {
			break
		}
		if rootTaskID == "" {
			rootTaskID = strings.TrimSpace(run.TaskID)
		}
		if key := UniqueTaskWorkKey(run.WorkKey); key != "" {
			return key
		}
		if !s.isClarifyOptionSummary(ctx, tenantID, run) {
			if key := UniqueTaskWorkKey(run.InputSummary); key != "" {
				return key
			}
		}
		if unit, err := s.CurrentRunWorkUnit(ctx, tenantID, currentID); err == nil && unit != nil {
			if key := UniqueTaskWorkKey(unit.GoalDigest); key != "" {
				return key
			}
		}
		if units, err := s.ListRunWorkUnits(ctx, tenantID, currentID); err == nil {
			for i := len(units) - 1; i >= 0; i-- {
				if key := UniqueTaskWorkKey(units[i].GoalDigest); key != "" {
					return key
				}
			}
		}
		if plan, err := s.LatestRunPlan(ctx, tenantID, currentID); err == nil && plan != nil {
			steps := make([]string, 0, len(plan.Steps))
			for _, step := range plan.Steps {
				steps = append(steps, step.Step)
			}
			if key := UniqueTaskWorkKey(steps...); key != "" {
				return key
			}
		}
		currentID = strings.TrimSpace(run.ResumesRunID)
	}
	if rootTaskID != "" {
		if task, err := s.GetTask(ctx, tenantID, rootTaskID); err == nil && task != nil {
			if key := UniqueTaskWorkKey(task.Title); key != "" {
				return key
			}
		}
	}
	return ""
}

// CheckContinuationWorkKeyConflict checks whether resuming targetRunID from
// sourceRunID would cross distinct deterministic work keys (e.g. current turn
// asks for RUQX-1617 while targetRunID belongs to RUQX-1601).
func (s *Store) CheckContinuationWorkKeyConflict(ctx context.Context, tenantID, sourceRunID, targetRunID string) (sourceKey, targetKey string, conflict bool) {
	if s == nil || s.db == nil {
		return "", "", false
	}
	tenantID = normalizeTenant(tenantID)
	sourceRunID = strings.TrimSpace(sourceRunID)
	targetRunID = strings.TrimSpace(targetRunID)
	if sourceRunID == "" || targetRunID == "" || sourceRunID == targetRunID {
		return "", "", false
	}
	if sourceRun, err := s.GetRun(ctx, tenantID, sourceRunID); err == nil && sourceRun != nil {
		if !s.isClarifyOptionSummary(ctx, tenantID, sourceRun) {
			sourceKey = UniqueTaskWorkKey(sourceRun.InputSummary)
		}
	}
	if sourceKey == "" {
		sourceKey = s.RunWorkKey(ctx, tenantID, sourceRunID)
	}
	targetKey = s.RunWorkKey(ctx, tenantID, targetRunID)
	if sourceKey != "" && targetKey != "" && !strings.EqualFold(sourceKey, targetKey) {
		return sourceKey, targetKey, true
	}
	return sourceKey, targetKey, false
}

// isClarifyOptionSummary reports whether a continuation Run's InputSummary matches
// an assistant-authored option label on a clarify_requests row from its parent Run.
// Assistant option labels may cite precedent tickets (e.g. "按 RUQX-1679 先例...")
// and must never overwrite the parent Run's deterministic work key.
func (s *Store) isClarifyOptionSummary(ctx context.Context, tenantID string, run *Run) bool {
	if s == nil || s.db == nil || run == nil {
		return false
	}
	parentID := strings.TrimSpace(run.ResumesRunID)
	summary := strings.TrimSpace(run.InputSummary)
	if parentID == "" || summary == "" {
		return false
	}
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(options_json, '[]') FROM clarify_requests WHERE tenant_id = ? AND run_id = ?`, normalizeTenant(tenantID), parentID)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		for _, opt := range ClarifyChoices(json.RawMessage(raw)) {
			if strings.TrimSpace(opt) == summary {
				return true
			}
		}
	}
	return false
}
