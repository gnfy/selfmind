package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrClarifyOriginUnavailable means the question can no longer create its
// promised exact continuation because the origin run is terminal, missing, or
// already owned by another child. The stale pending row is expired before this
// error is returned, so later user input is not trapped by it.
var ErrClarifyOriginUnavailable = errors.New("clarification origin run is no longer available")

// ClarifyRequest is a durable pending question the agent asked the person mid
// run. It is modeled exactly on ApprovalRequest so a question survives the
// endpoint that raised it closing: the run blocks on the DB row (not on a live
// prompt channel), and any endpoint can answer it (docs/identity-continuity.md
// "Runtime attachment model"). Unlike an approval — a bounded yes/no — an
// answer is free text, so there is no decision_scope/grant machinery here.
type ClarifyRequest struct {
	ID       string          `json:"id"`
	TenantID string          `json:"tenant_id"`
	PersonID string          `json:"person_id"`
	TaskID   string          `json:"task_id,omitempty"`
	RunID    string          `json:"run_id,omitempty"`
	Question string          `json:"question"`
	Options  json.RawMessage `json:"options_json,omitempty"`
	Status   string          `json:"status"`
	Answer   string          `json:"answer,omitempty"`
	// Channel is the requesting channel at create time, then overwritten with
	// the answering channel when the person replies (the last surface that
	// touched the question).
	Channel   string    `json:"channel,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// ParkedAt is when the asking Run released its resources while the
	// question stayed answerable. Nil means it was never parked, which every
	// question asked before schema v26 reads as.
	ParkedAt *time.Time `json:"parked_at,omitempty"`
}

const clarifySelectColumns = `id, tenant_id, person_id, COALESCE(thread_id, ''), COALESCE(run_id, ''), question,
	COALESCE(options_json, '[]'), status, COALESCE(answer, ''), COALESCE(channel, ''),
	created_at, updated_at, parked_at`

func (s *Store) CreateClarifyRequest(ctx context.Context, req ClarifyRequest) (*ClarifyRequest, error) {
	req.TenantID = normalizeTenant(req.TenantID)
	if req.PersonID == "" {
		return nil, fmt.Errorf("person id is required")
	}
	if strings.TrimSpace(req.Question) == "" {
		return nil, fmt.Errorf("question is required")
	}
	if len(req.Options) == 0 {
		req.Options = json.RawMessage(`[]`)
	}
	if req.Status == "" {
		req.Status = "pending"
	}
	if req.ID == "" {
		req.ID = "clr_" + uuid.NewString()
	}
	// The run is the authority for thread membership: a scope frozen before a
	// direct continuation claim still names the interaction placeholder.
	if threadID := s.threadIDForRun(ctx, req.TenantID, req.RunID); threadID != "" {
		req.TaskID = threadID
	}
	now := time.Now()
	req.CreatedAt = now
	req.UpdatedAt = now
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO clarify_requests
		   (id, tenant_id, person_id, thread_id, run_id, question, options_json, status, answer, channel, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.ID, req.TenantID, req.PersonID, req.TaskID, req.RunID, req.Question, string(req.Options), req.Status,
		req.Answer, req.Channel, req.CreatedAt.Unix(), req.UpdatedAt.Unix()); err != nil {
		return nil, err
	}
	// A pending clarification is durable work evidence: list the Run's Thread
	// now rather than only at finalization.
	if err := promoteThreadForControlObjectTx(ctx, tx, req.TenantID, req.RunID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &req, nil
}

func (s *Store) ListClarifyRequests(ctx context.Context, tenantID, personID, status string, limit int) ([]ClarifyRequest, error) {
	if personID == "" {
		return nil, fmt.Errorf("person id is required")
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	tenantID = normalizeTenant(tenantID)
	status = normalizeName(status, "pending")
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+clarifySelectColumns+`
		 FROM clarify_requests
		 WHERE tenant_id = ? AND person_id = ? AND status = ?
		 ORDER BY created_at ASC, id ASC LIMIT ?`,
		tenantID, personID, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClarifyRequest
	for rows.Next() {
		item, err := scanClarifyRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) GetClarifyRequest(ctx context.Context, tenantID, clarifyID string) (*ClarifyRequest, error) {
	clarifyID = strings.TrimSpace(clarifyID)
	if clarifyID == "" {
		return nil, fmt.Errorf("clarify id is required")
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+clarifySelectColumns+`
		 FROM clarify_requests WHERE tenant_id = ? AND id = ?`,
		normalizeTenant(tenantID), clarifyID)
	item, err := scanClarifyRequest(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// IsClarifyDeliveryActionable reports whether an outbound clarification prompt
// still corresponds to an active pending question on a non-terminal run. If no
// clarify_requests row exists (e.g. synthetic transport unit tests), it
// defaults to true so initial delivery tests remain unaffected.
func (s *Store) IsClarifyDeliveryActionable(ctx context.Context, tenantID, personID, clarifyID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("control store is unavailable")
	}
	tenantID = normalizeTenant(tenantID)
	personID = strings.TrimSpace(personID)
	clarifyID = strings.TrimSpace(clarifyID)
	if clarifyID == "" {
		return true, nil
	}
	var status, runID string
	err := s.db.QueryRowContext(ctx,
		`SELECT status, COALESCE(run_id, '')
		 FROM clarify_requests
		 WHERE tenant_id = ? AND person_id = ? AND id = ?`,
		tenantID, personID, clarifyID,
	).Scan(&status, &runID)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(strings.TrimSpace(status), "pending") {
		return false, nil
	}
	if runID = strings.TrimSpace(runID); runID != "" {
		run, err := s.GetRun(ctx, tenantID, runID)
		if err != nil {
			return false, err
		}
		if run != nil {
			switch strings.ToLower(strings.TrimSpace(run.Status)) {
			case "done", "failed", "cancelled", "canceled":
				return false, nil
			}
		}
	}
	return true, nil
}

// ClarifyChoices returns the non-empty option labels stored on a clarification.
func ClarifyChoices(optionsJSON json.RawMessage) []string {
	if len(optionsJSON) == 0 {
		return nil
	}
	var raw []string
	if err := json.Unmarshal(optionsJSON, &raw); err != nil {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// ResolveClarifyOption maps a bare 1-based option ordinal ("1", "2", ...) onto
// the corresponding structured option text when options are present. Free-text
// answers and out-of-range numbers are returned trimmed as-is.
func ResolveClarifyOption(answer string, optionsJSON json.RawMessage) string {
	trimmed := strings.TrimSpace(answer)
	if trimmed == "" {
		return answer
	}
	choices := ClarifyChoices(optionsJSON)
	if len(choices) == 0 {
		return trimmed
	}
	if idx, err := strconv.Atoi(trimmed); err == nil && idx >= 1 && idx <= len(choices) {
		return choices[idx-1]
	}
	return trimmed
}

// PendingClarifyForRun returns the newest pending clarification attached to one
// exact Run for the person, or nil when none is pending.
func (s *Store) PendingClarifyForRun(ctx context.Context, tenantID, personID, runID string) (*ClarifyRequest, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("control store is unavailable")
	}
	personID = strings.TrimSpace(personID)
	runID = strings.TrimSpace(runID)
	if personID == "" || runID == "" {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+clarifySelectColumns+`
		 FROM clarify_requests
		 WHERE tenant_id = ? AND person_id = ? AND run_id = ? AND status = 'pending'
		 ORDER BY created_at DESC, id DESC LIMIT 1`,
		normalizeTenant(tenantID), personID, runID)
	item, err := scanClarifyRequest(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// HasClarifyForRun reports whether the Run has recorded any clarification
// request (pending, answered, or expired).
func (s *Store) HasClarifyForRun(ctx context.Context, tenantID, personID, runID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("control store is unavailable")
	}
	personID = strings.TrimSpace(personID)
	runID = strings.TrimSpace(runID)
	if personID == "" || runID == "" {
		return false, nil
	}
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM clarify_requests WHERE tenant_id = ? AND person_id = ? AND run_id = ?`,
		normalizeTenant(tenantID), personID, runID).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// AnswerClarifyRequest records the person's free-text reply and finalizes the
