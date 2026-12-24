package sessions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/jmoiron/sqlx"

	"backend/config"
	"backend/database"
	"backend/models"
	"backend/repos"
	"backend/supervisor"
)

const (
	// sessionLabelRole marks every container this package creates, so the
	// cleanup pass can find the leftovers of a previous backend process.
	sessionLabelRole = "codingtest.role"
	sessionRole      = "assessment-session"
	janitorInterval  = 30 * time.Second
)

// sessionKey identifies the one session a user may hold per assessment.
type sessionKey struct {
	userID       int64
	assessmentID int64
}

// Manager owns every live session of this process. Sessions are in-memory by
// design: a backend restart drops them and the next boot removes their
// containers. Submitted solutions live in the database and in git, so
// nothing of value is held here.
type Manager struct {
	cfg     *config.Config
	sup     *supervisor.Supervisor
	db      *sqlx.DB
	builder *Builder

	startMu sync.Mutex
	mu      sync.Mutex
	live    map[sessionKey]*Session
}

func NewManager(cfg *config.Config, sup *supervisor.Supervisor, db *sqlx.DB) *Manager {
	return &Manager{
		cfg:     cfg,
		sup:     sup,
		db:      db,
		builder: NewBuilder(sup, cfg),
		live:    map[sessionKey]*Session{},
	}
}

// Start returns the user's running session for an assessment, creating one in
// the background when none exists. It returns immediately with a session in
// the building state: the first build can take minutes, which is longer than
// the proxies in front of the API are willing to wait. Callers poll Current
// until the session is running or failed.
func (m *Manager) Start(ctx context.Context, user models.User, assessmentID int64) (*Session, error) {
	if session, ok := m.Current(user.ID, assessmentID); ok && session.View().State != StateFailed {
		return session, nil
	}

	detail, err := database.GetAssessmentDetail(ctx, m.db, assessmentID)
	if err != nil {
		if errors.Is(err, database.ErrNotFound) {
			return nil, ErrAssessmentGone
		}
		return nil, err
	}
	if detail.Kind != kindLeetcode {
		return nil, ErrUnsupported
	}
	chapter, ok := firstRunnableChapter(detail.Chapters)
	if !ok {
		return nil, ErrNotRunnable
	}
	sha, err := database.GetAssessmentMainCommit(ctx, m.db, assessmentID)
	if err != nil {
		return nil, err
	}
	if sha == "" {
		return nil, ErrNotSynced
	}

	m.startMu.Lock()
	defer m.startMu.Unlock()
	// Another request may have created the session while this one validated.
	if session, ok := m.Current(user.ID, assessmentID); ok && session.View().State != StateFailed {
		return session, nil
	}

	session := &Session{
		UserID:          user.ID,
		AssessmentID:    assessmentID,
		AssessmentTitle: detail.Title,
		Kind:            detail.Kind,
		ChapterID:       chapter.ID,
		ChapterTitle:    chapter.Title,
		TimeLimit:       detail.TimeLimitMinutes,
		CreatedAt:       time.Now(),
		State:           StateBuilding,
	}
	m.mu.Lock()
	m.live[sessionKey{user.ID, assessmentID}] = session
	m.mu.Unlock()

	go m.prepare(ctx, detail, sha, session)
	log.Printf("sessions: preparing environment for user %d on assessment %d", user.ID, assessmentID)
	return session, nil
}

