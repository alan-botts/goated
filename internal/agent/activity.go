package agent

import "encoding/json"

// ActivitySink receives one live progress event from a runtime while a turn is
// running. `event` is the runtime's raw JSON object (the schema is owned by the
// runtime — for goated-fw it is internal/progress.Event) so the daemon can relay
// new fields without a protocol change.
//
// Implementations must be cheap and must not panic: the runtime calls them from
// its progress-tail goroutine while the agent is working.
type ActivitySink func(chatID string, event json.RawMessage)

// ActivitySource is implemented by session runtimes that publish live progress
// events during a turn (currently the Fireworks bash-only runtime, which tails
// the NDJSON progress stream written by goated-fw).
//
// SetActivitySink installs a sink and returns an opaque handle; ClearActivitySink
// removes that exact sink. Handles keep overlapping turns (e.g. a cron subagent
// racing an interactive reply) from stealing each other's stream.
type ActivitySource interface {
	SetActivitySink(sink ActivitySink) uint64
	ClearActivitySink(id uint64)
}
