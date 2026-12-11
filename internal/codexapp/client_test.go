package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nashory/agx/internal/agentstream"
)

func TestClientCapturesRecentStderr(t *testing.T) {
	client := &Client{}
	client.captureStderr(strings.NewReader("first line\n\nsecond line\n"))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(client.RecentStderr(), "second line") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	got := client.RecentStderr()
	if !strings.Contains(got, "first line") || !strings.Contains(got, "second line") {
		t.Fatalf("RecentStderr() = %q, want captured stderr lines", got)
	}
	if strings.Contains(got, "\n\n") {
		t.Fatalf("RecentStderr() = %q, want blank lines skipped", got)
	}
}

func TestNilClientRecentStderrIsEmpty(t *testing.T) {
	if got := (*Client)(nil).RecentStderr(); got != "" {
		t.Fatalf("nil RecentStderr() = %q, want empty", got)
	}
}

func TestClientCallSendsRequestAndDecodesResponse(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)

	done := make(chan error, 1)
	go func() {
		var request map[string]any
		if err := json.NewDecoder(server).Decode(&request); err != nil {
			done <- err
			return
		}
		if request["method"] != MethodInitialize {
			t.Errorf("method = %v, want %s", request["method"], MethodInitialize)
		}
		_, err := server.Write([]byte(`{"id":1,"result":{"userAgent":"codex-test","codexHome":"/tmp/codex"}}` + "\n"))
		done <- err
	}()

	response, err := client.Initialize(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if response.UserAgent != "codex-test" || response.CodexHome != "/tmp/codex" {
		t.Fatalf("response = %#v", response)
	}
}

