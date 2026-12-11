package museapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestServeArgsDisableBothSandboxLayers(t *testing.T) {
	got := serveArgs(Options{Provider: "echo", DisableSandbox: true, EnableInternet: true, TrustWorkspace: true, Ephemeral: true, WritableDirs: []string{"/repo", "/repo"}})
	want := []string{"serve", "--provider", "echo", "--no-session-log", "--disable-sandbox", "--trust-workspace"}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		// "/" covers every project, so per-project dirs are omitted.
		want = append([]string{"--dangerously-enable-internet-mode", "--meta-add-writable-dir", "/"}, want...)
	} else {
		want = append([]string{"--meta-add-writable-dir", "/repo"}, want...)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("serveArgs() = %#v, want %#v", got, want)
	}
}

func TestExistingWritableDirsSkipsMissingAndFiles(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := existingWritableDirs([]string{"", filepath.Join(dir, "missing"), file, dir}), []string{dir}; !reflect.DeepEqual(got, want) {
		t.Fatalf("existingWritableDirs() = %#v, want %#v", got, want)
	}
}

func TestIsCursorInvalid(t *testing.T) {
	if !IsCursorInvalid(&CallError{Code: -32011, Message: "this cursor is not valid on this host"}) {
		t.Fatal("expected stale cursor error to be recognized")
	}
	if IsCursorInvalid(&CallError{Code: -32020, Message: "session not found"}) {
		t.Fatal("session-not-found must not be treated as a stale cursor")
	}
}

func TestServeArgsKeepSandboxByDefault(t *testing.T) {
	if got, want := serveArgs(Options{}), []string{"serve"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("serveArgs() = %#v, want %#v", got, want)
	}
}

func TestClientCallAndNotification(t *testing.T) {
	reader, serverWriter := io.Pipe()
	serverReader, writer := io.Pipe()
	client := NewClient(reader, writer, nil)
	defer client.Close()

	go func() {
		defer serverWriter.Close()
		line, _ := bufio.NewReader(serverReader).ReadString('\n')
		var request map[string]any
		_ = json.Unmarshal([]byte(line), &request)
		id := request["id"]
		_, _ = serverWriter.Write([]byte(`{"jsonrpc":"2.0","id":` + jsonNumber(id) + `,"result":{"ok":true}}` + "\n"))
		_, _ = serverWriter.Write([]byte(`{"jsonrpc":"2.0","method":"item/delta","params":{"delta":"hi"}}` + "\n"))
	}()

	var result struct {
		OK bool `json:"ok"`
	}
	if err := client.Call(context.Background(), "test", map[string]string{"value": "x"}, &result); err != nil {
		t.Fatal(err)
	}
	if !result.OK {
		t.Fatal("result not decoded")
	}
	select {
	case event := <-client.Events():
		if event.Method != "item/delta" || !strings.Contains(string(event.Params), "hi") {
			t.Fatalf("event = %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("notification not received")
	}
}

func TestCursorlessViewCallsOmitCursorFields(t *testing.T) {
	reader, serverWriter := io.Pipe()
	serverReader, writer := io.Pipe()
	client := NewClient(reader, writer, nil)
	defer client.Close()
	requests := make(chan map[string]any, 2)
	go func() {
		defer serverWriter.Close()
		scanner := bufio.NewScanner(serverReader)
		for scanner.Scan() {
			var request map[string]any
			_ = json.Unmarshal(scanner.Bytes(), &request)
			requests <- request
			_, _ = serverWriter.Write([]byte(`{"jsonrpc":"2.0","id":` + jsonNumber(request["id"]) + `,"result":{}}` + "\n"))
		}
	}()

	if _, err := client.ViewPage(context.Background(), "session-1", "", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ViewSubscribe(context.Background(), "session-1", ""); err != nil {
		t.Fatal(err)
	}
	page, subscribe := <-requests, <-requests
	if params := page["params"].(map[string]any); params["cursor"] != nil {
		t.Fatalf("view/page params = %#v, cursor must be omitted", params)
	}
	if params := subscribe["params"].(map[string]any); params["after"] != nil {
		t.Fatalf("view/subscribe params = %#v, after must be omitted", params)
	}
}

func TestClientRespondsToServerRequest(t *testing.T) {
	input := bytes.NewBufferString(`{"jsonrpc":"2.0","id":"request-1","method":"approval/request","params":{}}` + "\n")
	var output bytes.Buffer
	client := NewClient(input, &output, nil)
	event := <-client.Events()
	if err := client.Respond(event, map[string]any{"presented": true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"id":"request-1"`) || !strings.Contains(output.String(), `"presented":true`) {
		t.Fatalf("response = %s", output.String())
	}
}

func jsonNumber(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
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
