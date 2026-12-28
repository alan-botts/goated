package agy

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"goated/internal/agent"
)

func newSessionRuntimeForTest(t *testing.T, model, effort string) *SessionRuntime {
	t.Helper()
	root := t.TempDir()
	r := NewSessionRuntime(filepath.Join(root, "workspace"), filepath.Join(root, "logs"), model, effort)
	if err := os.MkdirAll(r.sessionDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestBaseArgs(t *testing.T) {
	r := newSessionRuntimeForTest(t, "", "")
	want := []string{
		"--output-format", "json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
	}
	if got := r.baseArgs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("baseArgs() = %#v, want %#v", got, want)
	}

	rPinned := newSessionRuntimeForTest(t, "gemini-pro", "high")
	wantPinned := []string{
		"--output-format", "json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
		"--model", "gemini-pro",
		"--effort", "high",
	}
	if got := rPinned.baseArgs(); !reflect.DeepEqual(got, wantPinned) {
		t.Fatalf("baseArgs(pinned) = %#v, want %#v", got, wantPinned)
	}
}

func TestParseRunEnvelope(t *testing.T) {
	raw := `{"conversation_id":"29be4e61-381d-4cb6-81e8-e52933f24cb8","status":"SUCCESS","response":"ready\n"}`
	env := parseRunEnvelope(raw)
	if env.ConversationID != "29be4e61-381d-4cb6-81e8-e52933f24cb8" {
		t.Fatalf("ConversationID = %q", env.ConversationID)
	}
	if env.Status != "SUCCESS" {
		t.Fatalf("Status = %q, want SUCCESS", env.Status)
	}

	// Leading diagnostic lines before JSON envelope.
	noisy := "warning: something\n" + raw + "\n"
	env2 := parseRunEnvelope(noisy)
	if env2.ConversationID != "29be4e61-381d-4cb6-81e8-e52933f24cb8" {
		t.Fatalf("noisy ConversationID = %q", env2.ConversationID)
	}
}

func TestRecordRunCompletionSavesConversationID(t *testing.T) {
	r := newSessionRuntimeForTest(t, "", "")
	r.recordRunCompletion(`{"conversation_id":"conv-123","status":"SUCCESS","response":"ok"}`, "", nil)

	if got := r.readConversationID(); got != "conv-123" {
		t.Fatalf("conversation ID = %q, want conv-123", got)
	}
}

func TestRecordRunCompletionClearsInvalidConversationAndMarksRetryable(t *testing.T) {
	r := newSessionRuntimeForTest(t, "", "")
	if err := r.writeConversationID("stale-conv"); err != nil {
		t.Fatal(err)
	}

	r.recordRunCompletion(
		`{"conversation_id":"","status":"ERROR","error":"conversation not found: stale-conv"}`,
		"",
		errors.New("exit status 1"),
	)

	if got := r.readConversationID(); got != "" {
		t.Fatalf("conversation ID = %q, want cleared", got)
	}
	if got := r.DetectRetryableError(nil); got != "conversation not found" {
		t.Fatalf("DetectRetryableError() = %q, want conversation not found", got)
	}
}

func TestGetSessionStateDetectsAuthError(t *testing.T) {
	r := newSessionRuntimeForTest(t, "", "")
	r.recordRunCompletion("", "authentication required: run agy interactively first", errors.New("exit status 1"))

	state, err := r.GetSessionState(nil)
	if err != nil {
		t.Fatal(err)
	}
	if state.Kind != agent.SessionStateBlockedIntervene {
		t.Fatalf("state.Kind = %q, want %q", state.Kind, agent.SessionStateBlockedIntervene)
	}
}

func TestResetConversationClearsID(t *testing.T) {
	r := newSessionRuntimeForTest(t, "", "")
	if err := r.writeConversationID("conv-abc"); err != nil {
		t.Fatal(err)
	}
	res, err := r.ResetConversation(nil, "12345")
	if err != nil {
		t.Fatal(err)
	}
	if res.Scope != agent.ResetScopeHard {
		t.Fatalf("Scope = %q, want hard", res.Scope)
	}
	if got := r.readConversationID(); got != "" {
		t.Fatalf("conversation ID = %q, want empty", got)
	}
}
