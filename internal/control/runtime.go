package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"selfmind/internal/platform/log"
)

type Delivery struct {
	ID             string `json:"id"`
	TenantID       string `json:"tenant_id"`
	PersonID       string `json:"person_id"`
	Platform       string `json:"platform"`
	PlatformUserID string `json:"platform_user_id,omitempty"`
	Channel        string `json:"channel"`
	TaskID         string `json:"task_id,omitempty"`
	RunID          string `json:"run_id,omitempty"`
	Content        string `json:"content"`
	// Kind marks typed outbound messages (e.g. "approval") so platform senders
	// can attach native affordances such as inline buttons; ApprovalID carries
	// the approval the buttons act on. Both survive retry because they are
	// persisted with the row.
	Kind           string     `json:"kind,omitempty"`
	ApprovalID     string     `json:"approval_id,omitempty"`
	ClarifyID      string     `json:"clarify_id,omitempty"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	MaxAttempts    int        `json:"max_attempts"`
	NextAttemptAt  time.Time  `json:"next_attempt_at"`
	LastError      string     `json:"last_error,omitempty"`
	PartIndex      int        `json:"part_index"`
	PartTotal      int        `json:"part_total"`
	IdempotencyKey string     `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	DeliveredAt    *time.Time `json:"delivered_at,omitempty"`
}

type DeliveryPlatformHealth struct {
	Platform       string
	Sent           int
	Unconfirmed    int
	PendingSession int
	Failed         int
	LastActivityAt time.Time
}

// DeliveryEndpointState is the newest durable delivery observation for one
// bound endpoint. It is intentionally small: reachability policy belongs to
// the gateway, while control only exposes the persisted fact it can evaluate.
type DeliveryEndpointState struct {
	Status    string
	UpdatedAt time.Time
}

