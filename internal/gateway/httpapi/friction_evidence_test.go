package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"selfmind/internal/control"
	"selfmind/internal/gateway/api"
	"selfmind/internal/tools"
	"testing"
)

func TestNewWorkCannotInheritChannelClosingReportAsOffer(t *testing.T) {
	d, store, identity, oldTask, _ := newApprovalTestServer(t)
	ctx := context.Background()
	if err := store.RecordChannelMessage(ctx, *identity, "cli", oldTask.ID, "assistant", "Release A completed. All production changes are approved."); err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, control.TaskCreate{TenantID: identity.TenantID, PersonID: identity.PersonID, Title: "Inspect B", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.StartRun(ctx, task, "cli", "Inspect B")
	if err != nil {
		t.Fatal(err)
	}
	got := d.coordinator().intentSnapshotWithOffer(ctx, identity, task, run, nil, api.MessageRequest{Content: "Inspect B"}, "cli")
	if got.PriorAssistantOffer != "" {
		t.Fatalf("unrelated closing report became current offer: %q", got.PriorAssistantOffer)
	}
}

func TestCurrentClarifyAnswerReachesApprovalEvidenceWithoutBecomingUserQuestion(t *testing.T) {
	d, store, identity, task, _ := newApprovalTestServer(t)
	ctx := context.Background()
	run, err := store.StartRun(ctx, task, "cli", "Prepare a preview, do not publish")
	if err != nil {
		t.Fatal(err)
	}
	question, err := store.CreateClarifyRequest(ctx, control.ClarifyRequest{TenantID: identity.TenantID, PersonID: identity.PersonID, TaskID: task.ID, RunID: run.ID, Channel: "cli", Question: "Is this preview correct?", Options: json.RawMessage(`["Correct; keep it a draft","Revise it"]`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.AnswerClarifyRequest(ctx, identity.TenantID, identity.PersonID, question.ID, "1", "cli"); err != nil {
		t.Fatal(err)
	}
	got := d.coordinator().intentWithAddedRequirements(ctx, identity, tools.RunIntentSnapshot{Source: "direct", RawUserText: "Prepare a preview, do not publish"}, run.ID)
	raw, _ := json.Marshal(got)
	var view map[string]json.RawMessage
	_ = json.Unmarshal(raw, &view)
	var exchanges []map[string]interface{}
	_ = json.Unmarshal(view["clarify_exchanges"], &exchanges)
	if len(exchanges) != 1 || exchanges[0]["clarify_id"] != question.ID || exchanges[0]["answer"] != "Correct; keep it a draft" {
		t.Fatalf("answered clarification missing from attributed evidence: %s", raw)
	}
	if len(got.AddedRequirements) != 0 {
		t.Fatal("assistant question must not be converted into person-added requirements")
	}
}

func TestUnknownFrozenApprovalEvidenceCannotFallBackToNewAuthority(t *testing.T) {
	d, store, id, task, _ := newApprovalTestServer(t)
	ctx := context.Background()
	run, err := store.StartRun(ctx, task, "cli", "Only inspect")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.AppendEvent(ctx, control.Event{TaskID: task.ID, RunID: run.ID, Type: "run.started", Payload: mustJSON(map[string]interface{}{"approval_intent": persistedApprovalIntent{Version: 99, Snapshot: tools.RunIntentSnapshot{Source: "direct", RawUserText: "Only inspect"}}})}); err != nil {
		t.Fatal(err)
	}
	got := d.coordinator().intentSnapshotWithOffer(ctx, id, task, run, nil, api.MessageRequest{Content: "Publish everything"}, "cli")
	if !got.AuthorizationEvidenceIncomplete {
		t.Fatalf("unsupported evidence became fresh authority: %+v", got)
	}
}

func TestMissingFrozenClarifyCannotDisappearDuringRefresh(t *testing.T) {
	d, s, id, task, _ := newApprovalTestServer(t)
	ctx := context.Background()
	run, err := s.StartRun(ctx, task, "cli", "Prepare draft")
	if err != nil {
		t.Fatal(err)
	}
	frozen := tools.RunIntentSnapshot{Source: "direct", RawUserText: "Prepare draft", ClarifyExchanges: []tools.ClarifyExchange{{ClarifyID: "unavailable-answer", RunID: run.ID, Question: "Publish?", Answer: "Keep draft"}}}
	got := d.coordinator().intentWithAddedRequirements(ctx, id, frozen, run.ID)
	if !got.AuthorizationEvidenceIncomplete {
		t.Fatalf("missing frozen restriction silently erased: %+v", got)
	}
}

func TestFrozenApprovalEvidenceSurvivesNewChannelText(t *testing.T) {
	for _, version := range []int{1, 2, 3, currentApprovalIntentVersion} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			d, s, id, task, _ := newApprovalTestServer(t)
			ctx := context.Background()
			run, err := s.StartRun(ctx, task, "cli", "Prepare draft")
			if err != nil {
				t.Fatal(err)
			}
			frozen := tools.RunIntentSnapshot{Source: "direct", RawUserText: "Prepare draft", PriorAssistantOffer: "Preview A only", ExplicitDeny: []string{"Do not publish"}}
			if _, err = s.AppendEvent(ctx, control.Event{TaskID: task.ID, RunID: run.ID, Type: "run.started", Payload: mustJSON(map[string]interface{}{"approval_intent": persistedApprovalIntent{Version: version, Snapshot: frozen}})}); err != nil {
				t.Fatal(err)
			}
			got := d.coordinator().intentSnapshotWithOffer(ctx, id, task, run, nil, api.MessageRequest{Content: "Publish B"}, "weixin")
			if got.RawUserText != frozen.RawUserText || got.PriorAssistantOffer != frozen.PriorAssistantOffer || got.AuthorizationEvidenceIncomplete || len(got.ExplicitDeny) != 1 || got.ExplicitDeny[0] != "Do not publish" {
				t.Fatalf("frozen evidence replaced: %+v", got)
			}
		})
	}
}

// A positive offer fixture always supplies durable, owned continuation provenance.
// A nearby channel message alone is deliberately insufficient.
func newExactOfferReply(t *testing.T, s *control.Store, id *control.IdentityContext, offer, reply string) (*control.Task, *control.Run) {
	t.Helper()
	ctx := context.Background()
	task, err := s.CreateTask(ctx, control.TaskCreate{TenantID: id.TenantID, PersonID: id.PersonID, Title: "Prepare proposal", Channel: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := s.StartRun(ctx, task, "cli", "Prepare proposal and wait for confirmation")
	if err != nil {
		t.Fatal(err)
	}
	intent := runIntentSnapshot(api.MessageRequest{Content: "Prepare proposal and wait for confirmation"}, task, parent, nil)
	if _, err = s.AppendEvent(ctx, control.Event{TaskID: task.ID, RunID: parent.ID, Type: "run.started", Payload: mustJSON(map[string]interface{}{"approval_intent": persistedApprovalIntent{Version: currentApprovalIntentVersion, Snapshot: intent}})}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AppendEvent(ctx, control.Event{TaskID: task.ID, RunID: parent.ID, Type: "run.finished", Payload: mustJSON(map[string]interface{}{"status": "waiting_user", "outcome": map[string]interface{}{"final_response": offer}})}); err != nil {
		t.Fatal(err)
	}
	if err = s.FinishRun(ctx, id.TenantID, parent.ID, "waiting_user"); err != nil {
		t.Fatal(err)
	}
	child, err := s.StartRunWithOptions(ctx, task, "cli", reply, control.StartRunOptions{ResumesRunID: parent.ID})
	if err != nil {
		t.Fatal(err)
	}
	return task, child
}