// question. Only a pending row is claimed; the answering channel overwrites the
// requesting channel (last surface to touch the question). The blocking waiter
// in gatewayClarify polls GetClarifyRequest and returns the answer as the tool
// result.
func (s *Store) AnswerClarifyRequest(ctx context.Context, tenantID, personID, clarifyID, answer, channel string) (*ClarifyRequest, error) {
	tenantID = normalizeTenant(tenantID)
	if personID == "" {
		return nil, fmt.Errorf("person id is required")
	}
	clarifyID = strings.TrimSpace(clarifyID)
	if clarifyID == "" {
		return nil, fmt.Errorf("clarify id is required")
	}
	if strings.TrimSpace(answer) == "" {
		return nil, fmt.Errorf("answer is required")
	}
	existing, err := s.GetClarifyRequest(ctx, tenantID, clarifyID)
	if err != nil {
		return nil, err
	}
	if existing == nil || existing.PersonID != personID {
		return nil, fmt.Errorf("clarify request not found: %s", clarifyID)
	}
	if existing.Status != "pending" {
		return nil, fmt.Errorf("clarify request %s is already %s", clarifyID, existing.Status)
	}
	answer = ResolveClarifyOption(answer, existing.Options)
	result, err := s.db.ExecContext(ctx,
		`UPDATE clarify_requests
		 SET status = 'answered', answer = ?, channel = ?, updated_at = ?
		 WHERE tenant_id = ? AND person_id = ? AND id = ? AND status = 'pending'`,
		answer, channel, time.Now().Unix(), tenantID, personID, clarifyID)
	if err != nil {
		return nil, err
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		latest, err := s.GetClarifyRequest(ctx, tenantID, clarifyID)
		if err != nil {
			return nil, err
		}
		if latest == nil || latest.PersonID != personID {
			return nil, fmt.Errorf("clarify request not found: %s", clarifyID)
		}
		if latest.Status != "pending" {
			return nil, fmt.Errorf("clarify request %s is already %s", clarifyID, latest.Status)
		}
	}
	clarify, err := s.GetClarifyRequest(ctx, tenantID, clarifyID)
	if err != nil {
		return nil, err
	}
	s.appendClarifyAnsweredEvent(ctx, clarify, channel)
	return clarify, nil
}