// prepare builds the assessment environment and starts the session container
// in the background, then flips the session to running. It deliberately
// detaches from the caller's request context: the client that started the
// build is gone long before it finishes, and its disconnect must not cancel
// the work. The build timeout still applies.
func (m *Manager) prepare(parent context.Context, detail models.Assessment, sha string, session *Session) {
	assessmentID := detail.ID
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), m.cfg.AssessmentEnv.BuildTimeout)
	defer cancel()
	session.mu.Lock()
	session.cancel = cancel
	session.mu.Unlock()

	env, err := m.builder.Build(ctx, assessmentID, m.assessmentRepoDir(assessmentID), sha)
	if err != nil {
		m.fail(session, fmt.Errorf("build the environment: %w", err))
		return
	}
	chapter, ok := firstRunnableChapter(detail.Chapters)
	if !ok {
		m.fail(session, ErrNotRunnable)
		return
	}
	chapterDir := chapterDirPath(chapter)
	build, ok := env.chapter(chapterDir)
	if !ok {
		m.fail(session, fmt.Errorf("%w: chapter %s is missing from the built environment", ErrNotRunnable, chapterDir))
		return
	}
	// The session may have been abandoned while the image was building.
	if !m.isLive(session) {
		return
	}

	taskFile := path.Join(chapterDir, build.Task)
	sessionID := randomHex(16)
	spec := supervisor.ContainerSpec{
		Runtime:         "runsc",
		Cmd:             []string{"sleep", "infinity"},
		WorkDir:         "/",
		NetworkDisabled: true,
		MemoryBytes:     m.cfg.AssessmentEnv.MemoryBytes,
		NanoCPUs:        m.cfg.AssessmentEnv.NanoCPUs,
		PidsLimit:       m.cfg.AssessmentEnv.PidsLimit,
		Labels: map[string]string{
			sessionLabelRole:        sessionRole,
			"codingtest.assessment": strconv.FormatInt(assessmentID, 10),
			"codingtest.user":       strconv.FormatInt(session.UserID, 10),
			"codingtest.session":    sessionID,
		},
	}
	if err := m.sup.CreateContainer(env.Image, sessionID, spec); err != nil {
		m.fail(session, err)
		return
	}
	if err := m.sup.StartContainer(sessionID); err != nil {
		m.sup.RemoveContainer(sessionID)
		m.fail(session, err)
		return
	}
	content, err := m.sup.ReadFile(sessionID, "/workspace/"+taskFile)
	if err != nil {
		m.sup.RemoveContainer(sessionID)
		m.fail(session, fmt.Errorf("read the task file from the environment: %w", err))
		return
	}

	session.mu.Lock()
	session.ID = sessionID
	session.ChapterID = chapter.ID
	session.ChapterTitle = chapter.Title
	session.ChapterDir = chapterDir
	session.TaskFile = taskFile
	session.TimeLimit = detail.TimeLimitMinutes
	session.Deadline = time.Now().Add(m.sessionTTL(detail.TimeLimitMinutes))
	session.Content = string(content)
	session.specs = build.Specs
	session.State = StateRunning
	session.BuildErr = ""
	session.cancel = nil
	session.mu.Unlock()

	// Abandoned while the container was coming up.
	if !m.isLive(session) {
		m.sup.RemoveContainer(sessionID)
		return
	}
	log.Printf("sessions: started %s for user %d on assessment %d (%s, deadline %s)",
		sessionID, session.UserID, assessmentID, env.Image, time.Now().Add(m.sessionTTL(detail.TimeLimitMinutes)).Format(time.RFC3339))
}

// fail records why a background build could not produce a session. A build
// canceled on purpose (the user abandoned the session) is not an error.
func (m *Manager) fail(session *Session, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	log.Printf("sessions: environment for assessment %d failed: %v", session.AssessmentID, err)
	session.mu.Lock()
	session.State = StateFailed
	session.BuildErr = err.Error()
	session.mu.Unlock()
}

// isLive reports whether the session is still the one tracked for its user.
func (m *Manager) isLive(session *Session) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[sessionKey{session.UserID, session.AssessmentID}] == session
}

// Current returns the user's live session for an assessment. A session that
// has not started building its container yet has no deadline; only running
// sessions expire here, so callers never see a dead one.
func (m *Manager) Current(userID, assessmentID int64) (*Session, bool) {
	key := sessionKey{userID, assessmentID}
	m.mu.Lock()
	session, ok := m.live[key]
	m.mu.Unlock()
	if !ok {
		return nil, false
	}

	session.mu.Lock()
	running := session.State == StateRunning
	deadline := session.Deadline
	session.mu.Unlock()
	if running && time.Now().After(deadline) {
		m.mu.Lock()
		if m.live[key] != session {
			m.mu.Unlock()
			return nil, false
		}
		delete(m.live, key)
		m.mu.Unlock()
		go m.discard(session)
		return nil, false
	}
	return session, true
}

