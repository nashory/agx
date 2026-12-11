package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nashory/agx/internal/agent"
	"github.com/nashory/agx/internal/agentstream"
	"github.com/nashory/agx/internal/claudestream"
	"github.com/nashory/agx/internal/codexapp"
	"github.com/nashory/agx/internal/config"
	"github.com/nashory/agx/internal/db"
	agxdiscord "github.com/nashory/agx/internal/discord"
	"github.com/nashory/agx/internal/museapp"
	"github.com/nashory/agx/internal/processtree"
)

type codexRuntime interface {
	Initialize(context.Context) (codexapp.InitializeResponse, error)
	ThreadStart(context.Context, string, bool) (codexapp.ThreadStartResponse, error)
	ThreadResume(context.Context, string) (codexapp.ThreadStartResponse, error)
	TurnStart(context.Context, string, string, string, bool) (codexapp.TurnStartResponse, error)
	TurnSteer(context.Context, string, string, string) (codexapp.TurnSteerResponse, error)
	TurnInterrupt(context.Context, string, string) error
	Events() <-chan codexapp.Notification
	ApproveRequest(codexapp.Notification, codexapp.ReviewDecision) error
	CancelInputRequest(codexapp.Notification) error
	AnswerInputRequest(codexapp.Notification, map[string][]string) error
	RecentStderr() string
	Close() error
}

type museRuntime interface {
	Initialize(context.Context) (museapp.InitializeResponse, error)
	SessionStart(context.Context, string, string, bool) (museapp.SessionResponse, error)
	SessionResume(context.Context, string, string) (museapp.SessionResponse, error)
	ViewPage(context.Context, string, string, int) (museapp.ViewPageResponse, error)
	ViewSubscribe(context.Context, string, string) (museapp.ViewSubscribeResponse, error)
	ViewUnsubscribe(context.Context, string) error
	TurnStart(context.Context, string, string, string, string) (museapp.TurnResponse, error)
	TurnSteer(context.Context, string, string, string) (museapp.TurnResponse, error)
	TurnInterrupt(context.Context, string, string) error
	ApprovalDecide(context.Context, string, string, any, string) error
	UserInputAnswer(context.Context, string, string, []museapp.UserInputAnswer) error
	Respond(museapp.Notification, any) error
	Events() <-chan museapp.Notification
	RecentStderr() string
	Close() error
}

const claudeStreamKind = "claude-stream-json"
const museStreamKind = museapp.StreamKind
const agentEventSubscriberBuffer = 256

var errStructuredFailurePublished = errors.New("structured agent failure already published")
var errClaudeQuestionPending = errors.New("Claude is waiting for user input")
var errClaudeEmptyResponse = errors.New("Claude completed the turn without an assistant response")

// Claude normally follows an assistant end_turn message with a result record
// and process exit. Bound the wait so a missing result cannot block queued
// follow-ups forever.
var claudeEndTurnGracePeriod = 30 * time.Second
var claudeTerminalExitGracePeriod = 5 * time.Second
var claudeQuickToolTimeout = claudestream.DefaultQuickToolTimeout
var claudeQueuedMessageGracePeriod = 30 * time.Second
var museQueuedMessageGracePeriod = 30 * time.Second

type agentEventService struct {
	runtime *Service
	ctx     context.Context
	cancel  context.CancelFunc

	mu                sync.Mutex
	codex             codexRuntime
	startCodex        func(context.Context) (codexRuntime, error)
	museHosts         map[museHostKey]museRuntime
	museHostUsed      map[museRuntime]time.Time
	startMuse         func(context.Context, museHostKey) (museRuntime, error)
	museStarts        map[museHostKey]*museStartAttempt
	subscribers       map[string]map[*agentstream.EventQueue]struct{}
	threadToTask      map[string]string
	activeTurns       map[string]string
	codexTurns        map[string]*codexTurn
	codexLastTurn     time.Time
	turnCancels       map[string]context.CancelFunc
	claudeQueues      map[string][]string
	claudeQueueTimers map[string]*time.Timer
	museQueues        map[string][]string
	museQueueTimers   map[string]*time.Timer
	museQueuedTurns   map[string]int
	musePrompts       map[string][]musePendingPrompt
	codexPrompts      map[string][]codexPendingPrompt
	claudePrompts     map[string][]claudePendingPrompt
	museItemTurns     map[string]string
	museGapActive     map[string]bool
	museGapQueue      map[string][]museGapRange
	museTaskHosts     map[string]museRuntime
}

// museHostKey identifies a Muse MSP host process. All-mighty tasks share one
// unsandboxed host whose writable root is "/". Sandboxed tasks get one host per
// project so each host only needs that project plus the worktrees dir as
// writable roots: the Meta launcher rejects more than 10 extra writable roots,
// so one shared sandboxed host covering every project cannot start.
type museHostKey struct {
	allMighty   bool
	projectPath string
}

func newMuseHostKey(task db.Task, project db.Project) museHostKey {
	if task.AllMighty {
		return museHostKey{allMighty: true}
	}
	return museHostKey{projectPath: project.Path}
}

func (s *agentEventService) museHostKeyForTask(task db.Task) (museHostKey, error) {
	if task.AllMighty {
		return museHostKey{allMighty: true}, nil
	}
	project, err := s.runtime.store.GetProject(task.ProjectID)
	if err != nil {
		return museHostKey{}, fmt.Errorf("load Muse task project: %w", err)
	}
	return newMuseHostKey(task, project), nil
}

// museWritableDirs lists the extra writable roots for a Muse host. The
// all-mighty host already gets "/" from museapp, so it needs none.
func museWritableDirs(key museHostKey) []string {
	if key.allMighty {
		return nil
	}
	return []string{key.projectPath, filepath.Join(config.ConfigDir(), "worktrees")}
}

type museStartAttempt struct {
	done   chan struct{}
	client museRuntime
	err    error
}

type codexPendingPrompt struct {
	notification  codexapp.Notification
	requestID     string
	turnID        string
	questions     []pendingQuestion
	answers       map[string][]string
	questionIndex int
}

type claudePendingPrompt struct {
	id            string
	questions     []pendingQuestion
	answers       []string
	questionIndex int
	nativeTool    bool
}

type pendingQuestion struct {
	id             string
	prompt         string
	options        []agentstream.QuestionOption
	choicesByLabel map[string]string
	allowFreeText  bool
	multiple       bool
}

type musePendingPrompt struct {
	kind           string
	sessionID      string
	id             string
	revision       string
	questionID     string
	requirement    any
	choicesByLabel map[string]string
	allowFreeText  bool
	questions      []musePendingQuestion
	answers        []museapp.UserInputAnswer
	questionIndex  int
}

type musePendingQuestion struct {
	id             string
	prompt         string
	choicesByLabel map[string]string
	options        []agentstream.QuestionOption
	allowFreeText  bool
	multiple       bool
	minSelections  int
	maxSelections  int
}

type museGapRange struct{ after, next string }

// codexTurn records what a live Codex turn has produced so far, keyed by task
// id alongside activeTurns. A turn that ends having produced nothing at all is
// reported instead of rendering silence, and the map also identifies which
// activeTurns entries belong to Codex.
type codexTurn struct {
	sawOutput   bool
	sawFailure  bool
	interrupted bool
}

// isSilent reports whether a finished turn produced nothing the operator could
// see. Interrupted turns and turns that already reported a failure are excluded:
// both are expected to end without agent output.
func (t *codexTurn) isSilent() bool {
	return t != nil && !t.sawOutput && !t.sawFailure && !t.interrupted
}