// AnswerClarifyRequestWithResume records one person's answer and, when the
// question's origin run is parked in a resumable state, creates the exact
// continuation queue row in the same transaction. A live waiter needs no
// queue; it observes the answered row directly. The transaction prevents a
// crash from committing an answer without its child-run recovery edge.
func (s *Store) AnswerClarifyRequestWithResume(ctx context.Context, tenantID, personID, clarifyID, answer, channel string, q QueuedTask) (*ClarifyRequest, *QueuedTask, error) {
	tenantID = normalizeTenant(tenantID)
	personID = strings.TrimSpace(personID)
	clarifyID = strings.TrimSpace(clarifyID)
	answer = strings.TrimSpace(answer)
	if personID == "" || clarifyID == "" || answer == "" {
		return nil, nil, fmt.Errorf("clarification answer requires person, clarify id, and answer")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var status, owner, taskID, runID, optionsRaw, runStatus, runPersonID, runTaskID, legacyClaim, parkedAdmission string
	if err := tx.QueryRowContext(ctx,
		`SELECT c.status, c.person_id, COALESCE(c.thread_id, ''), COALESCE(c.run_id, ''), COALESCE(c.options_json, '[]'),
		        COALESCE(r.status, ''), COALESCE(r.person_id, ''), COALESCE(r.thread_id, ''),
		        COALESCE(r.resumed_by_run_id, ''), COALESCE(r.admission_json, '')
		 FROM clarify_requests c
		 LEFT JOIN runs r ON r.tenant_id = c.tenant_id AND r.id = c.run_id
		 WHERE c.tenant_id = ? AND c.id = ?`, tenantID, clarifyID,
	).Scan(&status, &owner, &taskID, &runID, &optionsRaw, &runStatus, &runPersonID, &runTaskID, &legacyClaim, &parkedAdmission); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil, fmt.Errorf("clarify request not found: %s", clarifyID)
		}
		return nil, nil, err
	}
	if owner != personID || status != "pending" {
		return nil, nil, fmt.Errorf("clarify request %s is not an answerable pending request", clarifyID)
	}
	answer = ResolveClarifyOption(answer, json.RawMessage(optionsRaw))
	expireUnavailable := func(reason string) (*ClarifyRequest, *QueuedTask, error) {
		result, updateErr := tx.ExecContext(ctx,
			`UPDATE clarify_requests SET status = 'expired', updated_at = ?
			 WHERE tenant_id = ? AND person_id = ? AND id = ? AND status = 'pending'`,
			time.Now().Unix(), tenantID, personID, clarifyID)
		if updateErr != nil {
			return nil, nil, updateErr
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return nil, nil, fmt.Errorf("clarify request %s changed while its origin was checked", clarifyID)
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return nil, nil, commitErr
		}
		return nil, nil, fmt.Errorf("%w: %s", ErrClarifyOriginUnavailable, reason)
	}
	if runID != "" && (runPersonID != personID || taskID == "" || runTaskID != taskID) {
		return expireUnavailable("origin binding is invalid")
	}

	var queued *QueuedTask
	if runID != "" && runStatus != "running" {
		switch runStatus {
		case "interrupted", "waiting_user", "verification_partial", "blocked":
		default:
			return expireUnavailable("origin run is not resumable")
		}
		var claimed bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM runs WHERE tenant_id = ? AND resumes_run_id = ?)`,
			tenantID, runID,
		).Scan(&claimed); err != nil {
			return nil, nil, err
		}
		if claimed || legacyClaim != "" {
			return expireUnavailable("origin run is already claimed")
		}

		if q.ReplyToRunID != "" && q.ReplyToRunID != runID {
			return nil, nil, fmt.Errorf("clarification continuation cannot name a different Run")
		}
		q.ReplyToRunID = runID
		q.TenantID, q.PersonID, q.TaskID, q.ClarifyID = tenantID, personID, taskID, clarifyID
		q.Platform = normalizeName(q.Platform, "cli")
		q.Channel = normalizeName(q.Channel, q.Platform)
		q.Content = answer
		q.Class = normalizeQueueClass(q.Class)
		if q.Priority == 0 {
			q.Priority = queuePriorityForClass(q.Class)
		}
		if q.ID == "" {
			q.ID = "queue_" + uuid.NewString()
		}
		if strings.TrimSpace(q.IdempotencyKey) == "" {
			q.IdempotencyKey = "clarify-resume:" + clarifyID
		}
		q.Status, q.CreatedAt = QueueStatusQueued, time.Now()
		rootsJSON, encodeErr := encodeExecutionRoots(q.ExecutionRoots)
		if encodeErr != nil {
			return nil, nil, fmt.Errorf("encode clarification resume roots: %w", encodeErr)
		}
		admissionJSON, encodeErr := parkedRunAdmissionJSON(q.Admission, parkedAdmission)
		if encodeErr != nil {
			return nil, nil, encodeErr
		}
		notBefore := q.NotBefore.Unix()
		if q.NotBefore.IsZero() {
			notBefore = 0
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO task_queue (id, tenant_id, person_id, channel, platform, platform_user_id, content, approval_mode, workspace_id, execution_roots_json, thread_id, clarify_id, reply_to_run_id, idempotency_key, class, priority, not_before, status, created_at, admission_json)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(tenant_id, idempotency_key) WHERE idempotency_key != '' DO NOTHING`,
			q.ID, q.TenantID, q.PersonID, q.Channel, q.Platform, q.PlatformUserID, q.Content, q.ApprovalMode,
			q.WorkspaceID, rootsJSON, q.TaskID, q.ClarifyID, q.ReplyToRunID, q.IdempotencyKey, q.Class, q.Priority, notBefore, q.Status, q.CreatedAt.Unix(), admissionJSON)
		if err != nil {
			return nil, nil, err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT id FROM task_queue WHERE tenant_id = ? AND idempotency_key = ?`,
			tenantID, q.IdempotencyKey,
		).Scan(&q.ID); err != nil {
			return nil, nil, err
		}
		q.setStoredAdmission(admissionJSON)
		queued = &q
	}

	result, err := tx.ExecContext(ctx,
		`UPDATE clarify_requests SET status = 'answered', answer = ?, channel = ?, updated_at = ?
		 WHERE tenant_id = ? AND person_id = ? AND id = ? AND status = 'pending'`,
		answer, channel, time.Now().Unix(), tenantID, personID, clarifyID)
	if err != nil {
		return nil, nil, err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return nil, nil, fmt.Errorf("clarify request %s changed while it was being answered", clarifyID)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	clarify, err := s.GetClarifyRequest(ctx, tenantID, clarifyID)
	if err != nil {
		return nil, nil, err
	}
	s.appendClarifyAnsweredEvent(ctx, clarify, channel)
	return clarify, queued, nil
}

func (s *Store) appendClarifyAnsweredEvent(ctx context.Context, clarify *ClarifyRequest, channel string) {
	if s == nil || clarify == nil || strings.TrimSpace(clarify.TaskID) == "" || clarify.Status != "answered" {
		return
	}
	payload := map[string]string{
		"clarify_id": clarify.ID,
		"question":   clarify.Question,
		"answer":     clarify.Answer,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	if channel = strings.TrimSpace(channel); channel == "" {
		channel = clarify.Channel
	}
	_, _ = s.AppendEvent(ctx, Event{
		TenantID:       clarify.TenantID,
		PersonID:       clarify.PersonID,
		TaskID:         clarify.TaskID,
		RunID:          clarify.RunID,
		Type:           "clarify.answered",
		Visibility:     "task",
		Channel:        channel,
		Payload:        data,
		IdempotencyKey: "clarify:" + clarify.ID + ":answered",
	})
}

// MarkClarifyNotified stamps notified_at on a pending question once an IM
// notification has actually been SENT (initial detached push or escrow re-push).
// Idempotent, mirroring MarkApprovalNotified.
func (s *Store) MarkClarifyNotified(ctx context.Context, tenantID, clarifyID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE clarify_requests SET notified_at = ?
		 WHERE tenant_id = ? AND id = ? AND status = 'pending' AND notified_at IS NULL`,
		time.Now().Unix(), normalizeTenant(tenantID), clarifyID)
	return err
}

