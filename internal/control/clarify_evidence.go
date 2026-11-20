package control

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"selfmind/internal/executionenv"
)

// RunAnsweredClarifications reads only the exact owned execution lineage.
// Omitted answers or an incomplete ancestry remain explicit to approval callers.
func (s *Store) RunAnsweredClarifications(ctx context.Context, tenant, person, runID string, limit int) ([]ClarifyRequest, bool, error) {
	if limit < 1 || limit > 8 {
		return nil, true, fmt.Errorf("clarification evidence limit must be 1–8")
	}
	root, err := s.GetRun(ctx, tenant, runID)
	if err != nil {
		return nil, true, err
	}
	if root == nil || root.PersonID != person {
		return nil, true, fmt.Errorf("clarification evidence Run is unavailable")
	}
	var ids []string
	seen := map[string]bool{}
	current := root
	incomplete := false
	for current != nil {
		if current.PersonID != person || current.WorkspaceID != root.WorkspaceID || !executionenv.EqualRootBindings(current.ExecutionRoots, root.ExecutionRoots) {
			break
		}
		if seen[current.ID] || len(ids) == 8 {
			incomplete = true
			break
		}
		seen[current.ID] = true
		ids = append(ids, current.ID)
		if current.ResumesRunID == "" {
			break
		}
		current, err = s.GetRun(ctx, tenant, current.ResumesRunID)
		if err != nil {
			return nil, true, err
		}
		if current == nil {
			incomplete = true
		}
	}
	args := []interface{}{normalizeTenant(tenant), person}
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, `SELECT `+clarifySelectColumns+` FROM clarify_requests WHERE tenant_id=? AND person_id=? AND run_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`) AND status='answered' ORDER BY updated_at DESC,rowid DESC LIMIT ?`, args...)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	var out []ClarifyRequest
	for rows.Next() {
		q, err := scanClarifyRequest(rows)
		if err != nil {
			return nil, true, err
		}
		out = append(out, q)
	}
	if err := rows.Err(); err != nil {
		return nil, true, err
	}
	if err := rows.Close(); err != nil {
		return nil, true, err
	}
	if len(out) > limit {
		out = out[:limit]
		incomplete = true
	}
	if len(out) == 0 {
		return out, incomplete, nil
	}
	// updated_at has one-second precision and rowid is question creation order.
	// Only the owned answer events can establish which answer came later.
	eventArgs := []interface{}{normalizeTenant(tenant), person}
	for _, id := range ids {
		eventArgs = append(eventArgs, id)
	}
	for _, q := range out {
		eventArgs = append(eventArgs, q.ID)
	}
	events, err := s.db.QueryContext(ctx, `SELECT json_extract(e.payload_json,'$.clarify_id'),MAX(e.cursor) FROM task_events e JOIN runs r ON r.id=e.run_id
	 WHERE r.tenant_id=? AND r.person_id=? AND e.type='clarify.answered'
	 AND e.run_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)
	 AND json_extract(e.payload_json,'$.clarify_id') IN (`+strings.TrimSuffix(strings.Repeat("?,", len(out)), ",")+`)
	 GROUP BY json_extract(e.payload_json,'$.clarify_id')`, eventArgs...)
	if err != nil {
		return nil, true, err
	}
	defer events.Close()
	cursors := make(map[string]int64, len(out))
	for events.Next() {
		var id string
		var cursor int64
		if err := events.Scan(&id, &cursor); err != nil {
			return nil, true, err
		}
		cursors[id] = cursor
	}
	if err := events.Err(); err != nil {
		return nil, true, err
	}
	for _, q := range out {
		if cursors[q.ID] <= 0 {
			incomplete = true
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return cursors[out[i].ID] < cursors[out[j].ID] })
	return out, incomplete, nil
}