func newAgentEventService(runtime *Service) *agentEventService {
	ctx, cancel := context.WithCancel(context.Background())
	service := &agentEventService{
		runtime:           runtime,
		ctx:               ctx,
		cancel:            cancel,
		subscribers:       map[string]map[*agentstream.EventQueue]struct{}{},
		threadToTask:      map[string]string{},
		activeTurns:       map[string]string{},
		codexTurns:        map[string]*codexTurn{},
		turnCancels:       map[string]context.CancelFunc{},
		claudeQueues:      map[string][]string{},
		claudeQueueTimers: map[string]*time.Timer{},
		museQueues:        map[string][]string{},
		museQueueTimers:   map[string]*time.Timer{},
		museQueuedTurns:   map[string]int{},
		musePrompts:       map[string][]musePendingPrompt{},
		codexPrompts:      map[string][]codexPendingPrompt{},
		claudePrompts:     map[string][]claudePendingPrompt{},
		museItemTurns:     map[string]string{},
		museGapActive:     map[string]bool{},
		museGapQueue:      map[string][]museGapRange{},
		museTaskHosts:     map[string]museRuntime{},
		museHosts:         map[museHostKey]museRuntime{},
		museHostUsed:      map[museRuntime]time.Time{},
		museStarts:        map[museHostKey]*museStartAttempt{},
	}
	service.startCodex = func(ctx context.Context) (codexRuntime, error) {
		projects, err := service.runtime.store.ListProjects()
		if err != nil {
			return nil, fmt.Errorf("list Codex writable projects: %w", err)
		}
		writableDirs := make([]string, 0, len(projects)+1)
		for _, project := range projects {
			writableDirs = append(writableDirs, project.Path)
		}
		writableDirs = append(writableDirs, filepath.Join(config.ConfigDir(), "worktrees"))
		client, err := codexapp.Start(service.ctx, codexapp.Options{WritableDirs: writableDirs})
		if err != nil {
			return nil, err
		}
		if _, err := client.Initialize(ctx); err != nil {
			err = client.InitializeError(err)
			_ = client.Close()
			return nil, err
		}
		return client, nil
	}
	service.startMuse = func(ctx context.Context, key museHostKey) (museRuntime, error) {
		client, err := museapp.Start(service.ctx, museapp.Options{
			DisableSandbox: key.allMighty,
			EnableInternet: key.allMighty,
			TrustWorkspace: key.allMighty,
			WritableDirs:   museWritableDirs(key),
		})
		if err != nil {
			return nil, err
		}
		initialized, err := client.Initialize(ctx)
		if err != nil {
			err = client.InitializeError(err)
			_ = client.Close()
			return nil, err
		}
		if initialized.Schema.Version != 1 {
			_ = client.Close()
			return nil, fmt.Errorf("Muse MSP schema version %d is not supported", initialized.Schema.Version)
		}
		return client, nil
	}
	go service.sweepIdleMuseHosts(museHostSweepInterval)
	return service
}