// WriteFile writes the editor contents into the session's task file.
func (m *Manager) WriteFile(session *Session, content string) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if err := m.checkAlive(session); err != nil {
		return err
	}
	if len(content) > maxFileBytes {
		return ErrFileTooLarge
	}
	if err := m.sup.WriteFile(session.ID, "/workspace/"+session.TaskFile, []byte(content)); err != nil {
		return err
	}
	session.Content = content
	return nil
}

// RunTests executes the chapter's compiled checks against the task file.
func (m *Manager) RunTests(ctx context.Context, session *Session) (TestReport, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	report := TestReport{Results: []TestResult{}, AllPassed: true}
	if err := m.checkAlive(session); err != nil {
		return report, err
	}
	if len(session.specs) == 0 {
		return report, ErrNotRunnable
	}

	var raw strings.Builder
	for _, spec := range session.specs {
		result, err := m.sup.Exec(session.ID, supervisor.ExecSpec{
			Cmd:     []string{"/workspace/" + spec.Exe},
			WorkDir: "/workspace/" + spec.WorkDir,
			Timeout: m.cfg.AssessmentEnv.ExecTimeout,
		})
		if result.Output != "" {
			raw.WriteString(result.Output)
			if !strings.HasSuffix(result.Output, "\n") {
				raw.WriteByte('\n')
			}
		}
		if err != nil {
			report.Raw = raw.String()
			return report, err
		}
		if result.ExitCode != 0 {
			report.AllPassed = false
		}
		report.Results = append(report.Results, parseChecks(result.Output)...)
	}
	for _, result := range report.Results {
		if !result.Passed {
			report.AllPassed = false
		}
	}
	report.Raw = raw.String()
	return report, nil
}

// Submit persists the task file as the user's solution for the assessment
// and ends the session.
func (m *Manager) Submit(ctx context.Context, user models.User, session *Session, public bool) (models.Solution, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if err := m.checkAlive(session); err != nil {
		return models.Solution{}, err
	}

	content, err := m.sup.ReadFile(session.ID, "/workspace/"+session.TaskFile)
	if err != nil {
		return models.Solution{}, err
	}
	sha, err := repos.CommitFiles(m.solutionRepoDir(session.AssessmentID, user.ID),
		map[string][]byte{session.TaskFile: content},
		solutionMessage(user, session),
		object.Signature{Name: user.Username, Email: user.Email, When: time.Now()})
	if err != nil {
		return models.Solution{}, err
	}
	solution, err := database.SaveSolution(ctx, m.db, session.AssessmentID, user.ID, sha, public)
	if err != nil {
		return models.Solution{}, err
	}

	m.mu.Lock()
	delete(m.live, sessionKey{user.ID, session.AssessmentID})
	m.mu.Unlock()
	m.discard(session)
	log.Printf("sessions: user %d submitted assessment %d as %s", user.ID, session.AssessmentID, sha)
	return solution, nil
}

// Abandon ends a session without persisting anything. A session whose build
// is still running is canceled.
func (m *Manager) Abandon(session *Session) error {
	key := sessionKey{session.UserID, session.AssessmentID}
	m.mu.Lock()
	if m.live[key] == session {
		delete(m.live, key)
	}
	m.mu.Unlock()
	return m.discard(session)
}

// Janitor ends sessions whose deadline passed. Run it in a goroutine for the
// lifetime of the process.
func (m *Manager) Janitor(ctx context.Context) {
	ticker := time.NewTicker(janitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			for _, session := range m.snapshot() {
				session.mu.Lock()
				running := session.State == StateRunning
				deadline := session.Deadline
				id := session.ID
				session.mu.Unlock()
				if !running || !now.After(deadline) {
					continue
				}
				log.Printf("sessions: session %s passed its deadline", id)
				if err := m.Abandon(session); err != nil {
					log.Printf("sessions: end expired session %s: %v", id, err)
				}
			}
		}
	}
}

