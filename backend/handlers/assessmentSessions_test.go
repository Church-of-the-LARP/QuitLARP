package handlers

import (
	"testing"
	"time"

	"backend/sessions"
)

func TestSolveSessionOutputBuilding(t *testing.T) {
	out := solveSessionOutput(&sessions.Session{
		AssessmentID:    7,
		ChapterID:       3,
		ChapterTitle:    "two-sum",
		State:           sessions.StateBuilding,
		TimeLimit:       30,
		AssessmentTitle: "Two Sum",
	})
	body := out.Body.Session

	if body.Status != sessions.StateBuilding {
		t.Errorf("status = %q, want %q", body.Status, sessions.StateBuilding)
	}
	if body.Deadline != "" {
		t.Errorf("deadline = %q, want empty while building", body.Deadline)
	}
	if body.FileName != "" {
		t.Errorf("fileName = %q, want empty while building", body.FileName)
	}
	if body.TaskFile != "" {
		t.Errorf("taskFile = %q, want empty while building", body.TaskFile)
	}
	if body.TimeLimitMinutes == nil || *body.TimeLimitMinutes != 30 {
		t.Errorf("timeLimitMinutes = %v, want 30", body.TimeLimitMinutes)
	}
}

func TestSolveSessionOutputRunning(t *testing.T) {
	deadline := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	out := solveSessionOutput(&sessions.Session{
		ID:           "abc",
		AssessmentID: 7,
		ChapterID:    3,
		ChapterTitle: "two-sum",
		TaskFile:     "chapters/1_two-sum/glue/two_sum_functions.py",
		Content:      "def two_sum():\n    pass\n",
		Deadline:     deadline,
		State:        sessions.StateRunning,
	})
	body := out.Body.Session

	if body.Status != sessions.StateRunning {
		t.Errorf("status = %q, want %q", body.Status, sessions.StateRunning)
	}
	if body.FileName != "two_sum_functions.py" {
		t.Errorf("fileName = %q, want the base name of the task file", body.FileName)
	}
	if body.Deadline != deadline.Format(time.RFC3339) {
		t.Errorf("deadline = %q, want %q", body.Deadline, deadline.Format(time.RFC3339))
	}
	if body.Content != "def two_sum():\n    pass\n" {
		t.Errorf("content = %q", body.Content)
	}
	if body.TimeLimitMinutes != nil {
		t.Errorf("timeLimitMinutes = %v, want null when unlimited", *body.TimeLimitMinutes)
	}
}

func TestSolveSessionOutputFailedKeepsError(t *testing.T) {
	out := solveSessionOutput(&sessions.Session{
		AssessmentID: 7,
		State:        sessions.StateFailed,
		BuildErr:     "build the environment: boom",
	})
	if out.Body.Session.Error != "build the environment: boom" {
		t.Errorf("error = %q, want the build failure", out.Body.Session.Error)
	}
	if out.Body.Session.Status != sessions.StateFailed {
		t.Errorf("status = %q, want %q", out.Body.Session.Status, sessions.StateFailed)
	}
}