func (s *agentEventService) Close() error {
	s.cancel()
	s.mu.Lock()
	codex := s.codex
	museHosts := s.museHosts
	s.codex = nil
	s.museHosts = map[museHostKey]museRuntime{}
	s.museHostUsed = map[museRuntime]time.Time{}
	for taskID, subscribers := range s.subscribers {
		for subscriber := range subscribers {
			subscriber.Close()
		}
		delete(s.subscribers, taskID)
	}
	s.threadToTask = map[string]string{}
	s.activeTurns = map[string]string{}
	s.codexTurns = map[string]*codexTurn{}
	for taskID, timer := range s.claudeQueueTimers {
		timer.Stop()
		delete(s.claudeQueueTimers, taskID)
	}
	for taskID, timer := range s.museQueueTimers {
		timer.Stop()
		delete(s.museQueueTimers, taskID)
	}
	s.claudeQueues = map[string][]string{}
	s.museQueues = map[string][]string{}
	s.museQueuedTurns = map[string]int{}
	s.musePrompts = map[string][]musePendingPrompt{}
	s.codexPrompts = map[string][]codexPendingPrompt{}
	s.claudePrompts = map[string][]claudePendingPrompt{}
	s.museItemTurns = map[string]string{}
	s.museGapActive = map[string]bool{}
	s.museGapQueue = map[string][]museGapRange{}
	s.museTaskHosts = map[string]museRuntime{}
	for _, cancel := range s.turnCancels {
		cancel()
	}
	s.turnCancels = map[string]context.CancelFunc{}
	s.mu.Unlock()
	var closeErr error
	if codex != nil {
		closeErr = codex.Close()
	}
	for _, host := range museHosts {
		if err := host.Close(); closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

func (s *agentEventService) SubscribeAgentEvents(ctx context.Context, task agxdiscord.TaskSummary) (<-chan agentstream.Event, error) {
	if !isCodexTask(task.Agent) && !isClaudeTask(task.Agent) && !isMuseTask(task.Agent) {
		return nil, agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	if !isStructuredTask(task) {
		return nil, agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	if task.AgentThreadID == nil || strings.TrimSpace(*task.AgentThreadID) == "" || task.AgentStreamKind == nil || strings.TrimSpace(*task.AgentStreamKind) == "" {
		return nil, agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	if isCodexTask(task.Agent) {
		if _, err := s.ensureCodex(ctx); err != nil {
			return nil, err
		}
	}
	if isMuseTask(task.Agent) {
		stored, err := s.runtime.store.GetTask(task.ID)
		if err != nil {
			return nil, err
		}
		key, err := s.museHostKeyForTask(stored)
		if err != nil {
			return nil, err
		}
		if _, err := s.ensureMuse(ctx, key); err != nil {
			return nil, err
		}
	}
	if isClaudeTask(task.Agent) && strings.TrimSpace(*task.AgentStreamKind) != claudeStreamKind {
		return nil, agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	if isMuseTask(task.Agent) && strings.TrimSpace(*task.AgentStreamKind) != museStreamKind {
		return nil, agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	subscriber := agentstream.NewEventQueue(ctx, agentEventSubscriberBuffer)
	s.mu.Lock()
	if s.subscribers[task.ID] == nil {
		s.subscribers[task.ID] = map[*agentstream.EventQueue]struct{}{}
	}
	s.subscribers[task.ID][subscriber] = struct{}{}
	s.threadToTask[*task.AgentThreadID] = task.ID
	s.mu.Unlock()
	go func() {
		<-ctx.Done()
		s.removeSubscriber(task.ID, subscriber)
	}()
	return subscriber.Events(), nil
}

func (s *agentEventService) SendTaskMessage(ctx context.Context, task db.Task, project db.Project, message string) error {
	return s.sendTaskMessage(ctx, task, project, message, "")
}

func (s *agentEventService) SendTaskPromptChoice(ctx context.Context, task db.Task, project db.Project, message, promptToken string) error {
	return s.sendTaskMessage(ctx, task, project, message, promptToken)
}

func (s *agentEventService) sendTaskMessage(ctx context.Context, task db.Task, project db.Project, message, promptToken string) error {
	lock := s.runtime.taskLock(task.ID)
	lock.Lock()
	defer lock.Unlock()
	if !isCodexTask(task.Agent) && !isClaudeTask(task.Agent) && !isMuseTask(task.Agent) {
		return agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return nil
	}
	if isAgentContextClearCommand(message) {
		return s.clearTaskContext(ctx, task, project)
	}
	if isClaudeTask(task.Agent) {
		if resolved, answer, err := s.resolveClaudePrompt(task.ID, message, promptToken); resolved || err != nil {
			if err != nil {
				return err
			}
			if answer == "" {
				return nil
			}
			message = answer
		}
		return s.startClaudeTurn(ctx, task, project, message)
	}
	if isMuseTask(task.Agent) {
		return s.startMuseMSPTurn(ctx, task, project, message, promptToken)
	}
	client, err := s.ensureCodex(ctx)
	if err != nil {
		return err
	}
	if resolved, err := s.resolveCodexPrompt(client, task.ID, message, promptToken); resolved || err != nil {
		return err
	}
	threadID, err := s.ensureCodexThread(ctx, client, task, project)
	if err != nil {
		return err
	}
	s.mu.Lock()
	activeTurn := s.activeTurns[task.ID]
	s.mu.Unlock()
	if activeTurn != "" {
		_, err := client.TurnSteer(ctx, threadID, activeTurn, message)
		if agentContextTooLarge(err) {
			return s.restartCodexContext(ctx, client, task, project, message)
		}
		if err == nil {
			s.noteCodexTurn()
		}
		return err
	}
	turn, err := client.TurnStart(ctx, threadID, message, taskWorkingDir(task, project), task.AllMighty)
	if agentContextTooLarge(err) {
		return s.restartCodexContext(ctx, client, task, project, message)
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.activeTurns[task.ID] = turn.Turn.ID
	s.codexTurns[task.ID] = &codexTurn{}
	s.codexLastTurn = time.Now()
	s.mu.Unlock()
	if err := s.runtime.store.UpdateTaskStatus(task.ID, db.StatusActive); err == nil {
		s.runtime.emitMetadataEvent(task.ProjectID)
		s.runtime.syncDiscordAsync()
	}
	return nil
}

func (s *agentEventService) restartCodexContext(ctx context.Context, client codexRuntime, task db.Task, project db.Project, message string) error {
	oldThreadID := ""
	if task.AgentThreadID != nil {
		oldThreadID = strings.TrimSpace(*task.AgentThreadID)
	}
	s.mu.Lock()
	oldTurnID := s.activeTurns[task.ID]
	delete(s.activeTurns, task.ID)
	delete(s.codexTurns, task.ID)
	if oldThreadID != "" && s.threadToTask[oldThreadID] == task.ID {
		delete(s.threadToTask, oldThreadID)
	}
	s.mu.Unlock()
	if oldThreadID != "" && oldTurnID != "" {
		_ = client.TurnInterrupt(ctx, oldThreadID, oldTurnID)
	}
	thread, err := client.ThreadStart(ctx, taskWorkingDir(task, project), task.AllMighty)
	if err != nil {
		return fmt.Errorf("start fresh Codex context: %w", err)
	}
	threadID := strings.TrimSpace(thread.Thread.ID)
	if threadID == "" {
		return fmt.Errorf("Codex returned an empty replacement thread id")
	}
	streamKind := codexapp.StreamKind
	if err := s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); err != nil {
		return err
	}
	s.rememberThread(task.ID, threadID)
	turn, err := client.TurnStart(ctx, threadID, s.conversationHandoff(task.ID, message), taskWorkingDir(task, project), task.AllMighty)
	if err != nil {
		return fmt.Errorf("start Codex turn after context handoff: %w", err)
	}
	s.mu.Lock()
	s.activeTurns[task.ID] = turn.Turn.ID
	s.codexTurns[task.ID] = &codexTurn{}
	s.codexLastTurn = time.Now()
	s.mu.Unlock()
	_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusActive)
	s.runtime.emitMetadataEvent(task.ProjectID)
	s.runtime.syncDiscordAsync()
	logRuntimeOperation("agent_context_recovery", "agent", "codex", "task", shortDiagnosticID(task.ID))
	return nil
}

func (s *agentEventService) clearTaskContext(ctx context.Context, task db.Task, project db.Project) error {
	if isClaudeTask(task.Agent) {
		return s.clearClaudeTaskContext(task)
	}
	if isMuseTask(task.Agent) {
		return s.clearMuseTaskContext(ctx, task, project)
	}
	if !isCodexTask(task.Agent) {
		return agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	client, err := s.ensureCodex(ctx)
	if err != nil {
		return err
	}
	var activeTurn string
	var activeThread string
	if task.AgentThreadID != nil {
		activeThread = strings.TrimSpace(*task.AgentThreadID)
	}
	s.mu.Lock()
	activeTurn = s.activeTurns[task.ID]
	delete(s.activeTurns, task.ID)
	delete(s.codexTurns, task.ID)
	delete(s.codexPrompts, task.ID)
	for threadID, taskID := range s.threadToTask {
		if taskID == task.ID {
			delete(s.threadToTask, threadID)
		}
	}
	s.mu.Unlock()
	if activeTurn != "" && activeThread != "" {
		_ = client.TurnInterrupt(ctx, activeThread, activeTurn)
	}
	thread, err := client.ThreadStart(ctx, taskWorkingDir(task, project), task.AllMighty)
	if err != nil {
		return err
	}
	threadID := strings.TrimSpace(thread.Thread.ID)
	if threadID == "" {
		return fmt.Errorf("Codex returned an empty thread id")
	}
	streamKind := codexapp.StreamKind
	if err := s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); err != nil {
		return err
	}
	_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
	s.rememberThread(task.ID, threadID)
	s.recordContextCleared(task)
	s.runtime.emitMetadataEvent(task.ProjectID)
	s.runtime.syncDiscordAsync()
	return nil
}

func (s *agentEventService) clearClaudeTaskContext(task db.Task) error {
	s.mu.Lock()
	cancel := s.turnCancels[task.ID]
	s.stopClaudeQueueTimerLocked(task.ID)
	delete(s.activeTurns, task.ID)
	delete(s.turnCancels, task.ID)
	delete(s.claudeQueues, task.ID)
	delete(s.claudePrompts, task.ID)
	for threadID, taskID := range s.threadToTask {
		if taskID == task.ID {
			delete(s.threadToTask, threadID)
		}
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	threadID := db.NewTaskID()
	streamKind := claudeStreamKind
	if err := s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); err != nil {
		return err
	}
	_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
	s.recordContextCleared(task)
	s.runtime.emitMetadataEvent(task.ProjectID)
	s.runtime.syncDiscordAsync()
	return nil
}

func (s *agentEventService) clearMuseTaskContext(ctx context.Context, task db.Task, project db.Project) error {
	s.mu.Lock()
	cancel := s.turnCancels[task.ID]
	s.stopMuseQueueTimerLocked(task.ID)
	delete(s.museQueuedTurns, task.ID)
	delete(s.activeTurns, task.ID)
	delete(s.turnCancels, task.ID)
	delete(s.museQueues, task.ID)
	delete(s.musePrompts, task.ID)
	for threadID, taskID := range s.threadToTask {
		if taskID == task.ID {
			delete(s.threadToTask, threadID)
		}
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	threadID := db.NewTaskID()
	streamKind := museStreamKind
	if err := s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); err != nil {
		return err
	}
	_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
	s.recordContextCleared(task)
	s.runtime.emitMetadataEvent(task.ProjectID)
	s.runtime.syncDiscordAsync()
	client, err := s.ensureMuse(ctx, newMuseHostKey(task, project))
	if err != nil {
		return err
	}
	_, err = s.ensureMuseSession(ctx, client, taskWithThread(task, threadID), project)
	return err
}

func (s *agentEventService) recordContextCleared(task db.Task) {
	_ = s.runtime.store.AppendTaskTranscriptMessage(task.ID, "status", "Context cleared.", nil, nil)
}

func (s *agentEventService) PrepareTask(ctx context.Context, task db.Task, project db.Project) error {
	if isClaudeTask(task.Agent) {
		return s.ensureClaudeStreamTask(task)
	}
	if isMuseTask(task.Agent) {
		client, err := s.ensureMuse(ctx, newMuseHostKey(task, project))
		if err != nil {
			return err
		}
		_, err = s.ensureMuseSession(ctx, client, task, project)
		return err
	}
	if !isCodexTask(task.Agent) {
		return agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	client, err := s.ensureCodex(ctx)
	if err != nil {
		return err
	}
	_, err = s.ensureCodexThread(ctx, client, task, project)
	return err
}

func (s *agentEventService) InterruptTask(ctx context.Context, task db.Task) error {
	if isMuseTask(task.Agent) {
		s.mu.Lock()
		activeTurn := s.activeTurns[task.ID]
		s.stopMuseQueueTimerLocked(task.ID)
		delete(s.museQueuedTurns, task.ID)
		s.mu.Unlock()
		if activeTurn == "" || task.AgentThreadID == nil {
			return nil
		}
		key, err := s.museHostKeyForTask(task)
		if err != nil {
			return err
		}
		client, err := s.ensureMuse(ctx, key)
		if err != nil {
			return err
		}
		return client.TurnInterrupt(ctx, strings.TrimSpace(*task.AgentThreadID), activeTurn)
	}
	if isClaudeTask(task.Agent) {
		s.mu.Lock()
		cancel := s.turnCancels[task.ID]
		s.stopClaudeQueueTimerLocked(task.ID)
		delete(s.activeTurns, task.ID)
		delete(s.turnCancels, task.ID)
		if isClaudeTask(task.Agent) {
			delete(s.claudeQueues, task.ID)
		} else {
			delete(s.museQueues, task.ID)
		}
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil
	}
	if !isCodexTask(task.Agent) {
		return agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	s.mu.Lock()
	activeTurn := s.activeTurns[task.ID]
	if turn := s.codexTurns[task.ID]; turn != nil {
		turn.interrupted = true
	}
	s.mu.Unlock()
	if activeTurn == "" {
		return nil
	}
	if task.AgentThreadID == nil || strings.TrimSpace(*task.AgentThreadID) == "" {
		return fmt.Errorf("task %s has no Codex thread", task.ID)
	}
	client, err := s.ensureCodex(ctx)
	if err != nil {
		return err
	}
	return client.TurnInterrupt(ctx, *task.AgentThreadID, activeTurn)
}

// codexAppServerIdleTTL bounds how long the shared Codex app-server may sit
// unused before AGX replaces it. An app-server holds a writer lock on every
// thread it has opened, so an idle one keeps those sessions unavailable to other
// Codex clients, and one left running for days has been seen to silently stop
// accepting turn input. Replacing it costs a few seconds on the next message and
// loses no context: threads are persisted and resumed by id.
const codexAppServerIdleTTL = 30 * time.Minute

// retireIdleCodexLocked detaches an idle app-server so the caller can close it
// outside the lock and start a fresh one. A client that has never run a turn is
// already fresh, and one with a live turn is in use, so neither is retired.
func (s *agentEventService) retireIdleCodexLocked() codexRuntime {
	if s.codex == nil || s.codexLastTurn.IsZero() || len(s.codexTurns) > 0 {
		return nil
	}
	if time.Since(s.codexLastTurn) < codexAppServerIdleTTL {
		return nil
	}
	client := s.codex
	s.codex = nil
	s.codexLastTurn = time.Time{}
	return client
}

// noteCodexTurn records that the app-server just accepted turn input, which is
// what keeps it from being retired as idle.
func (s *agentEventService) noteCodexTurn() {
	s.mu.Lock()
	s.codexLastTurn = time.Now()
	s.mu.Unlock()
}

func (s *agentEventService) ensureCodex(ctx context.Context) (codexRuntime, error) {
	s.mu.Lock()
	retired := s.retireIdleCodexLocked()
	if s.codex != nil {
		client := s.codex
		s.mu.Unlock()
		return client, nil
	}
	start := s.startCodex
	s.mu.Unlock()

	if retired != nil {
		_ = retired.Close()
		logRuntimeOperation("codex_app_server", "status", "retired", "reason", "idle")
	}

	client, err := start(ctx)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.codex != nil {
		existing := s.codex
		s.mu.Unlock()
		_ = client.Close()
		return existing, nil
	}
	s.codex = client
	s.mu.Unlock()
	go s.forwardCodexEvents(client)
	return client, nil
}

func (s *agentEventService) ensureCodexThread(ctx context.Context, client codexRuntime, task db.Task, project db.Project) (string, error) {
	if task.AgentThreadID != nil && strings.TrimSpace(*task.AgentThreadID) != "" {
		threadID := strings.TrimSpace(*task.AgentThreadID)
		if resumed, err := client.ThreadResume(ctx, threadID); err == nil {
			streamKind := codexapp.StreamKind
			if task.AgentStreamKind == nil || strings.TrimSpace(*task.AgentStreamKind) == "" {
				if err := s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, task.AgentEventCursor, &streamKind); err != nil {
					return "", err
				}
			}
			s.rememberThread(task.ID, threadID)
			s.reconcileResumedCodexTurn(task, resumed.Thread)
			return threadID, nil
		} else if !codexapp.IsThreadNotFound(err) {
			return "", fmt.Errorf("resume Codex thread %s: %w", threadID, err)
		}
	}
	thread, err := client.ThreadStart(ctx, taskWorkingDir(task, project), task.AllMighty)
	if err != nil {
		return "", err
	}
	threadID := thread.Thread.ID
	streamKind := codexapp.StreamKind
	if err := s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, task.AgentEventCursor, &streamKind); err != nil {
		return "", err
	}
	s.rememberThread(task.ID, threadID)
	return threadID, nil
}

func (s *agentEventService) reconcileResumedCodexTurn(task db.Task, thread codexapp.Thread) {
	latest, ok := thread.LatestTurn()
	if !ok || strings.TrimSpace(latest.ID) == "" {
		return
	}

	s.mu.Lock()
	if latest.IsInProgress() {
		s.activeTurns[task.ID] = latest.ID
		if s.codexTurns[task.ID] == nil {
			s.codexTurns[task.ID] = &codexTurn{}
		}
	} else {
		delete(s.activeTurns, task.ID)
		delete(s.codexTurns, task.ID)
	}
	s.mu.Unlock()

	if task.Status != db.StatusActive || (!latest.IsInterrupted() && !latest.IsFailed()) {
		return
	}

	message := "Previous Codex turn was interrupted while AGX was disconnected. It was not retried automatically."
	if latest.IsFailed() {
		message = "Previous Codex turn failed while AGX was disconnected. It was not retried automatically."
	}
	_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
	s.publish(task.ID, agentstream.Event{
		ID:        agentstream.StableEventID(task.ID, agentstream.EventInterrupted, latest.ID, "resume"),
		TaskID:    task.ID,
		TurnID:    latest.ID,
		Kind:      agentstream.EventInterrupted,
		Agent:     task.Agent,
		CreatedAt: time.Now(),
		Text:      message,
		Error:     message,
	})
	s.runtime.emitMetadataEvent(task.ProjectID)
	s.runtime.syncDiscordAsync()
}

func (s *agentEventService) StopTask(ctx context.Context, task db.Task) error {
	if task.AgentStreamKind == nil || *task.AgentStreamKind == "" {
		return agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	if isClaudeTask(task.Agent) || isMuseTask(task.Agent) {
		_ = s.InterruptTask(ctx, task)
		return s.runtime.store.UpdateTaskAgentStream(task.ID, nil, task.AgentEventCursor, nil)
	}
	if err := s.InterruptTask(ctx, task); err != nil {
		return err
	}
	return s.runtime.store.UpdateTaskAgentStream(task.ID, nil, task.AgentEventCursor, nil)
}

func (s *agentEventService) ensureClaudeStreamTask(task db.Task) error {
	threadID := claudeThreadID(task)
	if threadID == task.ID && task.AgentEventCursor != nil && strings.TrimSpace(*task.AgentEventCursor) != "" {
		threadID = strings.TrimSpace(*task.AgentEventCursor)
	}
	streamKind := claudeStreamKind
	if err := s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, task.AgentEventCursor, &streamKind); err != nil {
		return err
	}
	return nil
}

func (s *agentEventService) ensureMuseStreamTask(task db.Task) error {
	threadID := task.ID
	if task.AgentThreadID != nil && strings.TrimSpace(*task.AgentThreadID) != "" {
		threadID = strings.TrimSpace(*task.AgentThreadID)
	}
	streamKind := museStreamKind
	return s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, task.AgentEventCursor, &streamKind)
}

func (s *agentEventService) startClaudeTurn(ctx context.Context, task db.Task, project db.Project, message string) error {
	if err := s.ensureClaudeStreamTask(task); err != nil {
		return err
	}
	s.mu.Lock()
	if s.activeTurns[task.ID] != "" {
		s.claudeQueues[task.ID] = append(s.claudeQueues[task.ID], message)
		s.startClaudeQueueTimerLocked(task.ID)
		s.mu.Unlock()
		return nil
	}
	turnID, turnCtx, cancel := s.reserveClaudeTurnLocked(task.ID)
	s.mu.Unlock()

	s.launchClaudeTurn(task, project, turnID, turnCtx, cancel, message)
	return nil
}

// startClaudeQueueTimerLocked prevents a foreground command with an inherited
// stdout handle from blocking follow-up messages forever. Claude's print mode
// cannot accept another prompt while the current process is alive, so give a
// healthy turn a short window to finish and then cancel only if a message is
// still queued. runClaudeTurn will immediately launch the queued prompt.
func (s *agentEventService) startClaudeQueueTimerLocked(taskID string) {
	if s.claudeQueueTimers[taskID] != nil || claudeQueuedMessageGracePeriod <= 0 {
		return
	}
	s.claudeQueueTimers[taskID] = time.AfterFunc(claudeQueuedMessageGracePeriod, func() {
		s.mu.Lock()
		delete(s.claudeQueueTimers, taskID)
		cancel := s.turnCancels[taskID]
		hasQueued := len(s.claudeQueues[taskID]) > 0
		s.mu.Unlock()
		if hasQueued && cancel != nil {
			logRuntimeOperation("claude_stream_recovery",
				"task", shortDiagnosticID(taskID),
				"reason", "queued_message_blocked",
			)
			cancel()
		}
	})
}

func (s *agentEventService) stopClaudeQueueTimerLocked(taskID string) {
	if timer := s.claudeQueueTimers[taskID]; timer != nil {
		timer.Stop()
		delete(s.claudeQueueTimers, taskID)
	}
}

func (s *agentEventService) reserveClaudeTurnLocked(taskID string) (string, context.Context, context.CancelFunc) {
	turnID := fmt.Sprintf("%s:%d", taskID, time.Now().UnixNano())
	turnCtx, cancel := context.WithCancel(s.ctx)
	s.activeTurns[taskID] = turnID
	s.turnCancels[taskID] = cancel
	return turnID, turnCtx, cancel
}

func (s *agentEventService) launchClaudeTurn(task db.Task, project db.Project, turnID string, turnCtx context.Context, cancel context.CancelFunc, message string) {
	if err := s.runtime.store.UpdateTaskStatus(task.ID, db.StatusActive); err == nil {
		s.runtime.emitMetadataEvent(task.ProjectID)
	}
	s.publish(task.ID, agentstream.Event{
		ID:        agentstream.StableEventID(task.ID, agentstream.EventTurnStarted, turnID),
		TaskID:    task.ID,
		TurnID:    turnID,
		Kind:      agentstream.EventTurnStarted,
		Agent:     task.Agent,
		CreatedAt: time.Now(),
	})

	go s.runClaudeTurn(turnCtx, cancel, task, project, turnID, message)
}

func (s *agentEventService) claudeMessageWithContinuity(taskID, message string) string {
	messages, err := s.runtime.store.ListTaskTranscriptMessages(taskID, 100)
	if err != nil {
		return message
	}
	for i := len(messages) - 1; i >= 0; i-- {
		entry := messages[i]
		if entry.Role == "status" && strings.TrimSpace(entry.Body) == "Context cleared." {
			return message
		}
		if entry.Role == "assistant" && strings.TrimSpace(entry.Body) != "" {
			return claudestream.WithContinuity(message, entry.Body)
		}
	}
	return message
}

func (s *agentEventService) runClaudeTurn(ctx context.Context, cancel context.CancelFunc, task db.Task, project db.Project, turnID, message string) {
	defer cancel()
	err := s.execClaudeStream(ctx, task, project, turnID, message)
	if !s.isCurrentTurn(task.ID, turnID) {
		return
	}
	if errors.Is(err, errStructuredFailurePublished) {
		_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
		s.runtime.emitMetadataEvent(task.ProjectID)
		s.runtime.syncDiscordAsync()
		s.finishClaudeTurn(task, project, turnID, false)
		return
	}
	if errors.Is(err, errClaudeQuestionPending) {
		_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
		s.runtime.emitMetadataEvent(task.ProjectID)
		s.runtime.syncDiscordAsync()
		// A fast Discord click can arrive while the Claude process is still
		// shutting down. Preserve that queued answer and resume immediately.
		s.finishClaudeTurn(task, project, turnID, true)
		return
	}
	if err != nil {
		kind := agentstream.EventError
		text := strings.TrimSpace(err.Error())
		if text == "" {
			text = "The agent process failed without an error message."
		}
		if ctx.Err() != nil {
			kind = agentstream.EventInterrupted
			text = "Interrupted."
		}
		s.publish(task.ID, agentstream.Event{
			ID:        agentstream.StableEventID(task.ID, kind, turnID, text),
			TaskID:    task.ID,
			TurnID:    turnID,
			Kind:      kind,
			Agent:     task.Agent,
			Error:     text,
			CreatedAt: time.Now(),
		})
		_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
		s.runtime.emitMetadataEvent(task.ProjectID)
		s.runtime.syncDiscordAsync()
		s.finishClaudeTurn(task, project, turnID, errors.Is(err, claudestream.ErrToolStalled))
		return
	}
	_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
	s.runtime.emitMetadataEvent(task.ProjectID)
	s.runtime.syncDiscordAsync()
	s.finishClaudeTurn(task, project, turnID, true)
}

func (s *agentEventService) isCurrentTurn(taskID, turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeTurns[taskID] == turnID
}

func (s *agentEventService) finishClaudeTurn(task db.Task, project db.Project, completedTurnID string, startQueued bool) {
	var nextMessage string
	var turnID string
	var turnCtx context.Context
	var cancel context.CancelFunc
	s.mu.Lock()
	if s.activeTurns[task.ID] != completedTurnID {
		s.mu.Unlock()
		return
	}
	delete(s.activeTurns, task.ID)
	delete(s.turnCancels, task.ID)
	s.stopClaudeQueueTimerLocked(task.ID)
	// A follow-up can arrive between process exit and this lock. Treat the
	// persisted in-memory queue as authoritative here so that race cannot drop
	// the new message on an error path.
	startQueued = startQueued || len(s.claudeQueues[task.ID]) > 0
	if !startQueued {
		delete(s.claudeQueues, task.ID)
	}
	if startQueued && len(s.claudeQueues[task.ID]) > 0 {
		nextMessage = mergeQueuedClaudeMessages(s.claudeQueues[task.ID])
		delete(s.claudeQueues, task.ID)
		if nextMessage != "" {
			turnID, turnCtx, cancel = s.reserveClaudeTurnLocked(task.ID)
		}
	}
	s.mu.Unlock()
	if nextMessage == "" {
		return
	}
	refreshed, err := s.runtime.store.GetTask(task.ID)
	if err != nil {
		cancel()
		s.mu.Lock()
		delete(s.activeTurns, task.ID)
		delete(s.turnCancels, task.ID)
		s.mu.Unlock()
		return
	}
	s.launchClaudeTurn(refreshed, project, turnID, turnCtx, cancel, nextMessage)
}

func mergeQueuedClaudeMessages(messages []string) string {
	cleaned := make([]string, 0, len(messages))
	for _, message := range messages {
		if trimmed := strings.TrimSpace(message); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	return strings.Join(cleaned, "\n\n")
}

func (s *agentEventService) execClaudeStream(ctx context.Context, task db.Task, project db.Project, turnID, message string) error {
	rawMessage := message
	message = s.claudeMessageWithContinuity(task.ID, message)
	retryMessage := message
	err := s.execClaudeStreamOnce(ctx, task, project, turnID, message)
	if err != nil {
		if ctx.Err() == nil && claudeSessionAlreadyInUse(err) {
			threadID := claudeThreadID(task)
			cursor := threadID
			streamKind := claudeStreamKind
			_ = s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, &cursor, &streamKind)
			task.AgentThreadID = &threadID
			task.AgentEventCursor = &cursor
			task.AgentStreamKind = &streamKind
			err = s.execClaudeStreamOnce(ctx, task, project, turnID, message)
		}
	}
	if ctx.Err() == nil && claudeSessionTooLarge(err) {
		threadID := db.NewTaskID()
		streamKind := claudeStreamKind
		if updateErr := s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); updateErr != nil {
			return fmt.Errorf("rotate oversized Claude session: %w", updateErr)
		}
		task.AgentThreadID = &threadID
		task.AgentEventCursor = nil
		task.AgentStreamKind = &streamKind
		s.rememberThread(task.ID, threadID)
		logRuntimeOperation("claude_stream_recovery",
			"task", shortDiagnosticID(task.ID),
			"reason", "session_request_too_large",
		)
		retryMessage = s.conversationHandoff(task.ID, rawMessage)
		err = s.execClaudeStreamOnce(ctx, task, project, turnID, retryMessage)
	}
	// Claude occasionally exits successfully without emitting any assistant or
	// tool event. Retrying is safe only for that truly empty attempt: once any
	// substantive activity occurred, repeating the prompt could duplicate work.
	if ctx.Err() == nil && errors.Is(err, errClaudeEmptyResponse) {
		err = s.execClaudeStreamOnce(ctx, task, project, turnID, retryMessage)
	}
	return err
}

func (s *agentEventService) conversationHandoff(taskID, current string) string {
	messages, err := s.runtime.store.ListTaskTranscriptMessages(taskID, 200)
	if err != nil {
		return current
	}
	// Delivery records the current user message after dispatch. Exclude every
	// trailing user entry so the current request appears exactly once.
	lastAssistant := len(messages) - 1
	for lastAssistant >= 0 && messages[lastAssistant].Role != "assistant" {
		lastAssistant--
	}
	history := make([]agentstream.ConversationMessage, 0, lastAssistant+1)
	for _, entry := range messages[:lastAssistant+1] {
		if entry.Role == "user" || entry.Role == "assistant" {
			history = append(history, agentstream.ConversationMessage{Role: entry.Role, Text: entry.Body})
		}
	}
	return agentstream.BuildConversationHandoff(current, history, agentstream.DefaultHandoffRunes)
}

func (s *agentEventService) execClaudeStreamOnce(ctx context.Context, task db.Task, project db.Project, turnID, message string) error {
	registry := agent.RegistryForProject(project.Path)
	ag, err := registry.Get(task.Agent)
	if err != nil {
		return err
	}
	args := claudeStreamArgs(task)
	cmd := exec.CommandContext(ctx, ag.Command, args...)
	processtree.Configure(cmd)
	cmd.Dir = taskWorkingDir(task, project)
	cmd.Stdin = strings.NewReader(message)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	terminalSeen := false
	assistantSeen := false
	substantiveActivitySeen := false
	questionPending := false
	failurePublished := false
	var recoverableFailure error
	endTurnSeen := false
	var terminalReceived atomic.Bool
	recoveryTriggered := make(chan struct{})
	var recoveryOnce sync.Once
	triggerRecovery := func() {
		recoveryOnce.Do(func() {
			close(recoveryTriggered)
			// A launcher or hook may outlive the root process while still
			// holding its inherited stdout handle. Close our read side so
			// ReadJSONLines cannot wait forever for an EOF that never comes.
			_ = stdout.Close()
			_ = processtree.Terminate(cmd)
		})
	}
	var endTurnTimer *time.Timer
	var terminalExitTimer *time.Timer
	streamDone := make(chan struct{})
	defer close(streamDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = stdout.Close()
			_ = processtree.Terminate(cmd)
		case <-streamDone:
		}
	}()
	toolWatchdog := claudestream.NewToolWatchdog(claudeQuickToolTimeout, func() {
		_ = stdout.Close()
		_ = processtree.Terminate(cmd)
	})
	readErr := agentstream.ReadJSONLines(stdout, func(line []byte) error {
		prompt, hasPrompt := parseClaudeQuestionLine(line)
		mapped := inspectClaudeStreamLine(task, turnID, line)
		for _, event := range mapped.events {
			toolWatchdog.Observe(event)
			oversizedSession := event.Kind == agentstream.EventError && claudeSessionTooLarge(errors.New(event.Error))
			if oversizedSession {
				recoverableFailure = errors.New(event.Error)
			} else {
				s.publish(task.ID, event)
			}
			if (event.Kind == agentstream.EventAssistantMessage || event.Kind == agentstream.EventAssistantDelta) && strings.TrimSpace(event.Text) != "" {
				assistantSeen = true
			}
			switch event.Kind {
			case agentstream.EventThinkingDelta, agentstream.EventCommandStarted, agentstream.EventCommandOutputDelta,
				agentstream.EventCommandCompleted, agentstream.EventFileChanged, agentstream.EventToolStarted,
				agentstream.EventToolCompleted:
				substantiveActivitySeen = true
			}
			if event.Kind == agentstream.EventTurnCompleted || event.Kind == agentstream.EventError || event.Kind == agentstream.EventInterrupted {
				terminalSeen = true
				terminalReceived.Store(true)
				if endTurnTimer != nil {
					endTurnTimer.Stop()
				}
				if terminalExitTimer == nil {
					terminalExitTimer = time.AfterFunc(claudeTerminalExitGracePeriod, triggerRecovery)
				}
				if (event.Kind == agentstream.EventError && !oversizedSession) || event.Kind == agentstream.EventInterrupted {
					failurePublished = true
				}
			}
			if event.Cursor != "" {
				cursor := event.Cursor
				threadID := cursor
				streamKind := claudeStreamKind
				_ = s.runtime.store.UpdateTaskAgentStream(task.ID, &threadID, &cursor, &streamKind)
			}
		}
		// Publish any substantive assistant text before rendering the question.
		// Claude's fallback marker is appended to the same text block, so
		// accepting the prompt first would make Discord show the question before
		// the answer that motivated it.
		if hasPrompt && s.acceptClaudeQuestion(task.ID, turnID, prompt, triggerRecovery) {
			questionPending = true
		}
		if mapped.endTurn && !terminalSeen && !endTurnSeen {
			endTurnSeen = true
			endTurnTimer = time.AfterFunc(claudeEndTurnGracePeriod, func() {
				if terminalReceived.Load() {
					return
				}
				triggerRecovery()
			})
		}
		return nil
	})
	waitErr := cmd.Wait()
	if endTurnTimer != nil {
		endTurnTimer.Stop()
	}
	if terminalExitTimer != nil {
		terminalExitTimer.Stop()
	}
	toolWatchdog.Stop()
	recovered := false
	select {
	case <-recoveryTriggered:
		recovered = true
	default:
	}
	if recovered && (endTurnSeen || terminalSeen) {
		// Closing stdout is the recovery signal, so its read error is
		// expected and must not turn a completed response into a failure.
		readErr = nil
		waitErr = nil
	}
	if questionPending {
		return errClaudeQuestionPending
	}
	if stallErr := toolWatchdog.Err(); stallErr != nil {
		logRuntimeOperation("claude_stream_recovery",
			"task", shortDiagnosticID(task.ID),
			"reason", "quick_tool_stalled",
		)
		return stallErr
	}
	if readErr != nil {
		return readErr
	}
	if recoverableFailure != nil {
		return recoverableFailure
	}
	if failurePublished {
		return errStructuredFailurePublished
	}
	if waitErr == nil && endTurnSeen && !terminalSeen {
		event := claudeEndTurnCompletedEvent(task, turnID)
		s.publish(task.ID, event)
		terminalSeen = true
		if event.Cursor != "" {
			cursor := event.Cursor
			streamKind := claudeStreamKind
			_ = s.runtime.store.UpdateTaskAgentStream(task.ID, &cursor, &cursor, &streamKind)
		}
		if recovered {
			logRuntimeOperation("claude_stream_recovery",
				"task", shortDiagnosticID(task.ID),
				"reason", "missing_result_after_end_turn",
			)
		}
	}
	if waitErr != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = waitErr.Error()
		}
		return fmt.Errorf("Claude stream failed: %s", errText)
	}
	if !terminalSeen {
		return fmt.Errorf("Claude stream ended without a terminal result")
	}
	if !assistantSeen {
		if substantiveActivitySeen {
			return fmt.Errorf("Claude completed the turn without an assistant response")
		}
		return errClaudeEmptyResponse
	}
	return nil
}

func claudeStreamArgs(task db.Task) []string {
	args := []string{"--print", "--verbose", "--output-format", "stream-json", "--append-system-prompt", claudeQuestionSystemPrompt}
	threadID := claudeThreadID(task)
	if task.AgentEventCursor != nil && strings.TrimSpace(*task.AgentEventCursor) != "" {
		args = append(args, "--resume", threadID)
	} else {
		args = append(args, "--session-id", threadID)
	}
	if task.AllMighty {
		args = append(args, "--permission-mode", "bypassPermissions")
		args = append(args, agent.SandboxDisableArgs()...)
		args = append(args, agent.LauncherUnsandboxArgs()...)
		args = append(args, "--dangerously-skip-permissions")
	}
	return args
}

func claudeThreadID(task db.Task) string {
	if task.AgentThreadID != nil && strings.TrimSpace(*task.AgentThreadID) != "" {
		return strings.TrimSpace(*task.AgentThreadID)
	}
	return task.ID
}

func claudeSessionAlreadyInUse(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "session id") &&
		strings.Contains(strings.ToLower(err.Error()), "already in use")
}

