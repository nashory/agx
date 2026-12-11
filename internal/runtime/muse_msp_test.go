package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nashory/agx/internal/db"
	agxdiscord "github.com/nashory/agx/internal/discord"
	"github.com/nashory/agx/internal/museapp"
)

func TestEnsureMuseSharesConcurrentColdStart(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	fake := newFakeMuseRuntime()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	service.agents.startMuse = func(context.Context, museHostKey) (museRuntime, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return fake, nil
	}

	results := make(chan museRuntime, 2)
	errs := make(chan error, 2)
	go func() {
		client, err := service.agents.ensureMuse(context.Background(), museHostKey{projectPath: "/repo"})
		results <- client
		errs <- err
	}()
	<-started
	go func() {
		client, err := service.agents.ensureMuse(context.Background(), museHostKey{projectPath: "/repo"})
		results <- client
		errs <- err
	}()
	close(release)

	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		if client := <-results; client != fake {
			t.Fatalf("client = %T, want shared fake runtime", client)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Muse starts = %d, want 1", got)
	}
}

func TestEnsureMuseSessionRetriesWithoutStaleCursor(t *testing.T) {
	store, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.EnsureProject(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(project.ID, "muse stale cursor", nil, "muse", db.StatusWaiting)
	if err != nil {
		t.Fatal(err)
	}
	sessionID, staleCursor, streamKind := "session-1", "stale-cursor", museStreamKind
	if err := store.UpdateTaskAgentStream(task.ID, &sessionID, &staleCursor, &streamKind); err != nil {
		t.Fatal(err)
	}
	task, _ = store.GetTask(task.ID)
	fake := newFakeMuseRuntime()
	fake.resumeErr = &museapp.CallError{Code: -32011, Message: "this cursor is not valid on this host"}
	fake.resumeResult = museapp.SessionResponse{Session: museapp.Session{ID: sessionID}, ViewCursor: "fresh-cursor"}
	service := NewService("test")
	service.store = store

	got, err := service.agents.ensureMuseSession(context.Background(), fake, task, project)
	if err != nil {
		t.Fatal(err)
	}
	if got != sessionID || len(fake.resumeCursors) != 2 || fake.resumeCursors[0] != staleCursor || fake.resumeCursors[1] != "" {
		t.Fatalf("resume result=%q cursors=%v", got, fake.resumeCursors)
	}
	updated, err := store.GetTask(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.AgentEventCursor == nil || *updated.AgentEventCursor != "fresh-cursor" {
		t.Fatalf("persisted cursor = %v, want fresh-cursor", updated.AgentEventCursor)
	}
}

func TestEnsureMuseSessionReattachesWhenCursorlessResumeIsRejected(t *testing.T) {
	store, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.EnsureProject(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(project.ID, "muse host cursor", nil, "muse", db.StatusWaiting)
	if err != nil {
		t.Fatal(err)
	}
	sessionID, staleCursor, streamKind := "session-2", "other-host-cursor", museStreamKind
	if err := store.UpdateTaskAgentStream(task.ID, &sessionID, &staleCursor, &streamKind); err != nil {
		t.Fatal(err)
	}
	task, _ = store.GetTask(task.ID)
	staleErr := &museapp.CallError{Code: -32011, Message: "this cursor is not valid on this host"}
	freshCursor := "page-head"
	fake := newFakeMuseRuntime()
	fake.resumeErrs = []error{staleErr, staleErr}
	fake.viewSubscribeResult = museapp.ViewSubscribeResponse{ViewCursor: freshCursor}
	service := NewService("test")
	service.store = store

	got, err := service.agents.ensureMuseSession(context.Background(), fake, task, project)
	if err != nil {
		t.Fatal(err)
	}
	if got != sessionID || !reflect.DeepEqual(fake.resumeCursors, []string{staleCursor, ""}) {
		t.Fatalf("resume result=%q cursors=%v", got, fake.resumeCursors)
	}
	if !reflect.DeepEqual(fake.pageCursors, []string{""}) || !reflect.DeepEqual(fake.subscribeAfter, []string{""}) {
		t.Fatalf("page cursors=%v subscribe after=%v", fake.pageCursors, fake.subscribeAfter)
	}
	updated, _ := store.GetTask(task.ID)
	if updated.AgentEventCursor == nil || *updated.AgentEventCursor != freshCursor {
		t.Fatalf("persisted cursor = %v, want %q", updated.AgentEventCursor, freshCursor)
	}
}

type fakeMuseRuntime struct {
	closed              atomic.Bool
	events              chan museapp.Notification
	sessionID           string
	workspace           string
	startedText         string
	startIfBusy         string
	turnWorkspace       string
	steeredText         string
	interruptedTurn     string
	interrupted         chan string
	approvalChoice      string
	questionLabel       string
	questionAnswers     []museapp.UserInputAnswer
	turnStartErr        error
	resumeErr           error
	resumeErrs          []error
	resumeResult        museapp.SessionResponse
	resumeCursors       []string
	viewPageResult      museapp.ViewPageResponse
	viewSubscribeResult museapp.ViewSubscribeResponse
	pageCursors         []string
	subscribeAfter      []string
}

func newFakeMuseRuntime() *fakeMuseRuntime {
	return &fakeMuseRuntime{events: make(chan museapp.Notification, 16), interrupted: make(chan string, 4)}
}

func (f *fakeMuseRuntime) Initialize(context.Context) (museapp.InitializeResponse, error) {
	return museapp.InitializeResponse{}, nil
}
func (f *fakeMuseRuntime) SessionStart(_ context.Context, sessionID, workspace string, _ bool) (museapp.SessionResponse, error) {
	f.sessionID, f.workspace = sessionID, workspace
	return museapp.SessionResponse{Session: museapp.Session{ID: sessionID}}, nil
}
func (f *fakeMuseRuntime) SessionResume(_ context.Context, _ string, cursor string) (museapp.SessionResponse, error) {
	f.resumeCursors = append(f.resumeCursors, cursor)
	if len(f.resumeErrs) != 0 {
		err := f.resumeErrs[0]
		f.resumeErrs = f.resumeErrs[1:]
		return museapp.SessionResponse{}, err
	}
	if f.resumeErr != nil {
		err := f.resumeErr
		f.resumeErr = nil
		return museapp.SessionResponse{}, err
	}
	if strings.TrimSpace(f.resumeResult.Session.ID) != "" {
		return f.resumeResult, nil
	}
	return museapp.SessionResponse{}, &museapp.CallError{Code: -32020, Message: "session not found"}
}
func (f *fakeMuseRuntime) ViewPage(_ context.Context, _ string, cursor string, _ int) (museapp.ViewPageResponse, error) {
	f.pageCursors = append(f.pageCursors, cursor)
	return f.viewPageResult, nil
}
func (f *fakeMuseRuntime) ViewSubscribe(_ context.Context, _ string, after string) (museapp.ViewSubscribeResponse, error) {
	f.subscribeAfter = append(f.subscribeAfter, after)
	return f.viewSubscribeResult, nil
}
func (f *fakeMuseRuntime) ViewUnsubscribe(context.Context, string) error { return nil }
func (f *fakeMuseRuntime) TurnStart(_ context.Context, _ string, text, ifBusy, workspace string) (museapp.TurnResponse, error) {
	f.startedText = text
	f.startIfBusy = ifBusy
	f.turnWorkspace = workspace
	if f.turnStartErr != nil {
		err := f.turnStartErr
		f.turnStartErr = nil
		return museapp.TurnResponse{}, err
	}
	return museapp.TurnResponse{TurnID: museapp.NewCommandID(), Status: "accepted"}, nil
}

func TestMuseMSPQueuesFollowUpInsteadOfSteeringFinishingTurn(t *testing.T) {
	store, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.EnsureProject(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTaskRuntimeModeInterface(db.NewTaskID(), project.ID, "muse", nil, "muse", true, db.TaskInterfaceDiscord, db.StatusActive, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService("test")
	service.store = store
	fake := newFakeMuseRuntime()
	service.agents.startMuse = func(context.Context, museHostKey) (museRuntime, error) { return fake, nil }
	service.agents.mu.Lock()
	service.agents.activeTurns[task.ID] = "finishing-turn"
	service.agents.mu.Unlock()
	t.Cleanup(func() { _ = service.agents.Close() })

	if err := service.agents.startMuseMSPTurn(context.Background(), task, project, "follow up"); err != nil {
		t.Fatal(err)
	}
	if fake.startedText != "follow up" || fake.startIfBusy != "queue" {
		t.Fatalf("TurnStart text=%q ifBusy=%q, want queued follow-up", fake.startedText, fake.startIfBusy)
	}
	if fake.turnWorkspace != project.Path {
		t.Fatalf("TurnStart workspace=%q, want %q", fake.turnWorkspace, project.Path)
	}
	if fake.steeredText != "" {
		t.Fatalf("TurnSteer received %q", fake.steeredText)
	}
	service.agents.mu.Lock()
	activeTurn := service.agents.activeTurns[task.ID]
	service.agents.mu.Unlock()
	if activeTurn != "finishing-turn" {
		t.Fatalf("active turn = %q, want the currently running turn until Muse starts the queue", activeTurn)
	}
}

func TestMuseOversizedContextStartsFreshSessionWithTranscriptHandoff(t *testing.T) {
	store, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.EnsureProject(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(project.ID, "muse handoff", nil, "muse", db.StatusWaiting)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendTaskTranscriptMessage(task.ID, "assistant", "keep this decision", nil, nil); err != nil {
		t.Fatal(err)
	}
	service := NewService("test")
	service.store = store
	fake := newFakeMuseRuntime()
	fake.turnStartErr = errors.New("prompt is too long")
	service.agents.startMuse = func(context.Context, museHostKey) (museRuntime, error) { return fake, nil }
	t.Cleanup(func() { _ = service.agents.Close() })

	if err := service.agents.startMuseMSPTurn(context.Background(), task, project, "continue"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fake.startedText, "[assistant]\nkeep this decision") || !strings.HasSuffix(fake.startedText, "[current user request]\ncontinue") {
		t.Fatalf("handoff prompt = %q", fake.startedText)
	}
}

func TestMuseMSPInterruptsTurnBlockingQueuedFollowUp(t *testing.T) {
	previousGracePeriod := museQueuedMessageGracePeriod
	museQueuedMessageGracePeriod = 20 * time.Millisecond
	t.Cleanup(func() { museQueuedMessageGracePeriod = previousGracePeriod })

	store, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.EnsureProject(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTaskRuntimeModeInterface(db.NewTaskID(), project.ID, "muse", nil, "muse", true, db.TaskInterfaceDiscord, db.StatusActive, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService("test")
	service.store = store
	fake := newFakeMuseRuntime()
	service.agents.startMuse = func(context.Context, museHostKey) (museRuntime, error) { return fake, nil }
	service.agents.mu.Lock()
	service.agents.activeTurns[task.ID] = "blocked-turn"
	service.agents.mu.Unlock()
	t.Cleanup(func() { _ = service.agents.Close() })

	if err := service.agents.startMuseMSPTurn(context.Background(), task, project, "is it done?"); err != nil {
		t.Fatal(err)
	}
	select {
	case interrupted := <-fake.interrupted:
		if interrupted != "blocked-turn" {
			t.Fatalf("interrupted turn = %q, want blocked-turn", interrupted)
		}
	case <-time.After(time.Second):
		t.Fatal("Muse turn blocking the queued follow-up was not interrupted")
	}
}
func (f *fakeMuseRuntime) TurnSteer(_ context.Context, _, _ string, text string) (museapp.TurnResponse, error) {
	f.steeredText = text
	return museapp.TurnResponse{TurnID: museapp.NewCommandID()}, nil
}
func (f *fakeMuseRuntime) TurnInterrupt(_ context.Context, _, turnID string) error {
	f.interruptedTurn = turnID
	f.interrupted <- turnID
	return nil
}
func (f *fakeMuseRuntime) ApprovalDecide(_ context.Context, _, _ string, _ any, choice string) error {
	f.approvalChoice = choice
	return nil
}
func (f *fakeMuseRuntime) UserInputAnswer(_ context.Context, _, _ string, answers []museapp.UserInputAnswer) error {
	f.questionAnswers = answers
	if len(answers) != 0 {
		f.questionLabel = answers[len(answers)-1].Value
	}
	return nil
}
func (f *fakeMuseRuntime) Respond(museapp.Notification, any) error { return nil }
func (f *fakeMuseRuntime) Events() <-chan museapp.Notification     { return f.events }
func (f *fakeMuseRuntime) RecentStderr() string                    { return "" }
func (f *fakeMuseRuntime) Close() error                            { f.closed.Store(true); return nil }

func TestMuseMSPStartsSessionAndTurn(t *testing.T) {
	store, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.EnsureProject(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTaskRuntimeModeInterface(db.NewTaskID(), project.ID, "muse", nil, "muse", true, db.TaskInterfaceDiscord, db.StatusWaiting, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService("test")
	service.store = store
	fake := newFakeMuseRuntime()
	startedAllMighty := false
	service.agents.startMuse = func(_ context.Context, key museHostKey) (museRuntime, error) {
		startedAllMighty = key.allMighty
		return fake, nil
	}
	t.Cleanup(func() { _ = service.agents.Close() })

	if err := service.agents.startMuseMSPTurn(context.Background(), task, project, "hello"); err != nil {
		t.Fatal(err)
	}
	if fake.startedText != "hello" || fake.sessionID == "" || fake.workspace == "" {
		t.Fatalf("fake = %#v", fake)
	}
	if !startedAllMighty {
		t.Fatal("all-mighty task used the sandboxed Muse host")
	}
	updated, err := store.GetTask(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.AgentStreamKind == nil || *updated.AgentStreamKind != museapp.StreamKind || updated.AgentThreadID == nil {
		t.Fatalf("updated task = %#v", updated)
	}
}

func TestMuseMSPResolvesPendingApproval(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	fake := newFakeMuseRuntime()
	notification := museapp.Notification{Method: museapp.NotifyApprovalRequested, Params: json.RawMessage(`{"sessionId":"session","approvalId":"approval","currentRequirementId":{"approvalId":"approval","sourceIndex":0},"availableChoices":[{"choiceId":"allow-once","label":"Allow once"}]}`)}
	service.agents.rememberMuseApproval("task", notification)
	resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "Allow once")
	if err != nil || !resolved || fake.approvalChoice != "allow-once" {
		t.Fatalf("resolved=%v choice=%q err=%v", resolved, fake.approvalChoice, err)
	}
}

func TestMuseMSPCollectsEveryUserInputAnswer(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	fake := newFakeMuseRuntime()
	notification := museapp.Notification{Method: museapp.NotifyUserInputRequested, Params: json.RawMessage(`{"sessionId":"session","userInputId":"input","questions":[{"id":"q1","header":"First","question":"Pick one","options":[{"label":"A"}]},{"id":"q2","header":"Second","question":"Explain","options":[]}]}`)}
	service.agents.rememberMuseQuestion("task", notification)
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "A"); err != nil || !resolved {
		t.Fatalf("first answer resolved=%v err=%v", resolved, err)
	}
	if len(fake.questionAnswers) != 0 {
		t.Fatalf("answers sent too early: %#v", fake.questionAnswers)
	}
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "details"); err != nil || !resolved {
		t.Fatalf("second answer resolved=%v err=%v", resolved, err)
	}
	if len(fake.questionAnswers) != 2 || fake.questionAnswers[0].QuestionID != "q1" || fake.questionAnswers[1].QuestionID != "q2" {
		t.Fatalf("answers = %#v", fake.questionAnswers)
	}
}

func TestMuseMSPQueuesPendingApprovals(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	fake := newFakeMuseRuntime()
	service.agents.rememberMuseApproval("task", museapp.Notification{Method: museapp.NotifyApprovalRequested, Params: json.RawMessage(`{"sessionId":"session","approvalId":"first","currentRequirementId":1,"availableChoices":[{"choiceId":"first-yes","label":"Allow first"}]}`)})
	service.agents.rememberMuseApproval("task", museapp.Notification{Method: museapp.NotifyApprovalRequested, Params: json.RawMessage(`{"sessionId":"session","approvalId":"second","currentRequirementId":2,"availableChoices":[{"choiceId":"second-yes","label":"Allow second"}]}`)})
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "Allow first"); err != nil || !resolved || fake.approvalChoice != "first-yes" {
		t.Fatalf("first approval resolved=%v choice=%q err=%v", resolved, fake.approvalChoice, err)
	}
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "Allow second"); err != nil || !resolved || fake.approvalChoice != "second-yes" {
		t.Fatalf("second approval resolved=%v choice=%q err=%v", resolved, fake.approvalChoice, err)
	}
}

func TestMuseMSPTreatsStalePromptTokenAsFollowUp(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	fake := newFakeMuseRuntime()
	first := museapp.Notification{Method: museapp.NotifyApprovalRequested, Params: json.RawMessage(`{"sessionId":"session","approvalId":"first","currentRequirementId":1,"availableChoices":[{"choiceId":"first-yes","label":"Allow"}]}`)}
	second := museapp.Notification{Method: museapp.NotifyApprovalRequested, Params: json.RawMessage(`{"sessionId":"session","approvalId":"second","currentRequirementId":2,"availableChoices":[{"choiceId":"second-yes","label":"Allow"}]}`)}
	service.agents.rememberMuseApproval("task", first)
	service.agents.rememberMuseApproval("task", second)
	firstToken := agxdiscord.PromptToken("first")
	if _, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "Allow", firstToken); err != nil {
		t.Fatal(err)
	}
	fake.approvalChoice = ""
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "Allow", firstToken); resolved || err != nil {
		t.Fatalf("stale choice resolved=%v err=%v, want normal follow-up fallback", resolved, err)
	}
	if fake.approvalChoice != "" {
		t.Fatalf("stale choice reached Muse: %q", fake.approvalChoice)
	}
}

func TestMuseMSPValidatesMultipleSelectionBounds(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	fake := newFakeMuseRuntime()
	service.agents.rememberMuseQuestion("task", museapp.Notification{Method: museapp.NotifyUserInputRequested, Params: json.RawMessage(`{"sessionId":"session","userInputId":"input","questions":[{"id":"q","question":"Pick two","selection":{"mode":"multiple","minSelections":2,"maxSelections":2},"options":[{"label":"A"},{"label":"B"},{"label":"C"}]}]}`)})
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "A"); !resolved || err == nil {
		t.Fatalf("single answer resolved=%v err=%v", resolved, err)
	}
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "A, A"); !resolved || err == nil {
		t.Fatalf("duplicate answer resolved=%v err=%v", resolved, err)
	}
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "A, B, unknown"); !resolved || err == nil {
		t.Fatalf("unknown answer resolved=%v err=%v", resolved, err)
	}
	if resolved, err := service.agents.resolveMusePrompt(context.Background(), fake, "task", "A, B"); err != nil || !resolved {
		t.Fatalf("multiple answer resolved=%v err=%v", resolved, err)
	}
	if len(fake.questionAnswers) != 1 || len(fake.questionAnswers[0].Values) != 2 {
		t.Fatalf("answers = %#v", fake.questionAnswers)
	}
}

func TestMuseMSPIgnoresStaleTurnCompletionForTaskStatus(t *testing.T) {
	store, err := db.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.EnsureProject(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTaskRuntimeModeInterface(db.NewTaskID(), project.ID, "muse", nil, "muse", false, db.TaskInterfaceDiscord, db.StatusActive, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService("test")
	service.store = store
	t.Cleanup(func() { _ = service.agents.Close() })
	fake := newFakeMuseRuntime()
	service.agents.rememberThread(task.ID, "session")
	service.agents.mu.Lock()
	service.agents.activeTurns[task.ID] = "new-turn"
	service.agents.mu.Unlock()
	go service.agents.forwardMuseEvents(fake)
	fake.events <- museapp.Notification{Method: museapp.NotifyTurnCompleted, Params: json.RawMessage(`{"sessionId":"session","turnId":"old-turn","terminal":"completed","viewCursor":"v:1"}`)}
	deadline := time.Now().Add(time.Second)
	for {
		updatedCursor, err := store.GetTask(task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updatedCursor.AgentEventCursor != nil && *updatedCursor.AgentEventCursor == "v:1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for stale completion to be processed")
		}
		time.Sleep(time.Millisecond)
	}
	updated, err := store.GetTask(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != db.StatusActive {
		t.Fatalf("status = %q, want active", updated.Status)
	}
}

func TestSandboxedMuseUsesOneHostPerProject(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	var started []museHostKey
	service.agents.startMuse = func(_ context.Context, key museHostKey) (museRuntime, error) {
		started = append(started, key)
		return newFakeMuseRuntime(), nil
	}
	one := museHostKey{projectPath: "/repo/one"}
	two := museHostKey{projectPath: "/repo/two"}
	hostOne, err := service.agents.ensureMuse(context.Background(), one)
	if err != nil {
		t.Fatal(err)
	}
	hostTwo, err := service.agents.ensureMuse(context.Background(), two)
	if err != nil {
		t.Fatal(err)
	}
	again, err := service.agents.ensureMuse(context.Background(), one)
	if err != nil {
		t.Fatal(err)
	}
	if hostOne == hostTwo {
		t.Fatal("sandboxed tasks in different projects shared one Muse host")
	}
	if again != hostOne {
		t.Fatal("sandboxed tasks in the same project did not share a Muse host")
	}
	if len(started) != 2 {
		t.Fatalf("started %d Muse hosts, want 2: %#v", len(started), started)
	}
}

func TestMuseWritableDirsStayUnderLauncherLimit(t *testing.T) {
	if got := museWritableDirs(museHostKey{allMighty: true}); len(got) != 0 {
		t.Fatalf("all-mighty writable dirs = %#v, want none (museapp grants /)", got)
	}
	got := museWritableDirs(museHostKey{projectPath: "/repo/one"})
	if len(got) != 2 || got[0] != "/repo/one" || !strings.HasSuffix(got[1], "worktrees") {
		t.Fatalf("sandboxed writable dirs = %#v, want project and worktrees dir only", got)
	}
}

func TestNewMuseHostKeySeparatesAllMightyFromProjects(t *testing.T) {
	project := db.Project{Path: "/repo/one"}
	if key := newMuseHostKey(db.Task{AllMighty: true}, project); key != (museHostKey{allMighty: true}) {
		t.Fatalf("all-mighty key = %#v", key)
	}
	if key := newMuseHostKey(db.Task{}, project); key != (museHostKey{projectPath: "/repo/one"}) {
		t.Fatalf("sandboxed key = %#v", key)
	}
}

// startIdleTestHost registers a fake Muse host for key whose last use was idleFor ago.
func startIdleTestHost(t *testing.T, service *Service, key museHostKey, idleFor time.Duration) *fakeMuseRuntime {
	t.Helper()
	fake := newFakeMuseRuntime()
	service.agents.startMuse = func(context.Context, museHostKey) (museRuntime, error) { return fake, nil }
	if _, err := service.agents.ensureMuse(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	service.agents.mu.Lock()
	service.agents.museTaskHosts["task-"+key.projectPath] = fake
	service.agents.museHostUsed[fake] = time.Now().Add(-idleFor)
	service.agents.mu.Unlock()
	return fake
}

func TestIdleMuseHostIsRetiredAndReplaced(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	key := museHostKey{projectPath: "/repo/one"}
	old := startIdleTestHost(t, service, key, museHostIdleTTL+time.Minute)

	service.agents.mu.Lock()
	retired := service.agents.retireIdleMuseHostsLocked(time.Now())
	_, stillBound := service.agents.museTaskHosts["task-/repo/one"]
	_, stillHosted := service.agents.museHosts[key]
	_, stillTracked := service.agents.museHostUsed[old]
	service.agents.mu.Unlock()
	closeRetiredMuseHosts(retired)

	if len(retired) != 1 || !old.closed.Load() {
		t.Fatalf("retired=%d closed=%v, want the idle host stopped", len(retired), old.closed.Load())
	}
	if stillBound || stillHosted || stillTracked {
		t.Fatalf("retired host left state behind: bound=%v hosted=%v tracked=%v", stillBound, stillHosted, stillTracked)
	}

	fresh := newFakeMuseRuntime()
	service.agents.startMuse = func(context.Context, museHostKey) (museRuntime, error) { return fresh, nil }
	got, err := service.agents.ensureMuse(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if got != fresh {
		t.Fatal("ensureMuse did not start a fresh host after the idle one was retired")
	}
}

func TestEnsureMuseReplacesIdleHost(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	key := museHostKey{projectPath: "/repo/one"}
	old := startIdleTestHost(t, service, key, museHostIdleTTL+time.Minute)
	fresh := newFakeMuseRuntime()
	service.agents.startMuse = func(context.Context, museHostKey) (museRuntime, error) { return fresh, nil }

	got, err := service.agents.ensureMuse(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if got != fresh || !old.closed.Load() {
		t.Fatalf("got fresh=%v old closed=%v, want idle host replaced", got == fresh, old.closed.Load())
	}
}

func TestMuseHostIsKeptWhileRecentOrBusy(t *testing.T) {
	cases := []struct {
		name    string
		idleFor time.Duration
		busy    func(s *agentEventService, taskID string)
	}{
		{name: "recently used", idleFor: time.Minute},
		{name: "active turn", idleFor: museHostIdleTTL + time.Minute, busy: func(s *agentEventService, taskID string) {
			s.activeTurns[taskID] = "turn"
		}},
		{name: "queued turn", idleFor: museHostIdleTTL + time.Minute, busy: func(s *agentEventService, taskID string) {
			s.museQueuedTurns[taskID] = 1
		}},
		{name: "pending approval", idleFor: museHostIdleTTL + time.Minute, busy: func(s *agentEventService, taskID string) {
			s.musePrompts[taskID] = []musePendingPrompt{{}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := NewService("test")
			t.Cleanup(func() { _ = service.agents.Close() })
			key := museHostKey{projectPath: "/repo/one"}
			host := startIdleTestHost(t, service, key, tc.idleFor)
			service.agents.mu.Lock()
			if tc.busy != nil {
				tc.busy(service.agents, "task-/repo/one")
			}
			retired := service.agents.retireIdleMuseHostsLocked(time.Now())
			kept := service.agents.museHosts[key] == host
			service.agents.mu.Unlock()
			if len(retired) != 0 || !kept || host.closed.Load() {
				t.Fatalf("retired=%d kept=%v closed=%v, want host kept", len(retired), kept, host.closed.Load())
			}
		})
	}
}

func TestMuseEventsKeepHostAlive(t *testing.T) {
	service := NewService("test")
	t.Cleanup(func() { _ = service.agents.Close() })
	key := museHostKey{projectPath: "/repo/one"}
	host := startIdleTestHost(t, service, key, museHostIdleTTL+time.Minute)

	host.events <- museapp.Notification{Method: "item/delta"}
	deadline := time.Now().Add(2 * time.Second)
	for {
		service.agents.mu.Lock()
		used := service.agents.museHostUsed[host]
		service.agents.mu.Unlock()
		if time.Since(used) < time.Minute {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a Muse event did not refresh the host's last-used time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	service.agents.mu.Lock()
	retired := service.agents.retireIdleMuseHostsLocked(time.Now())
	service.agents.mu.Unlock()
	if len(retired) != 0 {
		t.Fatal("host with fresh event traffic was retired")
	}
}
