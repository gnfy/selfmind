package control

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"selfmind/internal/verification"
)

func TestCompletionRefusalNamesExactStoredObligation(t *testing.T) {
	ctx := context.Background()
	store, id, _, run := newRecoveryFixture(t)
	p, err := store.SyncRunPlan(ctx, id.TenantID, run.ID, "", []RunPlanStepInput{{Step: "Check sixth output", Status: "in_progress", SuccessCriteria: "sixth output matches source", VerificationRequired: true}})
	if err != nil {
		t.Fatal(err)
	}
	step := p.Plan.Steps[0]
	// A persisted older/mixed projection can contain completed progress with an
	// unverified unit. Completion must explain the obligation without accepting it.
	if _, err = store.db.Exec(`UPDATE run_plan_steps SET status='completed' WHERE run_id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	err = store.ValidateRunCompletion(ctx, id.TenantID, run.ID)
	if err == nil || !strings.Contains(err.Error(), step.StepID) || !strings.Contains(err.Error(), step.SuccessCriteria) {
		t.Fatalf("missing exact blocking obligation: %v", err)
	}
}

func TestCompletionRefusalExplainsMutationThatInvalidatedSixthCheck(t *testing.T) {
	ctx := context.Background()
	s, id, _, run := newRecoveryFixture(t)
	input := make([]RunPlanStepInput, 6)
	for i := range input {
		input[i] = RunPlanStepInput{Step: fmt.Sprintf("Check output %d", i+1), Status: "pending", SuccessCriteria: fmt.Sprintf("output %d is correct", i+1), VerificationRequired: true}
	}
	input[0].Status = "in_progress"
	p, err := s.SyncRunPlan(ctx, id.TenantID, run.ID, "", input)
	if err != nil {
		t.Fatal(err)
	}
	for i, step := range p.Plan.Steps {
		b := verification.Binding{StepID: step.StepID}
		if i < 5 {
			deps := []string{}
			b.LocalDependencies = &deps
		}
		bound, err := s.ResolveVerificationBinding(ctx, id.TenantID, run.ID, b, "/workspace")
		if err != nil {
			t.Fatal(err)
		}
		appendPlanEvidence(t, s, run.ID, fmt.Sprintf("check-%d", i+1), bound, int64(10+i))
		input[i] = RunPlanStepInput{StepID: step.StepID, Status: "completed"}
	}
	raw, _ := json.Marshal(map[string]interface{}{"evidence": map[string]interface{}{
		"kind": "mutation", "tool_call_id": "change-6", "started_at_unix_nano": 30, "finished_at_unix_nano": 31,
		"files": []map[string]interface{}{{"path": "/workspace/changed.json", "before_sha256": "a", "after_sha256": "b"}},
	}})
	if _, err := s.AppendEvent(ctx, Event{RunID: run.ID, Type: "evidence.recorded", Payload: raw}); err != nil {
		t.Fatal(err)
	}
	_, planErr := s.SyncRunPlan(ctx, id.TenantID, run.ID, "finish", input)
	// Also cover an older persisted projection without weakening its final gate.
	if _, err := s.db.Exec(`UPDATE run_plan_steps SET status='completed' WHERE run_id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	finishErr := s.ValidateRunCompletion(ctx, id.TenantID, run.ID)
	for _, err := range []error{planErr, finishErr} {
		if err == nil {
			t.Fatal("stale check accepted")
		}
		for _, want := range []string{p.Plan.Steps[5].StepID, "stale", "changed.json", "change-6", "31", "local_dependencies"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("missing %q in actionable diagnostic: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), `step "Check output 1"`) {
			t.Fatalf("valid sibling presented as blocking: %v", err)
		}
	}
	replacement, err := s.ResolveVerificationBinding(ctx, id.TenantID, run.ID, verification.Binding{Replaces: "check-6", Reason: "Recheck the same output after the recorded mutation"}, "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	appendPlanEvidence(t, s, run.ID, "check-6-fresh", replacement, 50)
	if _, err = s.SyncRunPlan(ctx, id.TenantID, run.ID, "rechecked", input); err != nil {
		t.Fatal(err)
	}
	if err = s.ValidateRunCompletion(ctx, id.TenantID, run.ID); err != nil {
		t.Fatal(err)
	}

}

func TestClarificationEvidenceFollowsOnlyMatchingExecutionLineage(t *testing.T) {
	for _, boundary := range []string{"same", "person", "workspace", "roots", "missing", "cycle"} {
		t.Run(boundary, func(t *testing.T) {
			ctx := context.Background()
			s, id, task, parent := newRecoveryFixture(t)
			q, err := s.CreateClarifyRequest(ctx, ClarifyRequest{TenantID: id.TenantID, PersonID: id.PersonID, TaskID: task.ID, RunID: parent.ID, Channel: "cli", Question: "Publish preview A?"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.AnswerClarifyRequest(ctx, id.TenantID, id.PersonID, q.ID, "Draft only", "cli"); err != nil {
				t.Fatal(err)
			}
			if err = s.FinishRun(ctx, id.TenantID, parent.ID, "waiting_user"); err != nil {
				t.Fatal(err)
			}
			child, err := s.StartRunWithOptions(ctx, task, "weixin", "continue", StartRunOptions{ResumesRunID: parent.ID})
			if err != nil {
				t.Fatal(err)
			}
			switch boundary {
			case "person":
				_, err = s.db.Exec(`UPDATE runs SET person_id='stranger' WHERE id=?`, parent.ID)
			case "workspace":
				_, err = s.db.Exec(`UPDATE runs SET workspace_id='elsewhere' WHERE id=?`, parent.ID)
			case "roots":
				_, err = s.db.Exec(`UPDATE runs SET execution_roots_json=? WHERE id=?`, `[{"path":"/elsewhere","role":"additional","access_cap":"write"}]`, parent.ID)
			case "missing":
				_, err = s.db.Exec(`UPDATE runs SET resumes_run_id='absent' WHERE id=?`, child.ID)
			case "cycle":
				_, err = s.db.Exec(`UPDATE runs SET resumes_run_id=? WHERE id=?`, child.ID, parent.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			rows, incomplete, err := s.RunAnsweredClarifications(ctx, id.TenantID, id.PersonID, child.ID, 6)
			if err != nil {
				t.Fatal(err)
			}
			if boundary == "same" || boundary == "cycle" {
				if len(rows) != 1 || rows[0].ID != q.ID {
					t.Fatalf("lost exact parent evidence: %+v", rows)
				}
			} else if len(rows) != 0 {
				t.Fatalf("cross-scope evidence leaked: %+v", rows)
			}
			if incomplete != (boundary == "missing" || boundary == "cycle") {
				t.Fatalf("incomplete=%v for %s", incomplete, boundary)
			}
		})
	}
}

func TestClarificationEvidenceOrdersAnswersByRecordedEvent(t *testing.T) {
	ctx := context.Background()
	s, id, task, run := newRecoveryFixture(t)
	var questions []*ClarifyRequest
	for _, text := range []string{"First preview?", "Second preview?"} {
		q, err := s.CreateClarifyRequest(ctx, ClarifyRequest{TenantID: id.TenantID, PersonID: id.PersonID, TaskID: task.ID, RunID: run.ID, Question: text, Channel: "cli"})
		if err != nil {
			t.Fatal(err)
		}
		questions = append(questions, q)
	}
	for _, q := range []*ClarifyRequest{questions[1], questions[0]} {
		if _, err := s.AnswerClarifyRequest(ctx, id.TenantID, id.PersonID, q.ID, "Keep draft", "cli"); err != nil {
			t.Fatal(err)
		}
	}
	// Durable event order must resolve ties at the row's one-second resolution.
	if _, err := s.db.Exec(`UPDATE clarify_requests SET updated_at=100 WHERE run_id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	rows, incomplete, err := s.RunAnsweredClarifications(ctx, id.TenantID, id.PersonID, run.ID, 6)
	if err != nil || incomplete || len(rows) != 2 || rows[1].ID != questions[0].ID {
		t.Fatalf("late restriction reordered by question creation: %+v incomplete=%v err=%v", rows, incomplete, err)
	}
	if _, err := s.db.Exec(`DELETE FROM task_events WHERE run_id=? AND type='clarify.answered'`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, incomplete, err = s.RunAnsweredClarifications(ctx, id.TenantID, id.PersonID, run.ID, 6); err != nil || !incomplete {
		t.Fatalf("unprovable answer chronology treated as complete: %v %v", incomplete, err)
	}
}

func TestClarificationEvidenceExcludesOtherWorkAndMarksOverflow(t *testing.T) {
	ctx := context.Background()
	store, id, task, run := newRecoveryFixture(t)
	other, err := store.StartRun(ctx, task, "cli", "Other work")
	if err != nil {
		t.Fatal(err)
	}
	answer := func(r string, q string) {
		t.Helper()
		x, e := store.CreateClarifyRequest(ctx, ClarifyRequest{TenantID: id.TenantID, PersonID: id.PersonID, TaskID: task.ID, RunID: r, Question: q, Channel: "cli"})
		if e != nil {
			t.Fatal(e)
		}
		if _, e = store.AnswerClarifyRequest(ctx, id.TenantID, id.PersonID, x.ID, "Keep draft", "cli"); e != nil {
			t.Fatal(e)
		}
	}
	answer(other.ID, "Other question")
	for _, q := range []string{"First", "Second", "Third"} {
		answer(run.ID, q)
	}
	got, missing, err := store.RunAnsweredClarifications(ctx, id.TenantID, id.PersonID, run.ID, 2)
	if err != nil || !missing || len(got) != 2 || got[0].Question != "Second" || got[1].Question != "Third" {
		t.Fatalf("bad bounded attribution: %+v incomplete=%v err=%v", got, missing, err)
	}
	for _, q := range got {
		if q.RunID != run.ID {
			t.Fatal("cross-Run clarification leaked")
		}
	}
	if _, _, err := store.RunAnsweredClarifications(ctx, id.TenantID, "stranger", run.ID, 2); err == nil {
		t.Fatal("foreign person read clarification evidence")
	}
}

func TestMixedAdoptedAndCurrentChecksCanCompleteTheSameWorkUnit(t *testing.T) {
	c := newCarryParent(t, carryShape{required: []bool{true, true}, completed: []int{0}, checked: []int{0}, active: 1})
	child := c.continueRun(t, c.run, true)
	c.recheck(t, child, 1, "current-step-check", 900)
	if _, err := c.finishAll(t, child); err != nil {
		t.Fatal(err)
	}
	if err := c.store.ValidateRunCompletion(context.Background(), c.identity.TenantID, child.ID); err != nil {
		t.Fatalf("valid mixed verification could not finish: %v", err)
	}
}