// CleanupOrphans removes session containers left behind by a previous
// backend process. Run it once at boot.
func (m *Manager) CleanupOrphans(ctx context.Context) {
	containers, err := m.sup.ListContainers(ctx, map[string]string{sessionLabelRole: sessionRole})
	if err != nil {
		log.Printf("sessions: list leftover environments: %v", err)
		return
	}
	for _, container := range containers {
		if err := m.sup.RemoveDockerContainer(ctx, container.ID); err != nil {
			log.Printf("sessions: remove leftover environment %s: %v", container.ID, err)
			continue
		}
		log.Printf("sessions: removed leftover environment %s", container.ID)
	}
}

// checkAlive rejects work on a session that is still building, failed, or
// passed its deadline. Callers hold the session lock.
func (m *Manager) checkAlive(session *Session) error {
	switch session.State {
	case StateBuilding:
		return ErrSessionBuilding
	case StateFailed:
		return ErrSessionGone
	}
	if time.Now().After(session.Deadline) {
		return ErrSessionGone
	}
	return nil
}

// discard cancels a pending build and kills the container of a running
// session; callers have already removed it from the map.
func (m *Manager) discard(session *Session) error {
	session.mu.Lock()
	id := session.ID
	state := session.State
	cancel := session.cancel
	session.cancel = nil
	session.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if id == "" || state != StateRunning {
		return nil
	}
	if err := m.sup.RemoveContainer(id); err != nil {
		log.Printf("sessions: remove container of session %s: %v", id, err)
		return err
	}
	return nil
}

// snapshot lists the live sessions.
func (m *Manager) snapshot() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Session, 0, len(m.live))
	for _, session := range m.live {
		out = append(out, session)
	}
	return out
}

// sessionTTL is the assessment's own limit, falling back to the configured
// default when the assessment has none.
func (m *Manager) sessionTTL(timeLimitMinutes int) time.Duration {
	if timeLimitMinutes > 0 {
		return time.Duration(timeLimitMinutes) * time.Minute
	}
	return m.cfg.AssessmentEnv.SessionTTL
}

func (m *Manager) assessmentRepoDir(assessmentID int64) string {
	return filepath.Join(m.cfg.GitReposDir, filepath.FromSlash(models.AssessmentRepoID(assessmentID)+".git"))
}

func (m *Manager) solutionRepoDir(assessmentID, userID int64) string {
	return filepath.Join(m.cfg.GitReposDir, filepath.FromSlash(models.SolutionRepoID(assessmentID, userID)+".git"))
}

// firstRunnableChapter picks the earliest chapter that declares a task file.
func firstRunnableChapter(chapters []models.Chapter) (models.Chapter, bool) {
	var picked models.Chapter
	found := false
	for _, chapter := range chapters {
		if strings.TrimSpace(chapter.TaskFile) == "" {
			continue
		}
		if !found || chapter.Position < picked.Position {
			picked = chapter
			found = true
		}
	}
	return picked, found
}

// chapterDirPath mirrors the chapter directory naming of the layout:
// chapters/<position>_<title>.
func chapterDirPath(chapter models.Chapter) string {
	return fmt.Sprintf("chapters/%d_%s", chapter.Position, chapter.Title)
}

func solutionMessage(user models.User, session *Session) string {
	return fmt.Sprintf("solution: %s by %s\n\nAssessment: %s (id %d)\nChapter: %s\nTask file: %s\nSubmitted at: %s\n",
		session.AssessmentTitle, user.Username, session.AssessmentTitle, session.AssessmentID,
		session.ChapterTitle, session.TaskFile, time.Now().UTC().Format(time.RFC3339))
}

func randomHex(bytes int) string {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}
