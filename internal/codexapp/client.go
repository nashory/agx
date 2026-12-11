package codexapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nashory/agx/internal/processtree"
)

// StreamKind identifies Codex app-server event streams persisted on tasks.
const StreamKind = "codex-app-server"

// Options configures how the Codex app-server subprocess is launched.
type Options struct {
	Command      string
	WritableDirs []string
}

// Client is a JSON-RPC client for `codex app-server --listen stdio://`.
//
// It multiplexes request/response calls with server notifications on the same
// stdio stream and exposes notifications through Events.
type Client struct {
	writer io.Writer
	closer io.Closer

	nextID atomic.Int64

	writeMu sync.Mutex

	mu      sync.Mutex
	pending map[int64]chan response
	events  chan Notification
	done    chan struct{}
	err     error

	stderrMu   sync.Mutex
	stderrBuf  []string
	stderrDone chan struct{}
	closeOnce  sync.Once
	closeErr   error
}

// maxStderrLines bounds the retained app-server stderr so a chatty subprocess
// cannot grow the buffer without limit; only the most recent lines matter for
// diagnosing a failure.
const maxStderrLines = 100

const (
	maxAppServerFrameBytes = 64 * 1024 * 1024
	maxStderrLineBytes     = 4 * 1024 * 1024
)

// Notification is a server-initiated Codex app-server message. A server-initiated
// request (one that expects a response, such as an approval request) carries a
// non-empty RequestID; rawID preserves its original JSON id so Respond can echo
// it back with the correct type.
type Notification struct {
	Method    string
	RequestID string
	Params    json.RawMessage

	rawID json.RawMessage
}

type response struct {
	result json.RawMessage
	err    error
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// CallError is a JSON-RPC error returned by the Codex app-server. Callers can
// inspect Code and Message to handle specific failures (for example a rejected
// thread-settings override under a managed Codex config).
type CallError struct {
	Code    int
	Message string
}

func (e *CallError) Error() string {
	return fmt.Sprintf("codex app-server %d: %s", e.Code, e.Message)
}

// Start launches the Codex app-server subprocess and returns a connected client.
// Closing the client kills the subprocess and waits for it to exit.
func Start(ctx context.Context, opts Options) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	command := strings.TrimSpace(opts.Command)
	if command == "" {
		command = "codex"
	}
	cmd := exec.Command(command, appServerArgs(existingWritableDirs(opts.WritableDirs))...)
	processtree.Prepare(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	client := NewClient(stdout, stdin, closerFunc(func() error {
		_ = stdin.Close()
		_ = processtree.Terminate(cmd)
		return cmd.Wait()
	}))
	client.captureStderr(stderr)
	return client, nil
}

// captureStderr drains the app-server stderr into a bounded ring buffer so a
// failure that codex only reports on stderr (a crash, auth error, or panic) can
// still be surfaced to the operator. Codex stderr is otherwise discarded.
func (c *Client) captureStderr(reader io.Reader) {
	if c == nil || reader == nil {
		return
	}
	done := make(chan struct{})
	c.stderrMu.Lock()
	c.stderrDone = done
	c.stderrMu.Unlock()
	go func() {
		defer close(done)
		buffered := bufio.NewReaderSize(reader, 64*1024)
		for {
			raw, ok, err := readLineLimited(buffered, maxStderrLineBytes, "codex app-server stderr line")
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				c.appendStderrLine(err.Error())
				if isLineTooLong(err) {
					continue
				}
				return
			}
			if !ok {
				return
			}
			line := strings.TrimRight(string(raw), "\r\n")
			if strings.TrimSpace(line) == "" {
				continue
			}
			c.appendStderrLine(line)
		}
	}()
}

func (c *Client) appendStderrLine(line string) {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	c.stderrBuf = append(c.stderrBuf, line)
	if len(c.stderrBuf) > maxStderrLines {
		c.stderrBuf = c.stderrBuf[len(c.stderrBuf)-maxStderrLines:]
	}
}

// RecentStderr returns the most recent app-server stderr lines captured so far.
func (c *Client) RecentStderr() string {
	if c == nil {
		return ""
	}
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	return strings.Join(c.stderrBuf, "\n")
}