func claudeSessionTooLarge(err error) bool {
	return agentContextTooLarge(err)
}

func agentContextTooLarge(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "message size") &&
		strings.Contains(message, "exceeds") &&
		strings.Contains(message, "limit") {
		return true
	}
	for _, marker := range []string{"context_length_exceeded", "context window exceeded", "maximum context length", "prompt is too long", "input is too long", "request too large"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func (s *agentEventService) rememberThread(taskID, threadID string) {
	if threadID == "" {
		return
	}
	s.mu.Lock()
	s.threadToTask[threadID] = taskID
	s.mu.Unlock()
}

func taskWorkingDir(task db.Task, project db.Project) string {
	if task.WorktreePath != nil && strings.TrimSpace(*task.WorktreePath) != "" {
		return strings.TrimSpace(*task.WorktreePath)
	}
	return project.Path
}

// forgetRuntime drops the app-server that just went away along with the turns it
// owned. Only Codex turn state is discarded: Claude and Muse turns run in their
// own processes and must survive an app-server restart.
func (s *agentEventService) forgetRuntime(client codexRuntime) {
	defer func() { _ = client.Close() }()
	type lostTurn struct {
		taskID string
		turnID string
	}
	var lostTurns []lostTurn
	s.mu.Lock()
	if s.codex == client {
		s.codex = nil
		s.codexLastTurn = time.Time{}
		for taskID := range s.codexTurns {
			lostTurns = append(lostTurns, lostTurn{taskID: taskID, turnID: s.activeTurns[taskID]})
			delete(s.activeTurns, taskID)
		}
		s.codexTurns = map[string]*codexTurn{}
	}
	s.mu.Unlock()
	if len(lostTurns) == 0 || s.ctx.Err() != nil || s.runtime.store == nil {
		return
	}
	message := enrichCodexError("Codex app-server stopped before the turn completed.", client.RecentStderr())
	for _, lost := range lostTurns {
		task, err := s.runtime.store.GetTask(lost.taskID)
		if err != nil {
			continue
		}
		s.publish(task.ID, agentstream.Event{
			ID:        agentstream.StableEventID(task.ID, agentstream.EventError, lost.turnID, "app-server-stopped"),
			TaskID:    task.ID,
			TurnID:    lost.turnID,
			Kind:      agentstream.EventError,
			Agent:     task.Agent,
			CreatedAt: time.Now(),
			Error:     message,
		})
		_ = s.runtime.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
		s.runtime.emitMetadataEvent(task.ProjectID)
	}
	s.runtime.syncDiscordAsync()
}

func (s *agentEventService) forwardCodexEvents(client codexRuntime) {
	defer s.forgetRuntime(client)
	for notification := range client.Events() {
		if codexapp.IsInputRequest(notification) {
			if request, ok := codexapp.ParseUserInputRequest(notification); ok && s.rememberCodexQuestion(notification, request) {
				continue
			}
			if err := client.CancelInputRequest(notification); err != nil {
				logRuntimeOperation("codex_user_input",
					"status", "cancel_failed",
					"method", notification.Method,
					"error", err,
				)
			}
			continue
		}
		if codexapp.IsApprovalRequest(notification) {
			s.answerCodexApproval(client, notification)
			continue
		}
		s.mu.Lock()
		taskID := s.taskIDForNotificationLocked(notification)
		s.mu.Unlock()
		if taskID == "" {
			continue
		}
		task, err := s.runtime.store.GetTask(taskID)
		if err != nil {
			continue
		}
		summary := agentstream.TaskSummary{ID: task.ID, Agent: task.Agent, AgentThreadID: task.AgentThreadID}
		event, ok, err := codexapp.MapNotification(summary, notification)
		if err != nil || !ok {
			continue
		}
		if event.Kind == agentstream.EventError {
			event.Error = enrichCodexError(event.Error, client.RecentStderr())
			if agentContextTooLarge(errors.New(event.Error)) {
				s.mu.Lock()
				delete(s.activeTurns, taskID)
				delete(s.codexTurns, taskID)
				s.mu.Unlock()
				project, projectErr := s.runtime.store.GetProject(task.ProjectID)
				message := ""
				if task.LastUserPrompt != nil {
					message = strings.TrimSpace(*task.LastUserPrompt)
				}
				if projectErr == nil && message != "" {
					go func() {
						lock := s.runtime.taskLock(task.ID)
						lock.Lock()
						defer lock.Unlock()
						if recoveryErr := s.restartCodexContext(s.ctx, client, task, project, message); recoveryErr != nil {
							event.Error = recoveryErr.Error()
							s.publish(task.ID, event)
						}
					}()
					continue
				}
			}
		}
		if event.Kind == agentstream.EventTurnStarted && event.TurnID != "" {
			s.mu.Lock()
			s.activeTurns[taskID] = event.TurnID
			s.codexTurns[taskID] = &codexTurn{}
			s.mu.Unlock()
		}
		turnCompleted := event.Kind == agentstream.EventTurnCompleted
		completedCurrentTurn := turnCompleted
		var finishedTurn *codexTurn
		if turnCompleted {
			s.mu.Lock()
			activeTurn := s.activeTurns[taskID]
			if event.TurnID == "" {
				event.TurnID = activeTurn
			} else if activeTurn != "" && event.TurnID != activeTurn {
				completedCurrentTurn = false
			}
			if completedCurrentTurn {
				delete(s.activeTurns, taskID)
				finishedTurn = s.codexTurns[taskID]
				delete(s.codexTurns, taskID)
			}
			s.mu.Unlock()
		} else {
			s.recordCodexTurnEvent(taskID, event.Kind)
		}
		if event.Cursor != "" {
			cursor := event.Cursor
			_ = s.runtime.store.UpdateTaskAgentEventCursor(taskID, &cursor)
		}
		if finishedTurn.isSilent() {
			s.publishCodexEmptyTurn(task, event.TurnID, client.RecentStderr())
		}
		s.publish(taskID, event)
		if turnCompleted && completedCurrentTurn {
			_ = s.runtime.store.UpdateTaskStatus(taskID, db.StatusWaiting)
			s.runtime.emitMetadataEvent(task.ProjectID)
			s.runtime.syncDiscordAsync()
		}
	}
}

// recordCodexTurnEvent notes what the live Codex turn has produced so a turn
// that ends having produced nothing at all can be told apart from one that
// merely finished quietly after doing work or reporting a failure.
func (s *agentEventService) recordCodexTurnEvent(taskID string, kind agentstream.EventKind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	turn := s.codexTurns[taskID]
	if turn == nil {
		return
	}
	switch kind {
	case agentstream.EventTurnStarted:
		// Opening the turn is not output.
	case agentstream.EventError, agentstream.EventInterrupted:
		turn.sawFailure = true
	default:
		turn.sawOutput = true
	}
}

// codexEmptyTurnMessage explains a Codex turn that started and finished without
// emitting anything. A stale app-server silently drops the turn input, which is
// otherwise indistinguishable from the agent ignoring the operator: the turn
// completes, no message is rendered, and the task returns to waiting.
const codexEmptyTurnMessage = "Codex finished the turn without producing any output. The codex app-server may be stale; restart the AGX runtime if this repeats."

func (s *agentEventService) publishCodexEmptyTurn(task db.Task, turnID, stderr string) {
	message := enrichCodexError(codexEmptyTurnMessage, stderr)
	s.publish(task.ID, agentstream.Event{
		ID:        agentstream.StableEventID(task.ID, agentstream.EventError, turnID, "empty-turn"),
		TaskID:    task.ID,
		TurnID:    turnID,
		Kind:      agentstream.EventError,
		Agent:     task.Agent,
		CreatedAt: time.Now(),
		Error:     message,
	})
	logRuntimeOperation("codex_empty_turn",
		"task", shortDiagnosticID(task.ID),
		"turn", turnID,
	)
}

// enrichCodexError appends recent app-server stderr to a codex error so the
// operator sees the actual failure. Codex frequently emits an "error"
// notification with no usable message while the real cause (a crash, auth
// failure, or config error) is only on stderr, which is otherwise discarded.
func enrichCodexError(message, stderr string) string {
	message = strings.TrimSpace(message)
	stderr = strings.TrimSpace(stderr)
	if stderr == "" {
		return message
	}
	if message == "" || message == codexapp.ErrorNoDetail {
		return "codex error. Recent codex output:\n" + stderr
	}
	if strings.Contains(message, stderr) {
		return message
	}
	return message + "\n\nRecent codex output:\n" + stderr
}

// answerCodexApproval responds to a Codex approval request so the blocked turn
// can proceed instead of hanging on "Thinking". All-mighty tasks (the only kind
// AGX starts non-interactively over Discord) are auto-approved; anything else is
// denied, since there is no interactive approver and silently approving would
// defeat a non-all-mighty task's intent. Either decision unblocks the turn.
func (s *agentEventService) answerCodexApproval(client codexRuntime, notification codexapp.Notification) {
	decision := codexapp.DecisionDecline
	s.mu.Lock()
	taskID := s.taskIDForNotificationLocked(notification)
	s.mu.Unlock()
	if taskID != "" {
		if task, err := s.runtime.store.GetTask(taskID); err == nil && task.AllMighty {
			decision = codexapp.DecisionAccept
		}
		// An approval round trip is real turn work even though it never reaches
		// the event stream, so it must not count as an empty turn.
		s.recordCodexTurnEvent(taskID, agentstream.EventApprovalRequested)
	}
	if err := client.ApproveRequest(notification, decision); err != nil {
		logRuntimeOperation("codex_approval",
			"status", "failed",
			"method", notification.Method,
			"decision", string(decision),
			"error", err,
		)
	}
}

func (s *agentEventService) taskIDForNotificationLocked(notification codexapp.Notification) string {
	threadID := notificationThreadID(notification)
	if threadID == "" {
		return ""
	}
	return s.threadToTask[threadID]
}

func (s *agentEventService) publish(taskID string, event agentstream.Event) {
	if event.Kind == agentstream.EventError {
		event = s.attachAgentErrorDiagnostic(taskID, event)
	}
	s.persistTranscriptEvent(taskID, event)
	s.mu.Lock()
	subscribers := s.subscribers[taskID]
	for subscriber := range subscribers {
		subscriber.Publish(event, isCriticalAgentEvent(event.Kind))
	}
	s.mu.Unlock()
}

func isCriticalAgentEvent(kind agentstream.EventKind) bool {
	switch kind {
	case agentstream.EventAssistantMessage,
		agentstream.EventApprovalRequested,
		agentstream.EventQuestionRequested,
		agentstream.EventTurnCompleted,
		agentstream.EventInterrupted,
		agentstream.EventError:
		return true
	default:
		return false
	}
}

func (s *agentEventService) persistTranscriptEvent(taskID string, event agentstream.Event) {
	role := ""
	body := ""
	switch event.Kind {
	case agentstream.EventAssistantMessage:
		_ = s.runtime.store.AppendTaskTranscriptEventMessage(taskID, "assistant", event.Text, cleanTurnID(event.TurnID), event.DedupKey())
		return
	case agentstream.EventError:
		role = "status"
		if strings.TrimSpace(event.Error) != "" {
			body = "Error: " + event.Error
		} else {
			body = event.Text
		}
		if diagnosticID := strings.TrimSpace(event.DiagnosticID); diagnosticID != "" {
			body = strings.TrimSpace(body) + "\nDiagnostic ID: " + diagnosticID
		}
	case agentstream.EventInterrupted:
		role = "status"
		if strings.TrimSpace(event.Error) != "" {
			body = event.Error
		} else {
			body = "Interrupted."
		}
	}
	if role == "" || strings.TrimSpace(body) == "" {
		return
	}
	var turnID *string
	if strings.TrimSpace(event.TurnID) != "" {
		value := event.TurnID
		turnID = &value
	}
	_ = s.runtime.store.AppendTaskTranscriptMessage(taskID, role, body, turnID, nil)
}

func cleanTurnID(turnID string) *string {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return nil
	}
	return &turnID
}

