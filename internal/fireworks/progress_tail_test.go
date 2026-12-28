package fireworks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"goated/internal/agent"
	"goated/internal/msglog"
)

func TestTailProgressFileForwardsEventsAndStampsChatID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "progress.ndjson")

	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	var mu sync.Mutex
	var got []json.RawMessage
	twoSeen := make(chan struct{})
	threeSeen := make(chan struct{})
	sink := func(chatID string, event json.RawMessage) {
		mu.Lock()
		got = append(got, event)
		n := len(got)
		mu.Unlock()
		switch n {
		case 2:
			close(twoSeen)
		case 3:
			close(threeSeen)
		}
	}

	stop := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		tailProgressFile(path, "warriors-stuff", sink, stop, msglog.NewRedactor(filepath.Join(dir, "nope")))
		close(finished)
	}()

	// Lines written after the tailer starts must be forwarded live.
	_, _ = f.WriteString(`{"seq":1,"kind":"turn_start","turn_id":"req-1","summary":"Turn started"}` + "\n")
	_, _ = f.WriteString(`{"seq":2,"kind":"tool_call","turn_id":"req-1","command":"go test ./..."}` + "\n")
	// An incomplete line must not be forwarded until its newline arrives.
	_, _ = f.WriteString(`{"seq":3,"kind":"tool_result","turn_id":"req-1","summary":"exit 0"}`)
	f.Sync()

	select {
	case <-twoSeen:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for 2 complete-line events")
	}
	// The unterminated third line must still be pending at this point.
	mu.Lock()
	pendingCount := len(got)
	mu.Unlock()
	if pendingCount != 2 {
		t.Fatalf("expected unterminated line to be withheld, got %d events", pendingCount)
	}

	_, _ = f.WriteString("\n")
	f.Sync()
	select {
	case <-threeSeen:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for the third event after its newline arrived")
	}

	close(stop)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatalf("tailer did not stop")
	}
	_ = f.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("expected 3 events, got %d", len(got))
	}
	for i, raw := range got {
		var probe struct {
			ChatID string `json:"chat_id"`
			Kind   string `json:"kind"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("event %d invalid JSON: %v", i, err)
		}
		if probe.ChatID != "warriors-stuff" {
			t.Errorf("event %d: expected stamped chat_id, got %q", i, probe.ChatID)
		}
	}
}

func TestTailProgressFileSkipsInvalidJSONAndIsSafeWithNilSink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "progress.ndjson")
	if err := os.WriteFile(path, []byte("not json\n{\"kind\":\"turn_end\"}\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	var mu sync.Mutex
	var got []json.RawMessage
	stop := make(chan struct{})
	sink := func(_ string, event json.RawMessage) {
		mu.Lock()
		got = append(got, event)
		mu.Unlock()
	}
	finished := make(chan struct{})
	go func() {
		tailProgressFile(path, "main", sink, stop, nil)
		close(finished)
	}()
	time.Sleep(250 * time.Millisecond)
	close(stop)
	<-finished

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("expected invalid line to be skipped and 1 event forwarded, got %d: %v", len(got), got)
	}

	// A nil sink must be a no-op, not a panic.
	tailProgressFile(path, "main", nil, make(chan struct{}), nil)
}

func TestSessionRuntimeActivitySinkRegistry(t *testing.T) {
	r := NewSessionRuntime("/tmp/ws", "", "goated-fw", "")
	if r.firstActivitySink() != nil {
		t.Fatalf("expected no sink initially")
	}
	first := r.SetActivitySink(func(string, json.RawMessage) {})
	second := r.SetActivitySink(func(string, json.RawMessage) {})
	if first == second || second == 0 {
		t.Fatalf("expected distinct handles, got %d and %d", first, second)
	}
	if r.firstActivitySink() == nil {
		t.Fatalf("expected latest sink to be active")
	}
	r.ClearActivitySink(second)
	if r.firstActivitySink() == nil {
		t.Fatalf("expected first sink to remain after clearing second")
	}
	r.ClearActivitySink(first)
	if r.firstActivitySink() != nil {
		t.Fatalf("expected no sink after clearing all")
	}
}

var _ agent.ActivitySource = (*SessionRuntime)(nil)