// InitializeError annotates a failed Initialize with the launcher's stderr, so
// a startup crash reports its cause instead of a bare EOF.
func (c *Client) InitializeError(err error) error {
	if err == nil {
		return nil
	}
	stderr := strings.TrimSpace(c.StderrAfterExit(2 * time.Second))
	if stderr == "" {
		return fmt.Errorf("start codex app-server: %w", err)
	}
	return fmt.Errorf("start codex app-server: %w\n\nRecent codex output:\n%s", err, stderr)
}

// StderrAfterExit waits up to timeout for the app-server stderr stream to
// close, then returns the captured lines. Use it after a startup failure so the
// launcher's final error message is not lost to a read race.
func (c *Client) StderrAfterExit(timeout time.Duration) string {
	if c == nil {
		return ""
	}
	c.stderrMu.Lock()
	done := c.stderrDone
	c.stderrMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(timeout):
		}
	}
	return c.RecentStderr()
}

func appServerArgs(writableDirs []string) []string {
	args := make([]string, 0, 4+len(writableDirs)*2)
	// Windows still supports its legacy sandbox-disable flag. The current
	// macOS/Linux launcher ignores the old flags and uses its unrestricted
	// internet mode plus an explicit filesystem root instead.
	switch runtime.GOOS {
	case "windows":
		args = append(args, "--dangerously-disable-win-sandbox")
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		// "/" already covers every project root, so per-project dirs are
		// redundant. Passing them anyway breaks startup: the launcher rejects
		// more than 10 extra writable roots and exits before the app-server
		// speaks, which surfaces to callers as a bare EOF.
		args = append(args,
			"--dangerously-enable-internet-mode",
			"--meta-add-writable-dir", "/",
		)
		return append(args, "app-server", "--listen", "stdio://")
	}
	seen := make(map[string]struct{}, len(writableDirs))
	for _, dir := range writableDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		args = append(args, "--meta-add-writable-dir", dir)
	}
	return append(args, "app-server", "--listen", "stdio://")
}

func existingWritableDirs(dirs []string) []string {
	existing := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		info, err := os.Stat(dir)
		if err == nil && info.IsDir() {
			existing = append(existing, dir)
		}
	}
	return existing
}

// NewClient creates a client over an existing reader/writer pair. It is used by
// tests and by Start after wiring process stdio.
func NewClient(reader io.Reader, writer io.Writer, closer io.Closer) *Client {
	client := &Client{
		writer:  writer,
		closer:  closer,
		pending: map[int64]chan response{},
		events:  make(chan Notification, 128),
		done:    make(chan struct{}),
	}
	go client.readLoop(reader)
	return client
}

// Close closes the underlying app-server connection or process. It is safe on a
// nil client or a client without a closer.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.closer == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.closeErr = c.closer.Close()
	})
	return c.closeErr
}

// Events returns the notification stream. The channel closes when the reader
// loop exits.
func (c *Client) Events() <-chan Notification {
	return c.events
}

// Call sends one JSON-RPC request and decodes the result into result when
// non-nil. It removes pending calls on context cancellation or transport
// failure.
func (c *Client) Call(ctx context.Context, method string, params any, result any) error {
	raw, err := c.callRaw(ctx, method, params)
	if err != nil {
		return err
	}
	if result == nil || len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, result)
}

// Respond replies to a server-initiated request using the same JSON-RPC id the
// server sent. It is used to answer approval requests and is safe to call
// concurrently with in-flight Call requests.
func (c *Client) Respond(n Notification, result any) error {
	if len(n.rawID) == 0 {
		return fmt.Errorf("codex app-server notification has no request id to respond to")
	}
	c.mu.Lock()
	failErr := c.err
	c.mu.Unlock()
	if failErr != nil {
		return failErr
	}
	payload := map[string]any{"id": n.rawID}
	if result != nil {
		payload["result"] = result
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.writeMessage(data)
}

// writeMessage serializes writes to the app-server so concurrent Call and
// Respond invocations never interleave partial JSON-RPC frames on the stream.
func (c *Client) writeMessage(data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.writer.Write(append(data, '\n'))
	return err
}

func (c *Client) callRaw(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if strings.TrimSpace(method) == "" {
		return nil, fmt.Errorf("codex app-server method is required")
	}
	id := c.nextID.Add(1)
	wait := make(chan response, 1)
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	c.pending[id] = wait
	c.mu.Unlock()

	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	data, err := json.Marshal(payload)
	if err != nil {
		c.removePending(id)
		return nil, err
	}
	if err := c.writeMessage(data); err != nil {
		c.removePending(id)
		return nil, err
	}
	select {
	case <-ctx.Done():
		c.removePending(id)
		return nil, ctx.Err()
	case <-c.done:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = io.EOF
		}
		return nil, err
	case response := <-wait:
		return response.result, response.err
	}
}

