package gateway

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"goated/internal/agent"
	"goated/internal/msglog"
)

// activityRuntime emits progress events from inside SendUserPrompt, mimicking a
// runtime that publishes live activity while a turn runs.
type activityRuntime struct {
	stubRuntime
	mu         sync.Mutex
	sinks      map[uint64]agent.ActivitySink
	nextHandle uint64
	events     []json.RawMessage
}

func newActivityRuntime() *activityRuntime {
	return &activityRuntime{sinks: map[uint64]agent.ActivitySink{}}
}

func (r *activityRuntime) SetActivitySink(sink agent.ActivitySink) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextHandle++
	r.sinks[r.nextHandle] = sink
	return r.nextHandle
}

func (r *activityRuntime) ClearActivitySink(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sinks, id)
}

func (r *activityRuntime) sinkCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sinks)
}

func (r *activityRuntime) WaitForAwaitingInput(context.Context, time.Duration) (agent.SessionState, error) {
	return agent.SessionState{Kind: agent.SessionStateAwaitingInput}, nil
}

func (r *activityRuntime) SendUserPrompt(_ context.Context, _ string, chatID string, _ string, _ *agent.MessageAttachments, _ string, _ string, _ *agent.MessageContext) error {
	r.mu.Lock()
	sinks := make([]agent.ActivitySink, 0, len(r.sinks))
	for _, s := range r.sinks {
		sinks = append(sinks, s)
	}
	r.events = append(r.events, json.RawMessage(`{"kind":"turn_start","turn_id":"req-act","summary":"Turn started"}`))
	r.events = append(r.events, json.RawMessage(`{"kind":"tool_result","turn_id":"req-act","summary":"exit 0 in 12ms"}`))
	r.mu.Unlock()

	for _, s := range sinks {
		s(chatID, json.RawMessage(`{"kind":"turn_start","turn_id":"req-act","summary":"Turn started"}`))
		s(chatID, json.RawMessage(`{"kind":"tool_result","turn_id":"req-act","summary":"exit 0 in 12ms"}`))
	}
	return nil
}

// activityResponder records activity events pushed to it.
type activityResponder struct {
	mu       sync.Mutex
	messages []string
	activity []json.RawMessage
	chats    []string
}

func (a *activityResponder) SendMessage(_ context.Context, _ string, text string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.messages = append(a.messages, text)
	return nil
}

func (a *activityResponder) SendActivity(_ context.Context, chatID string, event json.RawMessage) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.activity = append(a.activity, event)
	a.chats = append(a.chats, chatID)
	return nil
}

func TestPublishActivityForwardsRuntimeEventsAndUninstallsSink(t *testing.T) {
	rt := newActivityRuntime()
	svc := &Service{Session: rt}
	responder := &activityResponder{}

	ctx := msglog.WithRequestID(context.Background(), "req-act")
	if err := svc.HandleMessage(ctx, IncomingMessage{ChatID: "warriors-stuff", Text: "do the thing"}, responder); err != nil {
		t.Fatalf("HandleMessage: %v", err)
	}

	responder.mu.Lock()
	defer responder.mu.Unlock()
	if len(responder.activity) != 2 {
		t.Fatalf("expected 2 activity events, got %d (%v)", len(responder.activity), responder.activity)
	}
	for i, raw := range responder.activity {
		var probe struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("event %d invalid JSON: %v", i, err)
		}
		if responder.chats[i] != "warriors-stuff" {
			t.Errorf("event %d: expected chat warriors-stuff, got %q", i, responder.chats[i])
		}
	}
	if rt.sinkCount() != 0 {
		t.Fatalf("expected sink to be cleared after the turn, got %d", rt.sinkCount())
	}
}

func TestPublishActivitySkipsRuntimeWithoutSupport(t *testing.T) {
	svc := &Service{Session: stubRuntime{}}
	stop := svc.publishActivity(context.Background(), "main", &activityResponder{})
	stop() // must not panic
}

func TestPublishActivitySkipsResponderWithoutSupport(t *testing.T) {
	rt := newActivityRuntime()
	svc := &Service{Session: rt}
	stop := svc.publishActivity(context.Background(), "main", plainResponder{})
	stop()
	if rt.sinkCount() != 0 {
		t.Fatalf("expected no sink installed for a non-activity responder")
	}
}

type plainResponder struct{}

func (plainResponder) SendMessage(context.Context, string, string) error { return nil }

// failingActivityResponder surfaces transport errors, which must be swallowed.
type failingActivityResponder struct{ plainResponder }

func (failingActivityResponder) SendActivity(context.Context, string, json.RawMessage) error {
	return context.DeadlineExceeded
}

func TestPublishActivitySwallowsResponderErrors(t *testing.T) {
	rt := newActivityRuntime()
	svc := &Service{Session: rt}
	stop := svc.publishActivity(context.Background(), "main", failingActivityResponder{})
	// Exercise the sink directly; an error must not propagate or panic.
	rt.mu.Lock()
	for _, sink := range rt.sinks {
		sink("main", json.RawMessage(`{"kind":"tool_call","summary":"running"}`))
	}
	rt.mu.Unlock()
	stop()
	if rt.sinkCount() != 0 {
		t.Fatalf("expected sink cleared")
	}
}