// ListPendingClarifiesForEscrow returns pending questions created at or before
// createdBefore that have not yet had an IM notification sent, across all
// tenants, oldest first. Mirrors ListPendingApprovalsForEscrow (Fix 2).
func (s *Store) ListPendingClarifiesForEscrow(ctx context.Context, createdBefore time.Time) ([]ClarifyRequest, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+clarifySelectColumns+`
		 FROM clarify_requests
		 WHERE status = 'pending' AND notified_at IS NULL AND created_at <= ?
		 ORDER BY created_at ASC, id ASC LIMIT 100`,
		createdBefore.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClarifyRequest
	for rows.Next() {
		item, err := scanClarifyRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// ExpireClarifyRequest finalizes a pending question whose waiter is gone
// (timeout / run cancelled). Mirrors ExpireApprovalRequest: a stale 'pending'
// row would keep intercepting every later free-text message as an "answer" to
// a question nobody is waiting on.
func (s *Store) ExpireClarifyRequest(ctx context.Context, tenantID, clarifyID, reason string) error {
	_ = reason // schema keeps no reason column; parameter documents intent at call sites
	_, err := s.db.ExecContext(ctx,
		`UPDATE clarify_requests SET status = 'expired', updated_at = ?
		 WHERE tenant_id = ? AND id = ? AND status = 'pending'`,
		time.Now().Unix(), tenantID, clarifyID)
	return err
}

// ExpireOrphanedClarifies expires pending questions whose origin run can no
// longer accept a continuation. Running and resumable runs keep their question:
// a daemon restart intentionally parks the run as interrupted, and the later
// answer must still be able to claim that exact parent. A run whose Attention
// was dismissed no longer surfaces its question anywhere, so that question is
// an orphan too. Questions with no run id are left alone.
//
// This deliberately does not apply the full resumableRunConditionSQL: a
// pending question is itself work evidence, and Attention lists a pending
// clarification on any undismissed run regardless of whether a newer run
// exists in the same thread, so expiry must not be stricter than that signal.
func (s *Store) ExpireOrphanedClarifies(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE clarify_requests SET status = 'expired', updated_at = ?
		 WHERE status = 'pending' AND COALESCE(run_id, '') != ''
		   AND NOT EXISTS (
		     SELECT 1 FROM runs r
		     WHERE r.tenant_id = clarify_requests.tenant_id
		       AND r.id = clarify_requests.run_id
		       AND (
		         r.status = 'running'
		         OR (
		           r.status IN `+resumableRunStatusSQL+`
		           AND COALESCE(r.attention_dismissed_at, 0) = 0
		           AND COALESCE(r.resumed_by_run_id, '') = ''
		           AND NOT EXISTS (
		             SELECT 1 FROM runs child
		             WHERE child.tenant_id = r.tenant_id AND child.resumes_run_id = r.id
		           )
		         )
		       )
		   )`,
		time.Now().Unix())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func scanClarifyRequest(rows interface {
	Scan(dest ...interface{}) error
}) (ClarifyRequest, error) {
	var item ClarifyRequest
	var options string
	var created, updated, parked int64
	if err := rows.Scan(&item.ID, &item.TenantID, &item.PersonID, &item.TaskID, &item.RunID, &item.Question,
		&options, &item.Status, &item.Answer, &item.Channel, &created, &updated, &parked); err != nil {
		return ClarifyRequest{}, err
	}
	item.Options = json.RawMessage(options)
	item.CreatedAt = time.Unix(created, 0)
	item.UpdatedAt = time.Unix(updated, 0)
	if parked > 0 {
		at := time.Unix(parked, 0)
		item.ParkedAt = &at
	}
	return item, nil
}