func (s *agentEventService) removeSubscriber(taskID string, subscriber *agentstream.EventQueue) {
	removed := false
	s.mu.Lock()
	if subscribers := s.subscribers[taskID]; subscribers != nil {
		if _, ok := subscribers[subscriber]; ok {
			delete(subscribers, subscriber)
			removed = true
		}
		if len(subscribers) == 0 {
			delete(s.subscribers, taskID)
		}
	}
	s.mu.Unlock()
	if removed {
		subscriber.Close()
	}
}

func (s *agentEventService) forgetTask(taskID string) {
	var cancels []context.CancelFunc
	var subscribers []*agentstream.EventQueue
	s.mu.Lock()
	for subscriber := range s.subscribers[taskID] {
		subscribers = append(subscribers, subscriber)
	}
	delete(s.subscribers, taskID)
	for threadID, mappedTaskID := range s.threadToTask {
		if mappedTaskID == taskID {
			delete(s.threadToTask, threadID)
		}
	}
	delete(s.activeTurns, taskID)
	delete(s.codexTurns, taskID)
	s.stopClaudeQueueTimerLocked(taskID)
	s.stopMuseQueueTimerLocked(taskID)
	delete(s.museQueuedTurns, taskID)
	delete(s.claudeQueues, taskID)
	delete(s.museQueues, taskID)
	delete(s.musePrompts, taskID)
	delete(s.codexPrompts, taskID)
	delete(s.claudePrompts, taskID)
	for key := range s.museItemTurns {
		if strings.HasPrefix(key, taskID+":") {
			delete(s.museItemTurns, key)
		}
	}
	if cancel := s.turnCancels[taskID]; cancel != nil {
		cancels = append(cancels, cancel)
	}
	delete(s.turnCancels, taskID)
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	for _, subscriber := range subscribers {
		subscriber.Close()
	}
}