func (c *Client) readLoop(reader io.Reader) {
	defer close(c.done)
	defer close(c.events)
	buffered := bufio.NewReaderSize(reader, 64*1024)
	for {
		line, ok, err := readLineLimited(buffered, maxAppServerFrameBytes, "codex app-server message")
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.fail(err)
			}
			return
		}
		if !ok {
			return
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var message rpcMessage
		if err := json.Unmarshal(line, &message); err != nil {
			c.fail(fmt.Errorf("decode codex app-server message: %w", err))
			return
		}
		if message.Method != "" {
			c.publishNotification(Notification{Method: message.Method, RequestID: rawIDString(message.ID), Params: message.Params, rawID: message.ID})
			continue
		}
		if len(message.ID) > 0 {
			c.handleResponse(message)
		}
	}
}

type lineTooLongError struct {
	source string
	limit  int
}

func (e lineTooLongError) Error() string {
	return fmt.Sprintf("%s exceeded %s limit", e.source, formatByteLimit(e.limit))
}

func isLineTooLong(err error) bool {
	var tooLong lineTooLongError
	return errors.As(err, &tooLong)
}

func readLineLimited(reader *bufio.Reader, maxBytes int, source string) ([]byte, bool, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(fragment) > 0 {
			if len(line)+len(fragment) > maxBytes {
				if !bytes.Contains(fragment, []byte{'\n'}) {
					discardLine(reader)
				}
				return nil, false, lineTooLongError{source: source, limit: maxBytes}
			}
			line = append(line, fragment...)
		}
		switch {
		case err == nil:
			return line, true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(line) > 0 {
				return line, true, nil
			}
			return nil, false, io.EOF
		default:
			return nil, false, err
		}
	}
}

func discardLine(reader *bufio.Reader) {
	for {
		fragment, err := reader.ReadSlice('\n')
		if bytes.Contains(fragment, []byte{'\n'}) || err == nil || errors.Is(err, io.EOF) {
			return
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return
		}
	}
}

func formatByteLimit(size int) string {
	if size%(1024*1024) == 0 {
		return fmt.Sprintf("%d MiB", size/(1024*1024))
	}
	if size%1024 == 0 {
		return fmt.Sprintf("%d KiB", size/1024)
	}
	return fmt.Sprintf("%d bytes", size)
}

func rawIDString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	return string(raw)
}

func (c *Client) publishNotification(notification Notification) {
	select {
	case c.events <- notification:
	default:
	}
}

func (c *Client) handleResponse(message rpcMessage) {
	id, err := parseID(message.ID)
	if err != nil {
		c.fail(err)
		return
	}
	c.mu.Lock()
	wait := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if wait == nil {
		return
	}
	if message.Error != nil {
		wait <- response{err: &CallError{Code: message.Error.Code, Message: message.Error.Message}}
		return
	}
	wait <- response{result: message.Result}
}

func (c *Client) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// fail permanently marks the client failed and wakes every pending request with
// err. Later calls return the stored error.
func (c *Client) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	pending := c.pending
	c.pending = map[int64]chan response{}
	c.mu.Unlock()
	for _, wait := range pending {
		wait <- response{err: err}
	}
}

func parseID(raw json.RawMessage) (int64, error) {
	var number int64
	if err := json.Unmarshal(raw, &number); err == nil {
		return number, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, fmt.Errorf("decode codex app-server response id: %w", err)
	}
	return strconv.ParseInt(text, 10, 64)
}

type closerFunc func() error

func (f closerFunc) Close() error {
	return f()
}