func TestClientPublishesNotifications(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)

	_, err := server.Write([]byte(`{"method":"item/agentMessage/delta","params":{"delta":"hello"}}` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	notification := <-client.Events()
	if notification.Method != NotifyAgentMessageDelta || !strings.Contains(string(notification.Params), "hello") {
		t.Fatalf("notification = %#v", notification)
	}
}

func TestClientPublishesLargeNotificationFrame(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)

	delta := strings.Repeat("x", 8*1024*1024+1024)
	payload, err := json.Marshal(map[string]any{
		"method": NotifyAgentMessageDelta,
		"params": map[string]any{"delta": delta},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload = append(payload, '\n')

	done := make(chan error, 1)
	go func() {
		_, err := server.Write(payload)
		done <- err
	}()

	select {
	case notification := <-client.Events():
		if notification.Method != NotifyAgentMessageDelta {
			t.Fatalf("method = %q, want %q", notification.Method, NotifyAgentMessageDelta)
		}
		if !strings.Contains(string(notification.Params[:128]), `"delta":"`) {
			t.Fatalf("params prefix = %q, want delta JSON", string(notification.Params[:128]))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for large notification")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestClientTreatsServerRequestAsNotification(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)

	_, err := server.Write([]byte(`{"id":"approval-1","method":"item/commandExecution/requestApproval","params":{"threadId":"thread-1"}}` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	notification := <-client.Events()
	if notification.Method != "item/commandExecution/requestApproval" || notification.RequestID != "approval-1" {
		t.Fatalf("notification = %#v", notification)
	}
}

func TestClientDoesNotBlockResponsesWhenNotificationBufferIsFull(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)

	done := make(chan error, 1)
	go func() {
		for i := 0; i < cap(client.events)+10; i++ {
			if _, err := server.Write([]byte(`{"method":"warning","params":{"message":"x"}}` + "\n")); err != nil {
				done <- err
				return
			}
		}
		var request map[string]any
		if err := json.NewDecoder(server).Decode(&request); err != nil {
			done <- err
			return
		}
		_, err := server.Write([]byte(`{"id":1,"result":{"userAgent":"codex-test","codexHome":"/tmp/codex"}}` + "\n"))
		done <- err
	}()

	if _, err := client.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAppServerArgsDisableSandboxPerOS(t *testing.T) {
	args := appServerArgs([]string{"/repo/one", "", "/repo/two", "/repo/one"})
	sandboxFlag := map[string]string{
		"windows": "--dangerously-disable-win-sandbox",
	}[runtime.GOOS]

	var want []string
	if sandboxFlag != "" {
		want = append(want, sandboxFlag)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		// "/" covers every project, so per-project dirs are omitted; the
		// launcher rejects more than 10 extra writable roots.
		want = append(want,
			"--dangerously-enable-internet-mode",
			"--meta-add-writable-dir", "/",
		)
	} else {
		want = append(want,
			"--meta-add-writable-dir", "/repo/one",
			"--meta-add-writable-dir", "/repo/two",
		)
	}
	want = append(want, "app-server", "--listen", "stdio://")
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("appServerArgs() = %#v, want %#v", args, want)
	}
}

func TestExistingWritableDirsSkipsMissingAndNonDirectoryPaths(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{dir, dir}
	got := existingWritableDirs([]string{"", filepath.Join(dir, "missing"), file, dir, dir})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("existingWritableDirs() = %#v, want %#v", got, want)
	}
}

func TestThreadStartSendsDangerFullAccessSandbox(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)

	done := make(chan error, 1)
	go func() {
		var request map[string]any
		if err := json.NewDecoder(server).Decode(&request); err != nil {
			done <- err
			return
		}
		if request["method"] != MethodThreadStart {
			t.Errorf("method = %v, want %s", request["method"], MethodThreadStart)
		}
		assertThreadDangerFullAccess(t, request)
		_, err := server.Write([]byte(`{"id":1,"result":{"thread":{"id":"thread-1","cwd":"/repo"}}}` + "\n"))
		done <- err
	}()

	if _, err := client.ThreadStart(context.Background(), "/repo", true); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestThreadStartFailsWhenPermissionOverrideIsRejected(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)

	done := make(chan error, 1)
	go func() {
		var request map[string]any
		if err := json.NewDecoder(server).Decode(&request); err != nil {
			done <- err
			return
		}
		assertThreadDangerFullAccess(t, request)
		_, err := server.Write([]byte(`{"id":1,"error":{"code":-32600,"message":"invalid thread settings override: approval policy is managed"}}` + "\n"))
		done <- err
	}()

	if _, err := client.ThreadStart(context.Background(), "/repo", true); err == nil || !strings.Contains(err.Error(), "approval policy is managed") {
		t.Fatalf("ThreadStart() error = %v, want explicit permission override failure", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTurnStartSendsDangerFullAccessSandboxPolicy(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)

	done := make(chan error, 1)
	go func() {
		var request map[string]any
		if err := json.NewDecoder(server).Decode(&request); err != nil {
			done <- err
			return
		}
		if request["method"] != MethodTurnStart {
			t.Errorf("method = %v, want %s", request["method"], MethodTurnStart)
		}
		assertDangerFullAccessPolicy(t, request)
		_, err := server.Write([]byte(`{"id":1,"result":{"turn":{"id":"turn-1","status":"running"}}}` + "\n"))
		done <- err
	}()

	if _, err := client.TurnStart(context.Background(), "thread-1", "touch file", "/repo", true); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestThreadResumeTurnSteerAndInterruptMethods(t *testing.T) {
	tests := []struct {
		name       string
		call       func(context.Context, *Client) error
		wantMethod string
		wantParam  string
		response   string
	}{
		{
			name: "turn steer",
			call: func(ctx context.Context, client *Client) error {
				_, err := client.TurnSteer(ctx, "thread-1", "turn-1", "keep going")
				return err
			},
			wantMethod: MethodTurnSteer,
			wantParam:  `"text":"keep going"`,
			response:   `{"id":1,"result":null}`,
		},
		{
			name: "turn interrupt",
			call: func(ctx context.Context, client *Client) error {
				return client.TurnInterrupt(ctx, "thread-1", "turn-1")
			},
			wantMethod: MethodTurnInterrupt,
			wantParam:  `"turnId":"turn-1"`,
			response:   `{"id":1,"result":null}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, clientConn := net.Pipe()
			defer server.Close()
			defer clientConn.Close()
			client := NewClient(clientConn, clientConn, clientConn)
			done := make(chan error, 1)
			go func() {
				var raw json.RawMessage
				if err := json.NewDecoder(server).Decode(&raw); err != nil {
					done <- err
					return
				}
				text := string(raw)
				if !strings.Contains(text, `"method":"`+test.wantMethod+`"`) || !strings.Contains(text, test.wantParam) {
					t.Errorf("request = %s, want method %s and param %s", text, test.wantMethod, test.wantParam)
				}
				_, err := server.Write([]byte(test.response + "\n"))
				done <- err
			}()
			if err := test.call(context.Background(), client); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestThreadResumeUsesMetadataOnlyResponseAndLoadsLatestTurn(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)
	done := make(chan error, 1)
	go func() {
		decoder := json.NewDecoder(server)
		var resume map[string]any
		if err := decoder.Decode(&resume); err != nil {
			done <- err
			return
		}
		params, _ := resume["params"].(map[string]any)
		if resume["method"] != MethodThreadResume || params["excludeTurns"] != true {
			t.Errorf("resume request = %#v, want excludeTurns=true", resume)
		}
		if _, err := server.Write([]byte(`{"id":1,"result":{"thread":{"id":"thread-1","cwd":"/repo","turns":[]}}}` + "\n")); err != nil {
			done <- err
			return
		}
		var list map[string]any
		if err := decoder.Decode(&list); err != nil {
			done <- err
			return
		}
		listParams, _ := list["params"].(map[string]any)
		if list["method"] != MethodThreadTurnsList || listParams["limit"] != float64(1) || listParams["sortDirection"] != "desc" {
			t.Errorf("turn list request = %#v", list)
		}
		_, err := server.Write([]byte(`{"id":2,"result":{"data":[{"id":"turn-2","status":"inProgress"}],"nextCursor":"next"}}` + "\n"))
		done <- err
	}()

	response, err := client.ThreadResume(context.Background(), "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	latest, ok := response.Thread.LatestTurn()
	if !ok || latest.ID != "turn-2" || !latest.IsInProgress() {
		t.Fatalf("latest turn = %#v, %v", latest, ok)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestThreadResumeResponsePreservesTurnStatus(t *testing.T) {
	var response ThreadStartResponse
	if err := json.Unmarshal([]byte(`{
		"thread": {
			"id": "thread-1",
			"cwd": "/repo",
			"turns": [
				{"id": "turn-1", "status": "completed"},
				{"id": "turn-2", "status": "inProgress"}
			]
		}
	}`), &response); err != nil {
		t.Fatal(err)
	}
	latest, ok := response.Thread.LatestTurn()
	if !ok || latest.ID != "turn-2" || !latest.IsInProgress() {
		t.Fatalf("latest turn = %#v, %v", latest, ok)
	}
	if (Turn{Status: TurnStatusInterrupted}).IsInProgress() {
		t.Fatal("interrupted turn reported as in progress")
	}
}

func TestClientHandlesErrorResponseAndInvalidIDs(t *testing.T) {
	server, clientConn := net.Pipe()
	defer server.Close()
	defer clientConn.Close()
	client := NewClient(clientConn, clientConn, clientConn)
	done := make(chan error, 1)
	go func() {
		var request map[string]any
		if err := json.NewDecoder(server).Decode(&request); err != nil {
			done <- err
			return
		}
		_, err := server.Write([]byte(`{"id":1,"error":{"code":400,"message":"bad request"}}` + "\n"))
		done <- err
	}()
	if err := client.Call(context.Background(), "bad/method", nil, nil); err == nil || !strings.Contains(err.Error(), "bad request") {
		t.Fatalf("Call() error = %v, want RPC error", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if got, err := parseID(json.RawMessage(`"42"`)); err != nil || got != 42 {
		t.Fatalf("parseID string = (%d, %v), want 42", got, err)
	}
	if _, err := parseID(json.RawMessage(`{}`)); err == nil {
		t.Fatal("parseID object error = nil, want error")
	}
}

func TestClientCloseAndCallFailures(t *testing.T) {
	closed := false
	client := NewClient(strings.NewReader(""), failingWriter{}, closerFunc(func() error {
		closed = true
		return nil
	}))
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if !closed {
		t.Fatal("Close did not call closer")
	}
	if err := (*Client)(nil).Close(); err != nil {
		t.Fatalf("nil Close() error = %v, want nil", err)
	}
	if err := NewClient(strings.NewReader(""), failingWriter{}, nil).Close(); err != nil {
		t.Fatalf("Close without closer error = %v, want nil", err)
	}
	if err := client.Call(context.Background(), " ", nil, nil); err == nil || !strings.Contains(err.Error(), "method is required") {
		t.Fatalf("blank method error = %v, want method required", err)
	}
	if err := client.Call(context.Background(), "method", make(chan int), nil); err == nil {
		t.Fatal("Call with unmarshalable params error = nil, want error")
	}
	writerFailureClient := &Client{writer: failingWriter{}, pending: map[int64]chan response{}, events: make(chan Notification), done: make(chan struct{})}
	if err := writerFailureClient.Call(context.Background(), "method", nil, nil); err == nil || !errors.Is(err, errFailingWriter) {
		t.Fatalf("writer failure error = %v, want errFailingWriter", err)
	}
}

func assertDangerFullAccessPolicy(t *testing.T, request map[string]any) {
	t.Helper()
	params, ok := request["params"].(map[string]any)
	if !ok {
		t.Fatalf("params = %#v, want object", request["params"])
	}
	if params["approvalPolicy"] != "never" {
		t.Fatalf("approvalPolicy = %v, want never", params["approvalPolicy"])
	}
	sandbox, ok := params["sandboxPolicy"].(map[string]any)
	if !ok {
		t.Fatalf("sandboxPolicy = %#v, want object", params["sandboxPolicy"])
	}
	if sandbox["type"] != "dangerFullAccess" {
		t.Fatalf("sandboxPolicy.type = %v, want dangerFullAccess", sandbox["type"])
	}
}

func assertThreadDangerFullAccess(t *testing.T, request map[string]any) {
	t.Helper()
	params, ok := request["params"].(map[string]any)
	if !ok {
		t.Fatalf("params = %#v, want object", request["params"])
	}
	if params["approvalPolicy"] != "never" {
		t.Fatalf("approvalPolicy = %v, want never", params["approvalPolicy"])
	}
	if params["sandbox"] != "danger-full-access" {
		t.Fatalf("sandbox = %#v, want danger-full-access", params["sandbox"])
	}
	if _, exists := params["sandboxPolicy"]; exists {
		t.Fatalf("thread/start must not send turn-only sandboxPolicy: %#v", params)
	}
}

func TestMapNotificationMapsAgentMessageDelta(t *testing.T) {
	event, ok, err := MapNotification(testTask(), Notification{
		Method: NotifyAgentMessageDelta,
		Params: json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","itemId":"item-1","delta":"hello"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected mapped event")
	}
	if event.Kind != "assistant_delta" || event.Text != "hello" || event.TurnID != "turn-1" {
		t.Fatalf("event = %#v", event)
	}
}

func TestMapNotificationMapsCommandOutputDelta(t *testing.T) {
	event, ok, err := MapNotification(testTask(), Notification{
		Method: NotifyCommandOutput,
		Params: json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","itemId":"item-1","delta":"building"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected mapped event")
	}
	if event.Kind != agentstream.EventCommandOutputDelta || event.Command == nil || event.Command.Stdout != "building" {
		t.Fatalf("event = %#v", event)
	}
}

func TestMapNotificationMapsCompletedAgentMessage(t *testing.T) {
	event, ok, err := MapNotification(testTask(), Notification{
		Method: NotifyItemCompleted,
		Params: json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"agentMessage","id":"item-1","text":"final answer"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected mapped event")
	}
	if event.Kind != agentstream.EventAssistantMessage || event.Text != "final answer" || event.TurnID != "turn-1" {
		t.Fatalf("event = %#v", event)
	}
}

func TestMapNotificationMapsCompletedReasoningToThinkingDelta(t *testing.T) {
	event, ok, err := MapNotification(testTask(), Notification{
		Method: NotifyItemCompleted,
		Params: json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"reasoning","id":"item-1","summary":"Use Read tools to inspect files."}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected mapped event")
	}
	if event.Kind != agentstream.EventThinkingDelta || event.Text != "Use Read tools to inspect files." || event.TurnID != "turn-1" {
		t.Fatalf("event = %#v", event)
	}
}

func TestMapNotificationMapsCompletedToolCall(t *testing.T) {
	event, ok, err := MapNotification(testTask(), Notification{
		Method: NotifyItemCompleted,
		Params: json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","item":{"type":"toolCall","id":"item-1","name":"Read","input":{"file_path":"/tmp/README.md"}}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected mapped event")
	}
	if event.Kind != agentstream.EventToolStarted || event.Tool == nil || event.Tool.Name != "Read" || !strings.Contains(event.Tool.Input, "README.md") {
		t.Fatalf("event = %#v", event)
	}
}

func TestMapNotificationMapsIdleThreadStatusToTurnCompleted(t *testing.T) {
	event, ok, err := MapNotification(testTask(), Notification{
		Method: NotifyThreadStatus,
		Params: json.RawMessage(`{"threadId":"thread-1","status":{"type":"idle"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected mapped event")
	}
	if event.Kind != agentstream.EventTurnCompleted {
		t.Fatalf("event = %#v", event)
	}
}

func TestIsThreadNotFound(t *testing.T) {
	missing := &CallError{Code: -32600, Message: "no rollout found for thread id abc"}
	if !IsThreadNotFound(missing) {
		t.Fatal("expected missing rollout error to be recognized")
	}
	if IsThreadNotFound(&CallError{Code: -32600, Message: "connection closed"}) {
		t.Fatal("transient resume error was recognized as a missing thread")
	}
	if IsThreadNotFound(errors.New("no rollout found for thread id abc")) {
		t.Fatal("untyped error was recognized as a missing thread")
	}
}

func testTask() agentstream.TaskSummary {
	return agentstream.TaskSummary{ID: "task-1", Agent: "codex"}
}

var errFailingWriter = errors.New("write failed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errFailingWriter
}

func TestAppServerArgsStayUnderLauncherWritableRootLimit(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("writable root limit applies to the macOS/Linux launcher")
	}
	dirs := make([]string, 30)
	for i := range dirs {
		dirs[i] = fmt.Sprintf("/repo/%d", i)
	}
	count := 0
	for _, arg := range appServerArgs(dirs) {
		if arg == "--meta-add-writable-dir" {
			count++
		}
	}
	if count > 10 {
		t.Fatalf("appServerArgs() passed %d writable dirs; launcher allows at most 10", count)
	}
}

func TestInitializeErrorIncludesStderr(t *testing.T) {
	stderrReader, stderrWriter := io.Pipe()
	client := NewClient(strings.NewReader(""), io.Discard, nil)
	client.captureStderr(stderrReader)
	go func() {
		_, _ = stderrWriter.Write([]byte("Error: Too many writable sandbox directories requested\n"))
		_ = stderrWriter.Close()
	}()
	err := client.InitializeError(io.EOF)
	if !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "Too many writable sandbox directories") {
		t.Fatalf("InitializeError() = %v, want EOF annotated with stderr", err)
	}
}