func notificationThreadID(notification codexapp.Notification) string {
	var params struct {
		ThreadID string `json:"threadId"`
	}
	_ = json.Unmarshal(notification.Params, &params)
	return params.ThreadID
}

func isCodexTask(agent string) bool {
	return strings.EqualFold(strings.TrimSpace(agent), "codex")
}

func isAgentContextClearCommand(message string) bool {
	return strings.EqualFold(strings.TrimSpace(message), "/clear")
}

func isClaudeTask(agent string) bool {
	return strings.EqualFold(strings.TrimSpace(agent), "claude")
}

func isStructuredTask(task agxdiscord.TaskSummary) bool {
	return task.AgentThreadID != nil &&
		strings.TrimSpace(*task.AgentThreadID) != "" &&
		task.AgentStreamKind != nil &&
		strings.TrimSpace(*task.AgentStreamKind) != ""
}

func mapClaudeStreamLine(task db.Task, turnID string, line []byte) []agentstream.Event {
	return inspectClaudeStreamLine(task, turnID, line).events
}

type claudeStreamMapping struct {
	events  []agentstream.Event
	endTurn bool
}

func inspectClaudeStreamLine(task db.Task, turnID string, line []byte) claudeStreamMapping {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return claudeStreamMapping{}
	}
	var envelope struct {
		Type      string          `json:"type"`
		Subtype   string          `json:"subtype"`
		Message   json.RawMessage `json:"message"`
		IsError   bool            `json:"is_error"`
		Result    string          `json:"result"`
		SessionID string          `json:"session_id"`
		Duration  int64           `json:"duration_ms"`
		Usage     struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil {
		return claudeStreamMapping{}
	}
	now := time.Now()
	switch envelope.Type {
	case "assistant":
		return claudeStreamMapping{
			events:  mapClaudeAssistantMessage(task, turnID, envelope.Message, now),
			endTurn: claudeAssistantEnded(envelope.Message),
		}
	case "user":
		return claudeStreamMapping{events: mapClaudeToolResults(task, turnID, envelope.Message, now)}
	case "result":
		tokens := envelope.Usage.InputTokens + envelope.Usage.OutputTokens + envelope.Usage.CacheCreationInputTokens + envelope.Usage.CacheReadInputTokens
		event := agentstream.Event{
			ID:        agentstream.StableEventID(task.ID, agentstream.EventTurnCompleted, turnID, envelope.SessionID),
			TaskID:    task.ID,
			TurnID:    turnID,
			Kind:      agentstream.EventTurnCompleted,
			Agent:     task.Agent,
			CreatedAt: now,
			Cursor:    strings.TrimSpace(envelope.SessionID),
			Result: &agentstream.ResultEvent{
				Duration: time.Duration(envelope.Duration) * time.Millisecond,
				Tokens:   tokens,
			},
		}
		if envelope.IsError {
			event.Kind = agentstream.EventError
			event.ID = agentstream.StableEventID(task.ID, agentstream.EventError, turnID, envelope.Result)
			event.Error = strings.TrimSpace(envelope.Result)
			if event.Error == "" {
				event.Error = "Claude returned an error."
			}
		}
		return claudeStreamMapping{events: []agentstream.Event{event}}
	default:
		return claudeStreamMapping{}
	}
}

