package cli

import (
	"fmt"
	"strings"

	"selfmind/internal/kernel/llm"
)

type eventSource uint8

const (
	eventSourceTurn eventSource = iota
	eventSourceWatch
	eventSourceDaemon
)

// uiEventRef keeps daemon event identity intact until the reducer applies it.
// Watcher callbacks and the local turn stream share Bubble Tea's message queue,
// so source and run ownership must be checked at reduction time.
type uiEventRef struct {
	Source  eventSource
	RunID   string
	EventID string
	Cursor  int64
	LiveSeq uint64
	// Channel is the session the event concerns. Detail marks a run's text,
	// tool, plan or usage event, which only its own session renders.
	Channel string
	Detail  bool
}

func eventRefFromStream(event llm.StreamEvent, source eventSource) uiEventRef {
	return uiEventRef{
		Source:  source,
		RunID:   strings.TrimSpace(event.RunID),
		EventID: strings.TrimSpace(event.EventID),
		Cursor:  event.Cursor,
		LiveSeq: event.LiveSeq,
		Channel: strings.TrimSpace(event.Channel),
	}
}

func (r uiEventRef) key() string {
	if r.EventID != "" {
		return "event:" + r.EventID
	}
	if r.RunID != "" && r.LiveSeq > 0 {
		return fmt.Sprintf("live:%s:%d", r.RunID, r.LiveSeq)
	}
	return ""
}

func (m *uiModel) acceptEvent(ref uiEventRef) bool {
	if m.foreignDetail(ref) {
		return false
	}
	if ref.Source == eventSourceWatch {
		if !m.watchingRun {
			return false
		}
		if m.watchedRunID != "" && ref.RunID != m.watchedRunID {
			return false
		}
	}
	key := ref.key()
	if key == "" {
		return true
	}
	if m.seenEventKeys == nil {
		m.seenEventKeys = make(map[string]struct{})
	}
	if _, exists := m.seenEventKeys[key]; exists {
		return false
	}
	m.seenEventKeys[key] = struct{}{}
	m.seenEventOrder = append(m.seenEventOrder, key)
	const maxSeenEvents = 2048
	if len(m.seenEventOrder) > maxSeenEvents {
		drop := len(m.seenEventOrder) - maxSeenEvents
		for _, old := range m.seenEventOrder[:drop] {
			delete(m.seenEventKeys, old)
		}
		m.seenEventOrder = append([]string(nil), m.seenEventOrder[drop:]...)
	}
	return true
}

// currentRunEvent reports whether a live detail event (stream delta, activity,
// tool call, or plan snapshot) belongs to the run this surface currently
// projects. Once a run reaches a terminal status or its daemon run has stopped,
// trailing events for that run must not repopulate the live process surface.
func (m *uiModel) currentRunEvent(ref uiEventRef) bool {
	if isTerminalRunStatus(m.runStatus) {
		return false
	}
	if ref.Source == eventSourceWatch {
		return m.watchingRun && (m.watchedRunID == "" || ref.RunID == "" || ref.RunID == m.watchedRunID)
	}
	if ref.Source == eventSourceDaemon && !m.daemonRunActive && !m.localRequestActive {
		return false
	}
	if m.daemonRunID != "" && ref.RunID != "" {
		if m.daemonRunActive {
			return ref.RunID == m.daemonRunID
		}
		return ref.RunID != m.daemonRunID
	}
	return true
}

// currentToolEvent reports whether an unmatched tool completion belongs to the
// run this surface currently projects. It is intentionally stricter than
// acceptEvent: durable person streams may deliver a late event from an older
// run, which must not become an orphan row under the new active run.
func (m *uiModel) currentToolEvent(ref uiEventRef) bool {
	return m.currentRunEvent(ref)
}