// LatestDeliveryEndpointState returns the newest outbound state for one
// platform account. A nil result means no delivery has been attempted for the
// endpoint yet.
func (s *Store) LatestDeliveryEndpointState(ctx context.Context, tenantID, personID, platform, platformUserID string) (*DeliveryEndpointState, error) {
	if strings.TrimSpace(personID) == "" || strings.TrimSpace(platform) == "" || strings.TrimSpace(platformUserID) == "" {
		return nil, fmt.Errorf("person, platform, and platform user id are required")
	}
	var state DeliveryEndpointState
	var updatedAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT status, updated_at
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND platform = ? AND platform_user_id = ?
		 ORDER BY updated_at DESC, created_at DESC, rowid DESC LIMIT 1`,
		normalizeTenant(tenantID), personID, platform, platformUserID,
	).Scan(&state.Status, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state.UpdatedAt = time.Unix(updatedAt, 0)
	return &state, nil
}

// ListDeliveredApprovalRoutes returns the endpoint routes on which an approval
// request may have been seen. Resolution delivery uses this to close a stale
// mobile prompt after the person answers somewhere else. Failed/pending rows
// are excluded: they either never reached the person or will be superseded by
// the ordinary pending-state check before a retry can send them.
func (s *Store) ListDeliveredApprovalRoutes(ctx context.Context, tenantID, personID, approvalID string) ([]Delivery, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND approval_id = ? AND kind = 'approval'
		   AND status IN ('sent', 'sent_unconfirmed')
		 ORDER BY created_at ASC, id ASC LIMIT 50`,
		normalizeTenant(tenantID), strings.TrimSpace(personID), strings.TrimSpace(approvalID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		item, scanErr := scanDelivery(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) UpdateRunHeartbeat(ctx context.Context, tenantID, runID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET heartbeat_at = ? WHERE tenant_id = ? AND id = ? AND status = 'running'`,
		time.Now().Unix(), normalizeTenant(tenantID), runID)
	return err
}

func (s *Store) RunCancelRequested(ctx context.Context, tenantID, runID string) (bool, error) {
	var requested int
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(cancel_requested, 0) FROM runs WHERE tenant_id = ? AND id = ?`,
		normalizeTenant(tenantID), runID).Scan(&requested)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return requested != 0, err
}

// ListRunningRuns returns runs still marked 'running' for a tenant, restricted
// to the given person IDs when provided. The eval harness uses it after a case
// to verify every synchronous eval turn actually reached a terminal run status
// before the harness tears down (phantom `running` rows are what polluted real
// control.db files before eval isolation).
func (s *Store) ListRunningRuns(ctx context.Context, tenantID string, personIDs []string) ([]Run, error) {
	query := `SELECT id, thread_id, tenant_id, person_id, COALESCE(workspace_id, ''), channel, COALESCE(input_summary, ''), COALESCE(work_key, ''), status, started_at, COALESCE(execution_roots_json, '[]')
	          FROM runs WHERE tenant_id = ? AND status = 'running'`
	args := []any{normalizeTenant(tenantID)}
	if len(personIDs) > 0 {
		query += ` AND person_id IN (` + placeholders(len(personIDs)) + `)`
		args = append(args, toAnySlice(personIDs)...)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var started int64
		var rootsJSON string
		if err := rows.Scan(&r.ID, &r.TaskID, &r.TenantID, &r.PersonID, &r.WorkspaceID, &r.Channel, &r.InputSummary, &r.WorkKey, &r.Status, &started, &rootsJSON); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(rootsJSON), &r.ExecutionRoots); err != nil {
			return nil, fmt.Errorf("decode running run execution roots: %w", err)
		}
		r.StartedAt = time.Unix(started, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkInterruptedRuns is the stuck-run recovery sweep. It flips every run
// still marked 'running' whose heartbeat (falling back to started_at) is older
// than olderThan to 'interrupted'; olderThan <= 0 means "every running run",
// which is the daemon-boot case: the gateway.lock flock guarantees no other
// process owns this control.db, so any run left 'running' at boot is dead.
// Runs listed in exceptRunIDs are never touched — the periodic in-daemon sweep
// passes the active-run registry so a live run whose heartbeat writer stalls
// (e.g. SQLite contention) can never be killed from under the agent.
//
// Thread has no execution status, so recovery touches only the authoritative
// Run rows. Returns the number of Runs recovered.
func (s *Store) MarkInterruptedRuns(ctx context.Context, olderThan time.Duration, exceptRunIDs ...string) (int, error) {
	cutoff := time.Now().Add(-olderThan).Unix()
	if olderThan <= 0 {
		cutoff = time.Now().Unix()
	}
	query := `SELECT id, thread_id, tenant_id, person_id, execution_class FROM runs
		 WHERE status = 'running' AND COALESCE(heartbeat_at, started_at) <= ?`
	args := []any{cutoff}
	if len(exceptRunIDs) > 0 {
		query += ` AND id NOT IN (` + placeholders(len(exceptRunIDs)) + `)`
		args = append(args, toAnySlice(exceptRunIDs)...)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type row struct {
		runID    string
		taskID   string
		tenantID string
		personID string
		class    string
	}
	var runs []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.runID, &r.taskID, &r.tenantID, &r.personID, &r.class); err != nil {
			return 0, err
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	now := time.Now().Unix()
	// Apply all Run flips in one transaction.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	for _, r := range runs {
		if _, err := tx.ExecContext(ctx,
			`UPDATE runs SET status = 'interrupted', finished_at = ?, last_error = 'gateway restarted before run finished'
			 WHERE tenant_id = ? AND id = ? AND status = 'running'`,
			now, r.tenantID, r.runID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	// Events are best-effort observability; append them after the state is
	// durably committed and log (rather than swallow) any failure.
	for _, r := range runs {
		if r.class == "coordination" {
			// The pending choice retains the original message. A crashed
			// tool-free judgment has no work effect to resume or notify.
			continue
		}
		outcome := map[string]interface{}{
			"status":            "interrupted",
			"completion_reason": "daemon_recovery",
			"resumable":         true,
			"summary":           "Interrupted by gateway restart.",
			"next_steps":        []string{"Reply \"continue\" to resume from durable history."},
		}
		payload, _ := json.Marshal(map[string]interface{}{
			"reason":  "gateway restarted before run finished",
			"outcome": outcome,
		})
		if _, err := s.AppendEvent(ctx, Event{
			TaskID:     r.taskID,
			RunID:      r.runID,
			Type:       "run.interrupted",
			Visibility: "task",
			Payload:    payload,
		}); err != nil {
			log.Warn("failed to append run.interrupted event", "task_id", r.taskID, "run_id", r.runID, "error", err)
		}
	}
	// Approval hygiene rides the same sweep: a pending approval whose run died
	// poisons later approvals (ambiguous bare y/n, ordinals hitting dead
	// requests — observed live). Best-effort; the waiter's own timeout path is
	// the primary cleanup.
	if parked, err := s.ParkOrphanedApprovals(ctx); err != nil {
		log.Warn("failed to park orphaned approvals", "error", err)
	} else if len(parked) > 0 {
		for i := range parked {
			approval := &parked[i]
			if _, eventErr := s.AppendApprovalParkedEvent(ctx, approval, approval.RequestedChannel, "approval waiter was lost during daemon recovery"); eventErr != nil {
				log.Warn("failed to append recovered approval.parked event", "approval_id", approval.ID, "error", eventErr)
			}
		}
		log.Warn("parked orphaned pending approvals", "count", len(parked))
	}
	// Clarify hygiene rides the same sweep for the same reason: a pending
	// question whose run died would keep intercepting the next free-text
	// message as an "answer" to a question nobody is waiting on. Best-effort;
	// the waiter's own timeout path (gatewayClarify) is the primary cleanup.
	if expired, err := s.ExpireOrphanedClarifies(ctx); err != nil {
		log.Warn("failed to expire orphaned clarifies", "error", err)
	} else if expired > 0 {
		log.Warn("expired orphaned pending clarifies", "count", expired)
	}
	return len(runs), nil
}

func (s *Store) ListTaskEvents(ctx context.Context, taskID string, limit int) ([]Event, error) {
	if taskID == "" {
		return nil, fmt.Errorf("task id is required")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT cursor, id, thread_id, COALESCE(run_id, ''), type, visibility, COALESCE(channel, ''),
		        COALESCE(payload_json, '{}'), created_at
		 FROM task_events WHERE thread_id = ? ORDER BY cursor DESC LIMIT ?`,
		taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var payload string
		var created int64
		if err := rows.Scan(&e.Cursor, &e.ID, &e.TaskID, &e.RunID, &e.Type, &e.Visibility, &e.Channel, &payload, &created); err != nil {
			return nil, err
		}
		e.Payload = json.RawMessage(payload)
		e.CreatedAt = time.Unix(created, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListTaskEventsAfter pages one task's events in append order, starting after
// cursor, so a reader can see every event of a long run.
func (s *Store) ListTaskEventsAfter(ctx context.Context, taskID string, cursor int64, limit int) ([]Event, error) {
	if taskID == "" {
		return nil, fmt.Errorf("task id is required")
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT cursor, id, thread_id, COALESCE(run_id, ''), type, visibility, COALESCE(channel, ''),
		        COALESCE(payload_json, '{}'), created_at
		 FROM task_events WHERE thread_id = ? AND cursor > ? ORDER BY cursor ASC LIMIT ?`,
		taskID, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var payload string
		var created int64
		if err := rows.Scan(&e.Cursor, &e.ID, &e.TaskID, &e.RunID, &e.Type, &e.Visibility, &e.Channel, &payload, &created); err != nil {
			return nil, err
		}
		e.Payload = json.RawMessage(payload)
		e.CreatedAt = time.Unix(created, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// LatestPersonEventCursor returns the durable append cursor visible to one
// person. The explicit daemon-wide sequence is never reused by cleanup or
// VACUUM, so it is suitable for SSE Last-Event-ID across daemon restarts.
// Event ownership is derived from the RUN, not the Thread. task_events carries
// no tenant or person column, so ownership used to come from a JOIN on threads
// — which made a display grouping decide whose events these are, and would make
// a thread-less run's events ownerless. The run owns tenant and person
// directly. The threads leg stays as a fallback for historical rows written
// before events carried a run id; both legs are LEFT joins so neither can drop
// an event that the other can attribute.
func (s *Store) LatestPersonEventCursor(ctx context.Context, tenantID, personID string) (int64, error) {
	var cursor int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(e.cursor), 0)
		 FROM task_events e
		 LEFT JOIN runs r ON r.id = e.run_id
		 LEFT JOIN threads t ON t.id = e.thread_id
		 WHERE COALESCE(r.tenant_id, t.tenant_id) = ? AND COALESCE(r.person_id, t.person_id) = ?`,
		normalizeTenant(tenantID), personID,
	).Scan(&cursor)
	return cursor, err
}

// ListPersonEventsAfter replays durable events across all of a person's task
// labels in append order. Labels are presentation metadata, not event-stream
// boundaries, so a CLI attached to the person sees the same run regardless of
// a post-run relabel.
func (s *Store) ListPersonEventsAfter(ctx context.Context, tenantID, personID string, cursor int64, limit int) ([]Event, error) {
	if strings.TrimSpace(personID) == "" {
		return nil, fmt.Errorf("person id is required")
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT e.cursor, e.id, e.thread_id, COALESCE(e.run_id, ''), e.type, e.visibility,
		        COALESCE(e.channel, ''), COALESCE(e.payload_json, '{}'), e.created_at,
		        COALESCE(r.tenant_id, t.tenant_id), COALESCE(r.person_id, t.person_id)
		 FROM task_events e
		 LEFT JOIN runs r ON r.id = e.run_id
		 LEFT JOIN threads t ON t.id = e.thread_id
		 WHERE COALESCE(r.tenant_id, t.tenant_id) = ? AND COALESCE(r.person_id, t.person_id) = ?
		   AND e.cursor > ?
		 ORDER BY e.cursor ASC LIMIT ?`,
		normalizeTenant(tenantID), personID, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var payload string
		var created int64
		if err := rows.Scan(&e.Cursor, &e.ID, &e.TaskID, &e.RunID, &e.Type, &e.Visibility,
			&e.Channel, &payload, &created, &e.TenantID, &e.PersonID); err != nil {
			return nil, err
		}
		e.Payload = json.RawMessage(payload)
		e.CreatedAt = time.Unix(created, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) EnqueueDelivery(ctx context.Context, d Delivery) (*Delivery, error) {
	return enqueueDelivery(ctx, s.db, d)
}

func enqueueDelivery(ctx context.Context, db deliveryWriter, d Delivery) (*Delivery, error) {
	now := time.Now()
	if d.TenantID == "" {
		d.TenantID = DefaultTenantID
	}
	d.TenantID = normalizeTenant(d.TenantID)
	d.Platform = normalizeName(d.Platform, "webhook")
	d.Channel = normalizeName(d.Channel, d.Platform)
	if d.PersonID == "" {
		return nil, fmt.Errorf("person id is required")
	}
	if d.Content == "" {
		return nil, fmt.Errorf("delivery content is required")
	}
	if d.ID == "" {
		d.ID = "out_" + uuid.NewString()
	}
	if d.Status == "" {
		d.Status = "pending"
	}
	if d.MaxAttempts <= 0 {
		d.MaxAttempts = 3
	}
	if d.PartIndex <= 0 {
		d.PartIndex = 1
	}
	if d.PartTotal <= 0 {
		d.PartTotal = 1
	}
	if d.NextAttemptAt.IsZero() {
		d.NextAttemptAt = now
	}
	d.CreatedAt = now
	d.UpdatedAt = now
	result, err := db.ExecContext(ctx,
		`INSERT OR IGNORE INTO outbound_messages
		   (id, tenant_id, person_id, platform, platform_user_id, channel, thread_id, run_id, content, kind, approval_id, clarify_id, status, attempts, max_attempts,
		    next_attempt_at, last_error, part_index, part_total, idempotency_key, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
		d.ID, d.TenantID, d.PersonID, d.Platform, d.PlatformUserID, d.Channel, d.TaskID, d.RunID, d.Content, d.Kind, d.ApprovalID, d.ClarifyID, d.Status, d.Attempts,
		d.MaxAttempts, d.NextAttemptAt.Unix(), d.LastError, d.PartIndex, d.PartTotal, d.IdempotencyKey, d.CreatedAt.Unix(), d.UpdatedAt.Unix())
	if err != nil {
		return nil, err
	}
	if n, _ := result.RowsAffected(); n == 0 && strings.TrimSpace(d.IdempotencyKey) != "" {
		return deliveryByIdempotencyKey(ctx, db, d.TenantID, d.IdempotencyKey)
	}
	return &d, nil
}

// SeedAgedPendingSessionDelivery inserts an outbound row that is already parked
// on a stale IM session and already aged. It exists so the eval harness can
// reproduce an accumulated real backlog through the production schema instead of
// a mock: EnqueueDelivery stamps created_at/updated_at with now by design, and
// the stale-recovery path selects on updated_at, so no composition of the normal
// APIs can express "this result has been undeliverable for weeks".
//
// No daemon path calls this. It writes the same columns the delivery service
// reads, so the recovery, coalescing, and dismissal logic under test is the
// production logic.
func (s *Store) SeedAgedPendingSessionDelivery(ctx context.Context, d Delivery, age time.Duration, reason string) (*Delivery, error) {
	if strings.TrimSpace(d.PersonID) == "" {
		return nil, fmt.Errorf("person id is required")
	}
	if strings.TrimSpace(d.Content) == "" {
		return nil, fmt.Errorf("delivery content is required")
	}
	if age < 0 {
		age = 0
	}
	stamped := time.Now().Add(-age)
	d.TenantID = normalizeTenant(firstNonEmptyDelivery(d.TenantID, DefaultTenantID))
	d.Platform = normalizeName(d.Platform, "webhook")
	d.Channel = normalizeName(d.Channel, d.Platform)
	if d.ID == "" {
		d.ID = "out_" + uuid.NewString()
	}
	if d.Kind == "" {
		d.Kind = "final_result"
	}
	if d.MaxAttempts <= 0 {
		d.MaxAttempts = 3
	}
	d.PartIndex, d.PartTotal = 1, 1
	d.Status = "pending_session"
	d.LastError = strings.TrimSpace(reason)
	d.CreatedAt, d.UpdatedAt, d.NextAttemptAt = stamped, stamped, stamped
	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO outbound_messages
		   (id, tenant_id, person_id, platform, platform_user_id, channel, thread_id, run_id, content, kind, approval_id, clarify_id, status, attempts, max_attempts,
		    next_attempt_at, last_error, part_index, part_total, idempotency_key, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ID, d.TenantID, d.PersonID, d.Platform, d.PlatformUserID, d.Channel, d.TaskID, d.RunID, d.Content, d.Kind, d.ApprovalID, d.ClarifyID, d.Status,
		d.Attempts, d.MaxAttempts, d.NextAttemptAt.Unix(), d.LastError, d.PartIndex, d.PartTotal, d.IdempotencyKey,
		d.CreatedAt.Unix(), d.UpdatedAt.Unix()); err != nil {
		return nil, err
	}
	return &d, nil
}

func firstNonEmptyDelivery(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// DeliveryByIdempotencyKey returns the row that won a durable enqueue race.
// Callers must receive this real ID rather than the discarded candidate ID,
// otherwise status checks report sql.ErrNoRows and recovery loops forever.
func (s *Store) DeliveryByIdempotencyKey(ctx context.Context, tenantID, key string) (*Delivery, error) {
	return deliveryByIdempotencyKey(ctx, s.db, tenantID, key)
}

func deliveryByIdempotencyKey(ctx context.Context, db deliveryWriter, tenantID, key string) (*Delivery, error) {
	row := db.QueryRowContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages WHERE tenant_id = ? AND idempotency_key = ?`,
		normalizeTenant(tenantID), strings.TrimSpace(key))
	d, err := scanDelivery(row)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// PruneOutboundDeliveries removes old terminal delivery history while
// preserving every row that can still be delivered, retried, or recovered
// after an IM session refresh. The recoverable failed predicate intentionally
// mirrors ListCatchUpEligible.
func (s *Store) PruneOutboundDeliveries(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-olderThan).Unix()
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM outbound_messages
		 WHERE updated_at < ?
		   AND (
		     status IN ('sent', 'dismissed', 'superseded')
		     OR (
		       status = 'failed'
		       AND NOT (
		         COALESCE(kind, '') IN ('final_result', 'approval', 'clarify', 'turn_choice', 'external_watch', 'recovery', 'maintenance_health')
		         AND attempts < max_attempts
		         AND (last_error LIKE '%ret=-2%' OR lower(last_error) LIKE '%prepare failed%')
		       )
		     )
		   )`,
		cutoff)
	if err != nil {
		return 0, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM native_im_reply_edges
		WHERE NOT EXISTS (SELECT 1 FROM outbound_messages WHERE id = native_im_reply_edges.outbound_id)`)
	return count, err
}

// A stale send claim has an unknown effect: a dispatcher may have crashed
// after the platform accepted it. It never becomes a blind retry.
const staleSendingSeconds = 120

// RecoverStaleDeliveryClaims exposes interrupted sends for bounded,
// inbound-triggered catch-up. Failed recovery cannot make them claimable.
func (s *Store) RecoverStaleDeliveryClaims(ctx context.Context) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `UPDATE outbound_messages
		SET status='sent_unconfirmed', attempts=attempts+1,
		last_error=CASE WHEN COALESCE(last_error,'')='' THEN 'dispatcher stopped before its send receipt was saved' ELSE last_error END
		WHERE status='sending' AND updated_at<=?`, now-staleSendingSeconds)
	return err
}

func (s *Store) ListDueDeliveries(ctx context.Context, limit int) ([]Delivery, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	now := time.Now().Unix()
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages
		 WHERE status IN ('pending', 'retry') AND next_attempt_at <= ?
		 ORDER BY next_attempt_at ASC, created_at ASC LIMIT ?`,
		now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ClaimDelivery atomically transitions a due delivery to 'sending' so exactly
// one dispatcher — the EnqueueAndTry immediate attempt or the retry poller —
// owns a given attempt. Without this claim the two dispatchers race between
// send and MarkDeliveryAttempt and the recipient gets the message twice
// (observed live: duplicate approval push, attempts=2). Returns false when the
// row is already claimed or no longer due. Even a stale sending row is not
// reclaimable: its effect must be exposed by RecoverStaleDeliveryClaims.
func (s *Store) ClaimDelivery(ctx context.Context, id string) (bool, error) {
	now := time.Now().Unix()
	res, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages SET status = 'sending', updated_at = ?
		 WHERE id = ? AND status IN ('pending', 'retry') AND next_attempt_at <= ?`,
		now, id, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// DeliveryStatus returns the durable transport state after an immediate send.
// Callers use it to distinguish "queued" from "confirmed delivered"; enqueue
// success alone is never evidence that a person received the message.
func (s *Store) DeliveryStatus(ctx context.Context, id string) (string, error) {
	var status string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM outbound_messages WHERE id = ?`, strings.TrimSpace(id)).Scan(&status)
	return status, err
}

// MarkDeliveryFailedPermanent finalizes an undeliverable row (no sender for
// its platform). Terminal: excluded from due/claim scans, surfaced by digests.
func (s *Store) MarkDeliveryFailedPermanent(ctx context.Context, id, reason string) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages SET status = 'failed', last_error = ?, updated_at = ? WHERE id = ?`,
		reason, now, id)
	return err
}

// MarkDeliverySuperseded closes a queued notification whose source request is
// no longer actionable. Unlike failed delivery, this is a healthy terminal
// state: it is excluded from retry, catch-up, and undelivered diagnostics.
func (s *Store) MarkDeliverySuperseded(ctx context.Context, id, reason string) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages
		 SET status = 'superseded', last_error = ?, updated_at = ?
		 WHERE id = ? AND status IN ('pending', 'retry', 'sending', 'sent_unconfirmed', 'pending_session', 'failed')`,
		reason, now, id)
	return err
}

// HasNewerRunOnChannel reports whether the person has started a newer Run on
// the same channel after the given delivery's Run and timestamp.
func (s *Store) HasNewerRunOnChannel(ctx context.Context, tenantID, personID, channel, runID string, since time.Time) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("control store is unavailable")
	}
	tenantID = normalizeTenant(tenantID)
	personID = strings.TrimSpace(personID)
	channel = strings.TrimSpace(channel)
	runID = strings.TrimSpace(runID)
	if personID == "" || channel == "" || runID == "" {
		return false, nil
	}
	var exists int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM runs r
		 WHERE r.tenant_id = ? AND r.person_id = ? AND COALESCE(r.channel, '') = ? AND r.id != ?
		   AND r.started_at >= ?
		   AND (
		     NOT EXISTS (SELECT 1 FROM runs src WHERE src.tenant_id = r.tenant_id AND src.id = ?)
		     OR r.rowid > (SELECT src.rowid FROM runs src WHERE src.tenant_id = r.tenant_id AND src.id = ?)
		   )
		 LIMIT 1`,
		tenantID, personID, channel, runID, since.Unix(), runID, runID,
	).Scan(&exists)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// MarkDeliverySentUnconfirmed records an accepted or uncertain send whose
// receipt is not confirmed. It is terminal for blind retries and distinct
// from 'sent' so the attach digest can list possibly-missed notifications.
func (s *Store) MarkDeliverySentUnconfirmed(ctx context.Context, id string, diagnostic ...string) error {
	reason := ""
	if len(diagnostic) > 0 {
		reason = diagnostic[0]
	}
	now := time.Now()
	_, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages SET status = 'sent_unconfirmed', attempts = attempts + 1, last_error = ?, updated_at = ?, delivered_at = ? WHERE id = ?`,
		reason, now.Unix(), now.Unix(), id)
	return err
}

// MarkDeliveryPendingSession parks a critical notification until the peer's
// next inbound refreshes the platform session. It is excluded from normal
// retry scans; catchup_at is cleared because a prepare failure means the
// platform did not accept the message and a later inbound can retry safely.
func (s *Store) MarkDeliveryPendingSession(ctx context.Context, id, reason string) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages
		 SET status = 'pending_session', attempts = attempts + 1, last_error = ?,
		     catchup_at = 0, updated_at = ?
		 WHERE id = ?`,
		reason, now, id)
	return err
}

// ListCatchUpEligible returns sent_unconfirmed rows eligible for the one-shot
// catch-up re-push that runs when the peer's next inbound refreshes the
// platform session (P0-1, docs/STATUS.md "ACTIVE PLAN"). Eligible = same
// person+platform account+channel, never caught up before (catchup_at empty — the
// at-most-once rail), and fresher than since (stale notices are not re-pushed).
// Oldest first so a capped catch-up replays in original order.
func (s *Store) ListCatchUpEligible(ctx context.Context, tenantID, personID, platform, platformUserID, channel string, since time.Time, limit int) ([]Delivery, error) {
	if personID == "" || platform == "" {
		return nil, fmt.Errorf("person id and platform are required")
	}
	if limit <= 0 || limit > 10 {
		limit = 3
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND platform = ?
		   AND COALESCE(platform_user_id, '') = ? AND channel = ?
		   AND (
		     status = 'sent_unconfirmed'
		     OR (status = 'pending_session' AND attempts < max_attempts)
		     OR (status = 'failed'
		         AND COALESCE(kind, '') IN ('final_result', 'approval', 'clarify', 'turn_choice', 'external_watch', 'recovery', 'maintenance_health')
		         AND attempts < max_attempts
		         AND (last_error LIKE '%ret=-2%' OR lower(last_error) LIKE '%prepare failed%'))
		   )
		   AND COALESCE(catchup_at, 0) = 0 AND updated_at >= ?
		 ORDER BY created_at ASC, rowid ASC LIMIT ?`,
		normalizeTenant(tenantID), personID, platform, strings.TrimSpace(platformUserID), channel, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ClaimDeliveryCatchUp stamps catchup_at on a sent_unconfirmed row, claiming
// its single catch-up re-push. Claim-before-send (like ClaimDelivery): two
// concurrent inbounds both listing the row race here, exactly one wins, and a
// crash after the claim loses at most one re-push — never duplicates one.
func (s *Store) ClaimDeliveryCatchUp(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages SET catchup_at = ?, updated_at = ?, status = 'sending'
		 WHERE id = ? AND (
		   status IN ('sent_unconfirmed', 'pending_session')
		   OR (status = 'failed'
		       AND COALESCE(kind, '') IN ('final_result', 'approval', 'clarify', 'turn_choice', 'external_watch', 'recovery', 'maintenance_health')
		       AND (last_error LIKE '%ret=-2%' OR lower(last_error) LIKE '%prepare failed%'))
		 ) AND COALESCE(catchup_at, 0) = 0`,
		time.Now().Unix(), time.Now().Unix(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// CountOutboundByStatusSince returns per-status outbound counts for the person
// since the given time. It backs the /diag outbound-health section.
func (s *Store) CountOutboundByStatusSince(ctx context.Context, tenantID, personID string, since time.Time) (map[string]int, error) {
	if personID == "" {
		return nil, fmt.Errorf("person id is required")
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT status, COUNT(*) FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND updated_at >= ?
		 GROUP BY status`,
		normalizeTenant(tenantID), personID, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		out[status] = n
	}
	return out, rows.Err()
}

// DeliveryHealthByPlatformSince keeps endpoint health visible without exposing
// peer/channel identifiers in diagnostics.
func (s *Store) DeliveryHealthByPlatformSince(ctx context.Context, tenantID, personID string, since time.Time) ([]DeliveryPlatformHealth, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT platform,
		 SUM(CASE WHEN status = 'sent' THEN 1 ELSE 0 END),
		 SUM(CASE WHEN status = 'sent_unconfirmed' THEN 1 ELSE 0 END),
		 SUM(CASE WHEN status = 'pending_session' THEN 1 ELSE 0 END),
		 SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END),
		 MAX(updated_at)
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND updated_at >= ?
		 GROUP BY platform ORDER BY platform`, normalizeTenant(tenantID), personID, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeliveryPlatformHealth
	for rows.Next() {
		var item DeliveryPlatformHealth
		var updated int64
		if err := rows.Scan(&item.Platform, &item.Sent, &item.Unconfirmed, &item.PendingSession, &item.Failed, &updated); err != nil {
			return nil, err
		}
		item.LastActivityAt = time.Unix(updated, 0)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListUndeliveredOutbound returns the person's recent outbound pushes that did
// not confirm delivery — status 'sent_unconfirmed' (the platform accepted the
// send but may have silently dropped it, e.g. a stale Weixin context token) or
// 'failed' (retries exhausted / no sender) — updated at or after since, newest
// first, bounded by limit. It backs the attach digest (G0-c) so a push the
// person may never have received is surfaced on the next CLI attach instead of
// being silently lost.
func (s *Store) ListUndeliveredOutbound(ctx context.Context, tenantID, personID string, since time.Time, limit int) ([]Delivery, error) {
	if personID == "" {
		return nil, fmt.Errorf("person id is required")
	}
	if limit <= 0 || limit > 50 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND status IN ('sent_unconfirmed', 'pending_session', 'failed') AND updated_at >= ?
		 ORDER BY updated_at DESC, created_at DESC LIMIT ?`,
		normalizeTenant(tenantID), personID, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// CountPendingSessionOutbound returns the person's full pending-session
// backlog. Unlike the 24-hour health counters, this is intentionally unbounded
// by age so stale platform sessions cannot hide durable final results forever.
func (s *Store) CountPendingSessionOutbound(ctx context.Context, tenantID, personID string) (int, error) {
	if personID == "" {
		return 0, fmt.Errorf("person id is required")
	}
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND status = 'pending_session'`,
		normalizeTenant(tenantID), personID).Scan(&count)
	return count, err
}

func (s *Store) CountStalePendingSessionFinalResults(ctx context.Context, tenantID, personID string, before time.Time) (int, error) {
	if strings.TrimSpace(personID) == "" {
		return 0, fmt.Errorf("person id is required")
	}
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND status = 'pending_session'
		   AND COALESCE(kind, '') = 'final_result' AND updated_at < ?`,
		normalizeTenant(tenantID), strings.TrimSpace(personID), before.Unix()).Scan(&count)
	return count, err
}

// ListPendingSessionOutbound returns the oldest durable platform-session
// recoveries first, which makes /diag delivery useful for draining a backlog in
// the same order the messages were originally created.
func (s *Store) ListPendingSessionOutbound(ctx context.Context, tenantID, personID string, limit int) ([]Delivery, error) {
	if personID == "" {
		return nil, fmt.Errorf("person id is required")
	}
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND status = 'pending_session'
		 ORDER BY created_at ASC, rowid ASC LIMIT ?`,
		normalizeTenant(tenantID), personID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListStalePendingSessionFinalResults returns old, never-confirmed final
// results for one exact IM peer. It is the read side of explicit summary
// recovery: callers may synthesize one bounded recap, but must not replay the
// rows individually.
func (s *Store) ListStalePendingSessionFinalResults(ctx context.Context, tenantID, personID, platform, platformUserID, channel string, before time.Time, limit int) ([]Delivery, error) {
	if strings.TrimSpace(personID) == "" || strings.TrimSpace(platform) == "" || strings.TrimSpace(channel) == "" {
		return nil, fmt.Errorf("person id, platform, and channel are required")
	}
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND platform = ?
		   AND COALESCE(platform_user_id, '') = ? AND channel = ?
		   AND status = 'pending_session' AND COALESCE(kind, '') = 'final_result'
		   AND updated_at < ?
		 ORDER BY created_at ASC, rowid ASC LIMIT ?`,
		normalizeTenant(tenantID), strings.TrimSpace(personID), strings.TrimSpace(platform),
		strings.TrimSpace(platformUserID), strings.TrimSpace(channel), before.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		delivery, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, delivery)
	}
	return out, rows.Err()
}

// DismissStalePendingSessionFinalResults closes only old final-result rows in
// one exact peer. It is used after a replacement summary is confirmed, or by
// an explicit user command. Approval and clarification notifications are
// deliberately outside this bulk operation.
func (s *Store) DismissStalePendingSessionFinalResults(ctx context.Context, tenantID, personID, platform, platformUserID, channel string, before time.Time, reason string) (int64, error) {
	if strings.TrimSpace(personID) == "" || strings.TrimSpace(platform) == "" || strings.TrimSpace(channel) == "" {
		return 0, fmt.Errorf("person id, platform, and channel are required")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "dismissed by user"
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages
		 SET status = 'dismissed', last_error = ?, updated_at = ?
		 WHERE tenant_id = ? AND person_id = ? AND platform = ?
		   AND COALESCE(platform_user_id, '') = ? AND channel = ?
		   AND status = 'pending_session' AND COALESCE(kind, '') = 'final_result'
		   AND updated_at < ?`,
		reason, time.Now().Unix(), normalizeTenant(tenantID), strings.TrimSpace(personID),
		strings.TrimSpace(platform), strings.TrimSpace(platformUserID), strings.TrimSpace(channel), before.Unix())
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// DismissPendingSessionFinalResultsByID closes exactly the rows represented by
// a confirmed replacement recap. Scoping and state predicates prevent a recap
// from dismissing a newly-arrived result or a row belonging to another peer.
func (s *Store) DismissPendingSessionFinalResultsByID(ctx context.Context, tenantID, personID, platform, platformUserID, channel string, ids []string, reason string) (int64, error) {
	if strings.TrimSpace(personID) == "" || strings.TrimSpace(platform) == "" || strings.TrimSpace(channel) == "" {
		return 0, fmt.Errorf("person id, platform, and channel are required")
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if len(ids) > 1000 {
		return 0, fmt.Errorf("at most 1000 delivery ids may be dismissed at once")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "replaced by confirmed recovery summary"
	}
	placeholders := make([]string, 0, len(ids))
	args := []any{
		reason, time.Now().Unix(), normalizeTenant(tenantID), strings.TrimSpace(personID),
		strings.TrimSpace(platform), strings.TrimSpace(platformUserID), strings.TrimSpace(channel),
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return 0, fmt.Errorf("delivery id is required")
		}
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages
		 SET status = 'dismissed', last_error = ?, updated_at = ?
		 WHERE tenant_id = ? AND person_id = ? AND platform = ?
		   AND COALESCE(platform_user_id, '') = ? AND channel = ?
		   AND status = 'pending_session' AND COALESCE(kind, '') = 'final_result'
		   AND id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// FindPendingSessionDelivery resolves an exact delivery ID or a unique ID
// prefix inside the current IM peer. Scoping by platform account and channel prevents a
// manual recovery command in one chat from replaying a message intended for a
// different endpoint.
func (s *Store) FindPendingSessionDelivery(ctx context.Context, tenantID, personID, platform, platformUserID, channel, ref string) (*Delivery, error) {
	ref = strings.TrimSpace(ref)
	if personID == "" || platform == "" || channel == "" || len(ref) < 8 || !validDeliveryRef(ref) {
		return nil, fmt.Errorf("a delivery id prefix of at least 8 characters is required")
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND platform = ?
		   AND COALESCE(platform_user_id, '') = ? AND channel = ?
		   AND status = 'pending_session' AND (id = ? OR id LIKE ?)
		 ORDER BY CASE WHEN id = ? THEN 0 ELSE 1 END, updated_at DESC LIMIT 2`,
		normalizeTenant(tenantID), personID, platform, strings.TrimSpace(platformUserID), channel, ref, ref+"%", ref)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		matches = append(matches, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, sql.ErrNoRows
	}
	if matches[0].ID == ref || len(matches) == 1 {
		return &matches[0], nil
	}
	return nil, fmt.Errorf("delivery id prefix is ambiguous")
}

// DismissPendingSessionDelivery explicitly closes one stale recovery item.
// The caller must resolve the row with FindPendingSessionDelivery first so the
// action remains scoped to the current IM peer. Dismissed rows are terminal
// and are excluded from retry, catch-up, and undelivered-health queries.
func (s *Store) DismissPendingSessionDelivery(ctx context.Context, id string) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, fmt.Errorf("delivery id is required")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages
		 SET status = 'dismissed', last_error = 'dismissed by user', updated_at = ?
		 WHERE id = ? AND status = 'pending_session'`,
		time.Now().Unix(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func validDeliveryRef(ref string) bool {
	for _, r := range ref {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return ref != ""
}

// ListUndeliveredTaskResults returns recent final answers for one task that
// were not confirmed delivered. Historic rows created before outbound kinds
// were introduced have an empty kind and remain eligible for compatibility.
// The result is bounded and intended for prompt metadata, not message replay.
func (s *Store) ListUndeliveredTaskResults(ctx context.Context, tenantID, personID, taskID string, since time.Time, limit int) ([]Delivery, error) {
	if personID == "" || taskID == "" {
		return nil, fmt.Errorf("person id and task id are required")
	}
	if limit <= 0 || limit > 10 {
		limit = 3
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, tenant_id, person_id, platform, COALESCE(platform_user_id, ''), channel, COALESCE(thread_id, ''), COALESCE(run_id, ''),
		        content, COALESCE(kind, ''), COALESCE(approval_id, ''), COALESCE(clarify_id, ''), status, attempts, max_attempts, next_attempt_at, COALESCE(last_error, ''),
		        part_index, part_total, COALESCE(idempotency_key, ''), created_at, updated_at, COALESCE(delivered_at, 0)
		 FROM outbound_messages
		 WHERE tenant_id = ? AND person_id = ? AND thread_id = ?
		   AND status IN ('sent_unconfirmed', 'pending_session', 'failed') AND updated_at >= ?
		   AND COALESCE(kind, '') IN ('', 'final_result')
		 ORDER BY updated_at DESC, created_at DESC LIMIT ?`,
		normalizeTenant(tenantID), personID, taskID, since.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) MarkDeliveryAttempt(ctx context.Context, id string, success bool, errText string, nextAttempt time.Time) error {
	now := time.Now()
	if success {
		_, err := s.db.ExecContext(ctx,
			`UPDATE outbound_messages SET status = 'sent', attempts = attempts + 1, last_error = '', updated_at = ?, delivered_at = ? WHERE id = ?`,
			now.Unix(), now.Unix(), id)
		return err
	}
	if nextAttempt.IsZero() {
		nextAttempt = now.Add(time.Minute)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE outbound_messages
		 SET status = CASE WHEN attempts + 1 >= max_attempts THEN 'failed' ELSE 'retry' END,
		     attempts = attempts + 1, last_error = ?, next_attempt_at = ?, updated_at = ?
		 WHERE id = ?`,
		errText, nextAttempt.Unix(), now.Unix(), id)
	return err
}

func scanDelivery(rows interface {
	Scan(dest ...interface{}) error
}) (Delivery, error) {
	var d Delivery
	var next, created, updated, delivered int64
	if err := rows.Scan(&d.ID, &d.TenantID, &d.PersonID, &d.Platform, &d.PlatformUserID, &d.Channel, &d.TaskID, &d.RunID,
		&d.Content, &d.Kind, &d.ApprovalID, &d.ClarifyID, &d.Status, &d.Attempts, &d.MaxAttempts, &next, &d.LastError, &d.PartIndex, &d.PartTotal,
		&d.IdempotencyKey, &created, &updated, &delivered); err != nil {
		return Delivery{}, err
	}
	d.NextAttemptAt = time.Unix(next, 0)
	d.CreatedAt = time.Unix(created, 0)
	d.UpdatedAt = time.Unix(updated, 0)
	if delivered > 0 {
		t := time.Unix(delivered, 0)
		d.DeliveredAt = &t
	}
	return d, nil
}
