package cligateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"goated/internal/adminctl"
	"goated/internal/gateway"
	"goated/internal/msglog"
)

type recordingHandler struct {
	mu      sync.Mutex
	singles []gateway.IncomingMessage
	batches [][]gateway.IncomingMessage
	onEvent chan struct{}
}

func newRecordingHandler() *recordingHandler {
	return &recordingHandler{onEvent: make(chan struct{}, 16)}
}

func (h *recordingHandler) HandleMessage(ctx context.Context, msg gateway.IncomingMessage, responder gateway.Responder) error {
	h.mu.Lock()
	h.singles = append(h.singles, msg)
	h.mu.Unlock()
	select {
	case h.onEvent <- struct{}{}:
	default:
	}
	return nil
}

func (h *recordingHandler) HandleBatchMessage(ctx context.Context, msgs []gateway.IncomingMessage, responder gateway.Responder) error {
	h.mu.Lock()
	h.batches = append(h.batches, msgs)
	h.mu.Unlock()
	select {
	case h.onEvent <- struct{}{}:
	default:
	}
	return nil
}

func writeFakeCLI(t *testing.T, dir string) (string, string) {
	t.Helper()
	logFile := filepath.Join(dir, "invocations.log")
	scriptPath := filepath.Join(dir, "fake-cli.sh")
	script := `#!/bin/sh
set -eu
LOG="` + logFile + `"
SUB="$1"
shift || true
case "$SUB" in
  info)
    echo '{"protocol_version":1,"name":"mock_cli","version":"0.1.0","capabilities":{"threads":true,"media":true,"typing":true,"activity":true,"attachments":true},"formatting":"markdown"}'
    ;;
  send-message)
    BODY="$(cat)"
    printf 'send-message args=%s body=%s env_ver=%s\n' "$*" "$BODY" "${GOATED_PROTOCOL_VERSION:-}" >> "$LOG"
    echo '{"ok":true,"message_id":"out-1"}'
    ;;
  send-file)
    printf 'send-file args=%s\n' "$*" >> "$LOG"
    echo '{"ok":true,"message_id":"file-1"}'
    ;;
  status)
    printf 'status args=%s\n' "$*" >> "$LOG"
    echo '{"ok":true}'
    ;;
  activity)
    BODY="$(cat)"
    printf 'activity args=%s body=%s\n' "$*" "$BODY" >> "$LOG"
    echo '{"ok":true}'
    ;;
  receive)
    echo '{"type":"ready"}'
    echo '{"type":"message","chat_id":"main","message_id":"m1","user_id":"u-demo","user_name":"Demo User","text":"hello from cli","attachments":[{"path":"/tmp/a.png","filename":"a.png","mime_type":"image/png","bytes":12}]}'
    echo '{"type":"message","chat_id":"main","message_id":"m2","user_id":"u-demo","text":"/admin status"}'
    echo '{"type":"batch","chat_id":"main","messages":[{"message_id":"b1","text":"one"},{"message_id":"b2","text":"two"}]}'
    sleep 30
    ;;
  *)
    echo '{"ok":false,"error":"unknown subcommand"}'
    exit 2
    ;;
esac
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake cli: %v", err)
	}
	return scriptPath, logFile
}

func TestConnectorInfoSendMediaAndReceive(t *testing.T) {
	tmp := t.TempDir()
	scriptPath, logFile := writeFakeCLI(t, tmp)

	conn, err := NewConnector(Config{
		Command:      []string{scriptPath},
		Name:         "mock_cli",
		WorkspaceDir: tmp,
		LogDir:       tmp,
		AdminChatID:  "main",
		SendTimeout:  5 * time.Second,
		RestartDelay: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}

	ctx := msglog.WithRequestID(context.Background(), "req-42")
	info, err := conn.Info(ctx)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.ProtocolVersion != 1 || info.Name != "mock_cli" || !info.Capabilities.Media || !info.Capabilities.Typing {
		t.Fatalf("unexpected info: %+v", info)
	}

	if err := conn.SendMessage(ctx, "main", "Hello **Chef**!"); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if err := conn.SendThreadMessage(ctx, "main", "t-9", "Threaded reply"); err != nil {
		t.Fatalf("SendThreadMessage: %v", err)
	}
	if err := conn.SendMedia(ctx, "main", "/tmp/pic.png", "Look!", "photo"); err != nil {
		t.Fatalf("SendMedia: %v", err)
	}
	if err := conn.SendActivity(ctx, "main", json.RawMessage(`{"kind":"tool_result","turn_id":"req-42"}`)); err != nil {
		t.Fatalf("SendActivity: %v", err)
	}

	var adminReplies []string
	var adminMu sync.Mutex
	conn.adminExecute = func(sub string) adminctl.Result {
		return adminctl.Result{Reply: "admin:" + sub}
	}
	conn.adminSend = func(ctx context.Context, chatID, text string) error {
		adminMu.Lock()
		adminReplies = append(adminReplies, chatID+":"+text)
		adminMu.Unlock()
		return nil
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handler := newRecordingHandler()
	runDone := make(chan error, 1)
	go func() {
		runDone <- conn.Run(runCtx, handler)
	}()

	// Wait for 1 single message and 1 batch message.
	deadline := time.After(5 * time.Second)
	for {
		handler.mu.Lock()
		done := len(handler.singles) >= 1 && len(handler.batches) >= 1
		handler.mu.Unlock()
		if done {
			break
		}
		select {
		case <-handler.onEvent:
		case <-deadline:
			t.Fatalf("timed out waiting for receive events")
		}
	}
	// Give status("idle") and admin reply a moment to settle before cancel.
	time.Sleep(150 * time.Millisecond)
	cancel()

	select {
	case err := <-runDone:
		if err != context.Canceled {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Run did not exit on cancel")
	}

	handler.mu.Lock()
	defer handler.mu.Unlock()
	if len(handler.singles) != 1 {
		t.Fatalf("expected 1 single message (admin intercepted), got %d", len(handler.singles))
	}
	m := handler.singles[0]
	if m.Channel != "cli:mock_cli" || m.ChatID != "main" || m.Text != "hello from cli" || len(m.Attachments) != 1 || m.Attachments[0] != "/tmp/a.png" {
		t.Fatalf("unexpected incoming message: %+v", m)
	}
	if len(handler.batches) != 1 || len(handler.batches[0]) != 2 {
		t.Fatalf("unexpected batch: %+v", handler.batches)
	}

	adminMu.Lock()
	if len(adminReplies) != 1 || adminReplies[0] != "main:admin:status" {
		t.Fatalf("unexpected admin replies: %+v", adminReplies)
	}
	adminMu.Unlock()

	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	logStr := string(logBytes)
	for _, want := range []string{
		"send-message args=--chat main --format markdown --request-id req-42 body=Hello **Chef**! env_ver=1",
		"send-message args=--chat main --format markdown --thread t-9 --request-id req-42 body=Threaded reply",
		"send-file args=--chat main --path /tmp/pic.png --media-type photo --caption Look! --request-id req-42",
		"status args=--chat main --state thinking",
		"status args=--chat main --state idle",
		"activity args=--chat main --turn req-42 body={\"kind\":\"tool_result\",\"turn_id\":\"req-42\"}",
	} {
		if !strings.Contains(logStr, want) {
			t.Errorf("expected invocation log to contain %q, got:\n%s", want, logStr)
		}
	}
}

func TestParseSendOutcomeErrors(t *testing.T) {
	badJSON, _ := json.Marshal(SendResponse{OK: false, Error: "disk full"})
	if err := parseSendOutcome("send-message", badJSON, nil, nil); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("expected disk full error, got %v", err)
	}
	if err := parseSendOutcome("send-message", []byte("not json"), nil, nil); err == nil {
		t.Fatalf("expected invalid JSON error")
	}
}

func TestSendActivitySkippedWhenCapabilityMissing(t *testing.T) {
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "invocations.log")
	script := filepath.Join(tmp, "no-activity-cli.sh")
	body := `#!/bin/sh
set -eu
SUB="$1"
case "$SUB" in
  info) echo '{"protocol_version":1,"name":"legacy_cli","capabilities":{"typing":true}}' ;;
  activity) printf 'activity called\n' >> "` + logFile + `"; echo '{"ok":true}' ;;
  *) echo '{"ok":false,"error":"unexpected subcommand"}'; exit 2 ;;
esac
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	conn, err := NewConnector(Config{Command: []string{script}, Name: "legacy_cli"})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if _, err := conn.Info(context.Background()); err != nil {
		t.Fatalf("Info: %v", err)
	}
	if err := conn.SendActivity(context.Background(), "main", json.RawMessage(`{"kind":"tool_call"}`)); err != nil {
		t.Fatalf("expected no-op SendActivity, got %v", err)
	}
	if _, statErr := os.Stat(logFile); statErr == nil {
		raw, _ := os.ReadFile(logFile)
		t.Fatalf("expected activity subcommand NOT to be invoked, log: %s", raw)
	}
}
