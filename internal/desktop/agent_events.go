package desktop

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
	Close() error
}

const claudeStreamKind = "claude-stream-json"
const agentEventSubscriberBuffer = 256

var errStructuredFailurePublished = errors.New("structured agent failure already published")
var errClaudeEmptyResponse = errors.New("Claude completed the turn without an assistant response")

// Claude normally follows an assistant end_turn message with a result record
// and process exit. Bound the wait so a missing result cannot block queued
// follow-ups forever.
var claudeEndTurnGracePeriod = 30 * time.Second
var claudeTerminalExitGracePeriod = 5 * time.Second
var claudeQuickToolTimeout = claudestream.DefaultQuickToolTimeout

type agentEventService struct {
	app    *App
	ctx    context.Context
	cancel context.CancelFunc

	mu           sync.Mutex
	codex        codexRuntime
	startCodex   func(context.Context) (codexRuntime, error)
	subscribers  map[string]map[*agentstream.EventQueue]struct{}
	threadToTask map[string]string
	activeTurns  map[string]string
	turnCancels  map[string]context.CancelFunc
	claudeQueues map[string][]string
}

func newAgentEventService(app *App) *agentEventService {
	ctx, cancel := context.WithCancel(context.Background())
	service := &agentEventService{
		app:          app,
		ctx:          ctx,
		cancel:       cancel,
		subscribers:  map[string]map[*agentstream.EventQueue]struct{}{},
		threadToTask: map[string]string{},
		activeTurns:  map[string]string{},
		turnCancels:  map[string]context.CancelFunc{},
		claudeQueues: map[string][]string{},
	}
	service.startCodex = func(ctx context.Context) (codexRuntime, error) {
		projects, err := service.app.store.ListProjects()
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
	return service
}

func (s *agentEventService) Close() error {
	s.cancel()
	s.mu.Lock()
	codex := s.codex
	s.codex = nil
	for taskID, subscribers := range s.subscribers {
		for subscriber := range subscribers {
			subscriber.Close()
		}
		delete(s.subscribers, taskID)
	}
	s.threadToTask = map[string]string{}
	s.activeTurns = map[string]string{}
	s.claudeQueues = map[string][]string{}
	for _, cancel := range s.turnCancels {
		cancel()
	}
	s.turnCancels = map[string]context.CancelFunc{}
	s.mu.Unlock()
	if codex != nil {
		return codex.Close()
	}
	return nil
}

func (s *agentEventService) SubscribeAgentEvents(ctx context.Context, task agxdiscord.TaskSummary) (<-chan agentstream.Event, error) {
	if !isCodexTask(task.Agent) && !isClaudeTask(task.Agent) {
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
	if isClaudeTask(task.Agent) && strings.TrimSpace(*task.AgentStreamKind) != claudeStreamKind {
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
	lock := s.app.taskLock(task.ID)
	lock.Lock()
	defer lock.Unlock()
	if !isCodexTask(task.Agent) && !isClaudeTask(task.Agent) {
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
		return s.startClaudeTurn(ctx, task, project, message)
	}
	client, err := s.ensureCodex(ctx)
	if err != nil {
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
	s.mu.Unlock()
	if err := s.app.store.UpdateTaskStatus(task.ID, db.StatusActive); err == nil {
		s.app.emitMetadataEvent(task.ProjectID)
		s.app.syncDiscordAsync()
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
	if err := s.app.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); err != nil {
		return err
	}
	s.rememberThread(task.ID, threadID)
	turn, err := client.TurnStart(ctx, threadID, s.conversationHandoff(task.ID, message), taskWorkingDir(task, project), task.AllMighty)
	if err != nil {
		return fmt.Errorf("start Codex turn after context handoff: %w", err)
	}
	s.mu.Lock()
	s.activeTurns[task.ID] = turn.Turn.ID
	s.mu.Unlock()
	_ = s.app.store.UpdateTaskStatus(task.ID, db.StatusActive)
	s.app.emitMetadataEvent(task.ProjectID)
	s.app.syncDiscordAsync()
	return nil
}

func (s *agentEventService) clearTaskContext(ctx context.Context, task db.Task, project db.Project) error {
	if isClaudeTask(task.Agent) {
		return s.clearClaudeTaskContext(task)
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
	if err := s.app.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); err != nil {
		return err
	}
	_ = s.app.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
	s.rememberThread(task.ID, threadID)
	s.recordContextCleared(task)
	s.app.emitMetadataEvent(task.ProjectID)
	s.app.syncDiscordAsync()
	return nil
}

func (s *agentEventService) clearClaudeTaskContext(task db.Task) error {
	s.mu.Lock()
	cancel := s.turnCancels[task.ID]
	delete(s.activeTurns, task.ID)
	delete(s.turnCancels, task.ID)
	delete(s.claudeQueues, task.ID)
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
	if err := s.app.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); err != nil {
		return err
	}
	_ = s.app.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
	s.recordContextCleared(task)
	s.app.emitMetadataEvent(task.ProjectID)
	s.app.syncDiscordAsync()
	return nil
}

func (s *agentEventService) recordContextCleared(task db.Task) {
	_ = s.app.store.AppendTaskTranscriptMessage(task.ID, "status", "Context cleared.", nil, nil)
}

func (s *agentEventService) PrepareTask(ctx context.Context, task db.Task, project db.Project) error {
	if isClaudeTask(task.Agent) {
		return s.ensureClaudeStreamTask(task)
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
	if isClaudeTask(task.Agent) {
		s.mu.Lock()
		cancel := s.turnCancels[task.ID]
		delete(s.activeTurns, task.ID)
		delete(s.turnCancels, task.ID)
		delete(s.claudeQueues, task.ID)
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil
	}
	if !isCodexTask(task.Agent) {
		return agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	if task.AgentThreadID == nil || strings.TrimSpace(*task.AgentThreadID) == "" {
		return fmt.Errorf("task %s has no Codex thread", task.ID)
	}
	client, err := s.ensureCodex(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	activeTurn := s.activeTurns[task.ID]
	s.mu.Unlock()
	if activeTurn == "" {
		return nil
	}
	return client.TurnInterrupt(ctx, *task.AgentThreadID, activeTurn)
}

func (s *agentEventService) ensureCodex(ctx context.Context) (codexRuntime, error) {
	s.mu.Lock()
	if s.codex != nil {
		client := s.codex
		s.mu.Unlock()
		return client, nil
	}
	start := s.startCodex
	s.mu.Unlock()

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
				if err := s.app.store.UpdateTaskAgentStream(task.ID, &threadID, task.AgentEventCursor, &streamKind); err != nil {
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
	if err := s.app.store.UpdateTaskAgentStream(task.ID, &threadID, task.AgentEventCursor, &streamKind); err != nil {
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
	} else {
		delete(s.activeTurns, task.ID)
	}
	s.mu.Unlock()

	if task.Status != db.StatusActive || (!latest.IsInterrupted() && !latest.IsFailed()) {
		return
	}

	message := "Previous Codex turn was interrupted while AGX was disconnected. It was not retried automatically."
	if latest.IsFailed() {
		message = "Previous Codex turn failed while AGX was disconnected. It was not retried automatically."
	}
	_ = s.app.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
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
	s.app.emitMetadataEvent(task.ProjectID)
	s.app.syncDiscordAsync()
}

func (s *agentEventService) StopTask(ctx context.Context, task db.Task) error {
	if task.AgentStreamKind == nil || *task.AgentStreamKind == "" {
		return agentstream.UnsupportedError{TaskID: task.ID, Agent: task.Agent}
	}
	if isClaudeTask(task.Agent) {
		_ = s.InterruptTask(ctx, task)
		return s.app.store.UpdateTaskAgentStream(task.ID, nil, task.AgentEventCursor, nil)
	}
	if err := s.InterruptTask(ctx, task); err != nil {
		return err
	}
	return s.app.store.UpdateTaskAgentStream(task.ID, nil, task.AgentEventCursor, nil)
}

func (s *agentEventService) ensureClaudeStreamTask(task db.Task) error {
	threadID := claudeThreadID(task)
	if threadID == task.ID && task.AgentEventCursor != nil && strings.TrimSpace(*task.AgentEventCursor) != "" {
		threadID = strings.TrimSpace(*task.AgentEventCursor)
	}
	streamKind := claudeStreamKind
	if err := s.app.store.UpdateTaskAgentStream(task.ID, &threadID, task.AgentEventCursor, &streamKind); err != nil {
		return err
	}
	return nil
}

func (s *agentEventService) startClaudeTurn(ctx context.Context, task db.Task, project db.Project, message string) error {
	if err := s.ensureClaudeStreamTask(task); err != nil {
		return err
	}
	s.mu.Lock()
	if s.activeTurns[task.ID] != "" {
		s.claudeQueues[task.ID] = append(s.claudeQueues[task.ID], message)
		s.mu.Unlock()
		return nil
	}
	turnID, turnCtx, cancel := s.reserveClaudeTurnLocked(task.ID)
	s.mu.Unlock()

	s.launchClaudeTurn(task, project, turnID, turnCtx, cancel, message)
	return nil
}

func (s *agentEventService) reserveClaudeTurnLocked(taskID string) (string, context.Context, context.CancelFunc) {
	turnID := fmt.Sprintf("%s:%d", taskID, time.Now().UnixNano())
	turnCtx, cancel := context.WithCancel(s.ctx)
	s.activeTurns[taskID] = turnID
	s.turnCancels[taskID] = cancel
	return turnID, turnCtx, cancel
}

func (s *agentEventService) launchClaudeTurn(task db.Task, project db.Project, turnID string, turnCtx context.Context, cancel context.CancelFunc, message string) {
	if err := s.app.store.UpdateTaskStatus(task.ID, db.StatusActive); err == nil {
		s.app.emitMetadataEvent(task.ProjectID)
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
	messages, err := s.app.store.ListTaskTranscriptMessages(taskID, 100)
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
		_ = s.app.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
		s.app.emitMetadataEvent(task.ProjectID)
		s.app.syncDiscordAsync()
		s.finishClaudeTurn(task, project, turnID, false)
		return
	}
	if err != nil {
		kind := agentstream.EventError
		text := err.Error()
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
		_ = s.app.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
		s.app.emitMetadataEvent(task.ProjectID)
		s.app.syncDiscordAsync()
		s.finishClaudeTurn(task, project, turnID, errors.Is(err, claudestream.ErrToolStalled))
		return
	}
	_ = s.app.store.UpdateTaskStatus(task.ID, db.StatusWaiting)
	s.app.emitMetadataEvent(task.ProjectID)
	s.app.syncDiscordAsync()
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
	refreshed, err := s.app.store.GetTask(task.ID)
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
			_ = s.app.store.UpdateTaskAgentStream(task.ID, &threadID, &cursor, &streamKind)
			task.AgentThreadID = &threadID
			task.AgentEventCursor = &cursor
			task.AgentStreamKind = &streamKind
			err = s.execClaudeStreamOnce(ctx, task, project, turnID, message)
		}
	}
	if ctx.Err() == nil && claudeSessionTooLarge(err) {
		threadID := db.NewTaskID()
		streamKind := claudeStreamKind
		if updateErr := s.app.store.UpdateTaskAgentStream(task.ID, &threadID, nil, &streamKind); updateErr != nil {
			return fmt.Errorf("rotate oversized Claude session: %w", updateErr)
		}
		task.AgentThreadID = &threadID
		task.AgentEventCursor = nil
		task.AgentStreamKind = &streamKind
		s.rememberThread(task.ID, threadID)
		retryMessage = s.conversationHandoff(task.ID, rawMessage)
		err = s.execClaudeStreamOnce(ctx, task, project, turnID, retryMessage)
	}
	if ctx.Err() == nil && errors.Is(err, errClaudeEmptyResponse) {
		err = s.execClaudeStreamOnce(ctx, task, project, turnID, retryMessage)
	}
	return err
}

func (s *agentEventService) conversationHandoff(taskID, current string) string {
	messages, err := s.app.store.ListTaskTranscriptMessages(taskID, 200)
	if err != nil {
		return current
	}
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
	registry := s.app.registryForProject(project.Path)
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
				_ = s.app.store.UpdateTaskAgentStream(task.ID, &threadID, &cursor, &streamKind)
			}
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
	if stallErr := toolWatchdog.Err(); stallErr != nil {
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
			_ = s.app.store.UpdateTaskAgentStream(task.ID, &cursor, &cursor, &streamKind)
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
	args := []string{"--print", "--verbose", "--output-format", "stream-json", "--disallowedTools", "AskUserQuestion"}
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

func (s *agentEventService) forgetRuntime(client codexRuntime) {
	s.mu.Lock()
	if s.codex == client {
		s.codex = nil
		s.activeTurns = map[string]string{}
	}
	s.mu.Unlock()
}

func (s *agentEventService) forwardCodexEvents(client codexRuntime) {
	defer s.forgetRuntime(client)
	for notification := range client.Events() {
		if codexapp.IsInputRequest(notification) {
			_ = client.CancelInputRequest(notification)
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
		task, err := s.app.store.GetTask(taskID)
		if err != nil {
			continue
		}
		summary := agentstream.TaskSummary{ID: task.ID, Agent: task.Agent, AgentThreadID: task.AgentThreadID}
		event, ok, err := codexapp.MapNotification(summary, notification)
		if err != nil || !ok {
			continue
		}
		if event.Kind == agentstream.EventError && agentContextTooLarge(errors.New(event.Error)) {
			s.mu.Lock()
			delete(s.activeTurns, taskID)
			s.mu.Unlock()
			project, projectErr := s.app.store.GetProject(task.ProjectID)
			message := ""
			if task.LastUserPrompt != nil {
				message = strings.TrimSpace(*task.LastUserPrompt)
			}
			if projectErr == nil && message != "" {
				go func() {
					if recoveryErr := s.restartCodexContext(s.ctx, client, task, project, message); recoveryErr != nil {
						event.Error = recoveryErr.Error()
						s.publish(task.ID, event)
					}
				}()
				continue
			}
		}
		if event.Kind == agentstream.EventTurnStarted && event.TurnID != "" {
			s.mu.Lock()
			s.activeTurns[taskID] = event.TurnID
			s.mu.Unlock()
		}
		turnCompleted := event.Kind == agentstream.EventTurnCompleted
		completedCurrentTurn := turnCompleted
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
			}
			s.mu.Unlock()
		}
		if event.Cursor != "" {
			cursor := event.Cursor
			_ = s.app.store.UpdateTaskAgentEventCursor(taskID, &cursor)
		}
		s.publish(taskID, event)
		if turnCompleted && completedCurrentTurn {
			_ = s.app.store.UpdateTaskStatus(taskID, db.StatusWaiting)
			s.app.emitMetadataEvent(task.ProjectID)
			s.app.syncDiscordAsync()
		}
	}
}

func (s *agentEventService) answerCodexApproval(client codexRuntime, notification codexapp.Notification) {
	decision := codexapp.DecisionDecline
	s.mu.Lock()
	taskID := s.taskIDForNotificationLocked(notification)
	s.mu.Unlock()
	if taskID != "" {
		if task, err := s.app.store.GetTask(taskID); err == nil && task.AllMighty {
			decision = codexapp.DecisionAccept
		}
	}
	_ = client.ApproveRequest(notification, decision)
}

func (s *agentEventService) taskIDForNotificationLocked(notification codexapp.Notification) string {
	threadID := notificationThreadID(notification)
	if threadID == "" {
		return ""
	}
	return s.threadToTask[threadID]
}

func (s *agentEventService) publish(taskID string, event agentstream.Event) {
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
		role = "assistant"
		body = event.Text
	case agentstream.EventError:
		role = "status"
		if strings.TrimSpace(event.Error) != "" {
			body = "Error: " + event.Error
		} else {
			body = event.Text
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
	_ = s.app.store.AppendTaskTranscriptMessage(taskID, role, body, turnID, nil)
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
