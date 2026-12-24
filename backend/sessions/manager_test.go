package sessions

import (
	"testing"
	"time"
)

func newTestManager(sessions ...*Session) *Manager {
	m := &Manager{live: map[sessionKey]*Session{}}
	for _, session := range sessions {
		m.live[sessionKey{session.UserID, session.AssessmentID}] = session
	}
	return m
}

func TestCurrentKeepsBuildingSession(t *testing.T) {
	session := &Session{UserID: 1, AssessmentID: 2, State: StateBuilding}
	m := newTestManager(session)

	got, ok := m.Current(1, 2)
	if !ok || got != session {
		t.Fatalf("Current returned (%v, %v), want the building session", got, ok)
	}
}

func TestCurrentKeepsFailedSession(t *testing.T) {
	session := &Session{UserID: 1, AssessmentID: 2, State: StateFailed, BuildErr: "boom"}
	m := newTestManager(session)

	got, ok := m.Current(1, 2)
	if !ok || got != session {
		t.Fatalf("Current returned (%v, %v), want the failed session", got, ok)
	}
	if view := got.View(); view.State != StateFailed || view.BuildErr != "boom" {
		t.Fatalf("View = %+v, want the failed state and its error", view)
	}
}

func TestCurrentExpiresRunningSession(t *testing.T) {
	session := &Session{
		UserID:       1,
		AssessmentID: 2,
		State:        StateRunning,
		Deadline:     time.Now().Add(-time.Minute),
	}
	m := newTestManager(session)

	if _, ok := m.Current(1, 2); ok {
		t.Fatal("Current returned an expired running session")
	}
	if _, tracked := m.live[sessionKey{1, 2}]; tracked {
		t.Fatal("expired session is still tracked")
	}
}

func TestAbandonBuildingSessionCancelsBuild(t *testing.T) {
	canceled := false
	session := &Session{
		UserID:       1,
		AssessmentID: 2,
		State:        StateBuilding,
		cancel:       func() { canceled = true },
	}
	m := newTestManager(session)

	if err := m.Abandon(session); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if !canceled {
		t.Error("Abandon did not cancel the pending build")
	}
	if _, ok := m.Current(1, 2); ok {
		t.Error("abandoned session is still tracked")
	}
}