func claudeAssistantEnded(raw json.RawMessage) bool {
	var message struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &message) != nil || !strings.EqualFold(strings.TrimSpace(message.StopReason), "end_turn") {
		return false
	}
	for _, content := range message.Content {
		if content.Type == "text" && strings.TrimSpace(content.Text) != "" {
			return true
		}
	}
	return false
}

func claudeEndTurnCompletedEvent(task db.Task, turnID string) agentstream.Event {
	cursor := claudeThreadID(task)
	return agentstream.Event{
		ID:        agentstream.StableEventID(task.ID, agentstream.EventTurnCompleted, turnID, "assistant-end-turn"),
		TaskID:    task.ID,
		TurnID:    turnID,
		Kind:      agentstream.EventTurnCompleted,
		Agent:     task.Agent,
		CreatedAt: time.Now(),
		Cursor:    cursor,
	}
}

func mapClaudeAssistantMessage(task db.Task, turnID string, raw json.RawMessage, createdAt time.Time) []agentstream.Event {
	var message struct {
		ID      string `json:"id"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return nil
	}
	var textParts []string
	for _, content := range message.Content {
		if content.Type == "text" && strings.TrimSpace(content.Text) != "" {
			if _, ok := parseClaudeQuestionPayload(content.Text, message.ID); ok {
				visible, _, _ := splitClaudeQuestionPayload(content.Text)
				if visible != "" {
					textParts = append(textParts, visible)
				}
				continue
			}
			textParts = append(textParts, strings.TrimSpace(content.Text))
		}
	}
	events := make([]agentstream.Event, 0, len(message.Content)+1)
	if len(textParts) > 0 {
		text := strings.Join(textParts, "\n\n")
		events = append(events, agentstream.Event{
			ID:        agentstream.StableEventID(task.ID, agentstream.EventAssistantMessage, turnID, message.ID, text),
			TaskID:    task.ID,
			TurnID:    turnID,
			ItemID:    message.ID,
			Kind:      agentstream.EventAssistantMessage,
			Agent:     task.Agent,
			Text:      text,
			CreatedAt: createdAt,
		})
	}
	for _, content := range message.Content {
		if content.Type != "tool_use" || strings.TrimSpace(content.Name) == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(content.Name), "AskUserQuestion") {
			continue
		}
		toolID := strings.TrimSpace(content.ID)
		input := strings.TrimSpace(string(content.Input))
		events = append(events, agentstream.Event{
			ID:        agentstream.StableEventID(task.ID, agentstream.EventToolStarted, turnID, toolID, content.Name),
			TaskID:    task.ID,
			TurnID:    turnID,
			ItemID:    toolID,
			Kind:      agentstream.EventToolStarted,
			Agent:     task.Agent,
			CreatedAt: createdAt,
			Tool: &agentstream.ToolEvent{
				ID:    toolID,
				Name:  content.Name,
				Input: input,
			},
		})
	}
	return events
}

func mapClaudeToolResults(task db.Task, turnID string, raw json.RawMessage, createdAt time.Time) []agentstream.Event {
	var message struct {
		Content []struct {
			Type      string          `json:"type"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
			IsError   bool            `json:"is_error"`
		} `json:"content"`
	}
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &message) != nil {
		return nil
	}
	var events []agentstream.Event
	for _, content := range message.Content {
		if content.Type != "tool_result" || strings.TrimSpace(content.ToolUseID) == "" {
			continue
		}
		toolID := strings.TrimSpace(content.ToolUseID)
		output := claudeToolResultText(content.Content)
		exitCode := 0
		command := &agentstream.CommandEvent{ID: toolID, ExitCode: &exitCode, Stdout: output}
		if content.IsError {
			exitCode = 1
			command.Stdout = ""
			command.Stderr = output
		}
		events = append(events, agentstream.Event{
			ID:     agentstream.StableEventID(task.ID, agentstream.EventCommandCompleted, turnID, toolID, fmt.Sprint(content.IsError), output),
			TaskID: task.ID, TurnID: turnID, ItemID: toolID, Kind: agentstream.EventCommandCompleted,
			Agent: task.Agent, CreatedAt: createdAt, Command: command,
		})
	}
	return events
}

func claudeToolResultText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Type == "text" && block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return strings.TrimSpace(string(raw))
}
