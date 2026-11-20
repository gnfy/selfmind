package cli

import (
	"selfmind/internal/gateway/api"
	"selfmind/internal/kernel/llm"
	"strings"
	"testing"
)

func TestProviderResumeKeepsOwnSessionForegroundAndCompleteAnswer(t *testing.T) {
	for _, replay := range []bool{false, true} {
		m, _ := newApprovalTestModel()
		m.channel = "session-a"
		m.Update(MsgDaemonRunStarted{RunID: "child", Origin: "provider_wait", Presentation: "foreground", Input: "internal resume", Event: sessionRef("child", "start", "session-a", false)})
		if !m.daemonRunOwned || m.backgroundRunEvent(sessionRef("child", "", "session-a", true)) {
			t.Fatal("provider continuation lost interactive ownership")
		}
		answer := "Conclusion\n" + strings.Repeat("Observed fact. ", 200) + "\nUnfinished: none."
		if !replay {
			m.Update(MsgStream{Content: "partial commentary", Phase: llm.AssistantPhaseCommentary, Event: sessionRef("child", "", "session-a", true)})
		}
		m.Update(MsgDaemonRunFinished{RunID: "child", Status: "done", Summary: "short summary", FinalAnswer: answer, Event: sessionRef("child", "finish", "session-a", false)})
		count := 0
		for _, msg := range m.messages {
			if msg.Role == "assistant" && msg.Content == answer {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("complete answer count=%d (replay=%v)", count, replay)
		}
		m.Update(MsgDaemonRunFinished{RunID: "child", Status: "done", FinalAnswer: answer, Event: sessionRef("child", "finish", "session-a", false)})
		count = 0
		for _, msg := range m.messages {
			if msg.Content == answer {
				count++
			}
		}
		if count != 1 {
			t.Fatal("terminal replay duplicated the answer")
		}
	}
}

func TestForeignProviderResumeCannotTakeForeground(t *testing.T) {
	m, _ := newApprovalTestModel()
	m.channel = "session-a"
	m.Update(MsgDaemonRunStarted{RunID: "foreign", Presentation: "foreground", Origin: "provider_wait", Event: sessionRef("foreign", "start", "session-b", false)})
	m.Update(MsgDaemonRunFinished{RunID: "foreign", FinalAnswer: "private conclusion", Status: "done", Event: sessionRef("foreign", "finish", "session-b", false)})
	if m.daemonRunOwned || m.daemonRunActive {
		t.Fatal("foreign continuation took the terminal")
	}
	for _, msg := range m.messages {
		if strings.Contains(msg.Content, "private conclusion") {
			t.Fatal("foreign answer leaked")
		}
	}
}

func TestLateParentReplyDoesNotFinalizeChildStream(t *testing.T) {
	m, _ := newApprovalTestModel()
	m.channel = "session-a"
	m.Update(MsgDaemonRunStarted{RunID: "child", Presentation: "foreground", Origin: "provider_wait", Event: sessionRef("child", "start", "session-a", false)})
	m.Update(MsgStream{Content: "child live output", Event: sessionRef("child", "", "session-a", true)})
	m.Update(MsgAgentDone{Response: "Waiting for provider", Turn: &api.TurnStatus{RunID: "parent"}})
	if m.daemonRunID != "child" || !m.daemonRunOwned || !strings.Contains(m.processState().previewContent(), "child live output") {
		t.Fatal("late parent reply erased child progress")
	}
}

func TestLateStreamAfterRunFinishedDoesNotLeakIntoNextTurn(t *testing.T) {
	m, _ := newApprovalTestModel()
	m.channel = "session-a"

	const prevAnswer = "RUQX-1641 段 2 已执行完成，前端生产已上线，本单闭环\n\nObserved condition: met."
	m.Update(MsgDaemonRunStarted{
		RunID:        "run-1641",
		Presentation: "foreground",
		Origin:       "provider_wait",
		Event:        sessionRef("run-1641", "evt-start-1641", "session-a", false),
	})
	m.Update(MsgDaemonRunFinished{
		RunID:       "run-1641",
		Status:      "done",
		FinalAnswer: prevAnswer,
		Event:       sessionRef("run-1641", "evt-finish-1641", "session-a", false),
	})

	// Late assistant.delta from run-1641 arriving after run.finished while idle.
	m.Update(MsgStream{
		Content: prevAnswer,
		Phase:   llm.AssistantPhaseFinalAnswer,
		Event:   uiEventRef{Source: eventSourceDaemon, RunID: "run-1641", LiveSeq: 1, Channel: "session-a", Detail: true},
	})
	if m.processState().HasStreamContent() {
		t.Fatalf("late stream after run.finished populated live process surface: %q", m.processState().previewContent())
	}

	// Simulate the user starting the next request (RUQX-1643) before run-1643's run.started arrives.
	m.detachWatchedRunForNewTurn()
	m.flushStaleLiveStream()
	m.addMessage("user", "git仓库创建, 名称: cw-bridge-epuser-svc, 工单: RUQX-1643")
	m.localRequestActive = true
	m.localRequestInput = "git仓库创建, 名称: cw-bridge-epuser-svc, 工单: RUQX-1643"
	m.runStatus = "working"

	// Another late delta from run-1641 arriving while the new turn is already "working".
	m.Update(MsgStream{
		Content: prevAnswer,
		Phase:   llm.AssistantPhaseFinalAnswer,
		Event:   uiEventRef{Source: eventSourceDaemon, RunID: "run-1641", LiveSeq: 2, Channel: "session-a", Detail: true},
	})
	if m.processState().HasStreamContent() {
		t.Fatalf("late stream from finished run leaked into new turn's live process surface: %q", m.processState().previewContent())
	}

	// Once run-1643 starts, only run-1643's stream is accepted.
	m.Update(MsgDaemonRunStarted{
		RunID:        "run-1643",
		Presentation: "foreground",
		Input:        m.localRequestInput,
		Event:        sessionRef("run-1643", "evt-start-1643", "session-a", false),
	})
	m.Update(MsgStream{
		Content: "stale 1641 delta",
		Event:   uiEventRef{Source: eventSourceDaemon, RunID: "run-1641", LiveSeq: 3, Channel: "session-a", Detail: true},
	})
	if m.processState().HasStreamContent() {
		t.Fatalf("stale run-1641 delta accepted during run-1643: %q", m.processState().previewContent())
	}
}

func TestFlushStaleLiveStreamDeduplicatesCommittedFinalAnswerBeforeNewTurn(t *testing.T) {
	m, _ := newApprovalTestModel()
	const prevAnswer = "RUQX-1641 final conclusion"
	m.appendAssistantResponse(prevAnswer, llm.AssistantPhaseFinalAnswer)
	m.processState().Update(processEvent{
		kind:    processStreamDelta,
		content: prevAnswer,
		phase:   llm.AssistantPhaseFinalAnswer,
	})

	m.flushStaleLiveStream()
	m.addMessage("user", "RUQX-1643 new request")

	if m.processState().HasStreamContent() {
		t.Fatalf("stale stream content remained in processSurface: %q", m.processState().previewContent())
	}
	assistantCount := 0
	for _, msg := range m.messages {
		if msg.Role == "assistant" && msg.Content == prevAnswer {
			assistantCount++
		}
	}
	if assistantCount != 1 {
		t.Fatalf("assistantCount=%d, want 1 (messages=%+v)", assistantCount, m.messages)
	}
	if got := m.messages[len(m.messages)-1]; got.Role != "user" || got.Content != "RUQX-1643 new request" {
		t.Fatalf("last message=%+v, want user message", got)
	}
}
