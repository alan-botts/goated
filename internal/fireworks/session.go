package fireworks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"goated/internal/agent"
	"goated/internal/msglog"
)

const postSendWaitTimeout = 6 * time.Minute

const fwDeliveryPreamble = `CRITICAL DELIVERY CONTRACT — READ BEFORE RESPONDING

You are running inside Goated on your self-contained Fireworks bash-only runtime
(goated-fw). Your stdout text is NOT shown directly to the user; user-facing
replies MUST be sent by piping UTF-8 Markdown into the shell command in the
envelope's ` + "`respond_with`" + ` field via your ` + "`bash`" + ` tool.

Required workflow for every user message:
1. Parse the envelope below (note ` + "`chat_id`" + `, ` + "`respond_with`" + `, ` + "`formatting`" + `, and any ` + "`attachments`" + `).
2. On a fresh session, read ` + "`GOATED.md`" + `, ` + "`self/AGENTS.md`" + `, ` + "`GOATED_FW_README.md`" + `, and ` + "`CLI_MESSAGE_FORMATTING.md`" + ` if you have not already read them.
3. Deliver your reply via ` + "`respond_with`" + `, for example:

       ./goat send_user_message --chat <CHAT_ID> <<'EOF'
       Your markdown reply here.
       EOF

4. After the send command exits 0, stop with a short confirmation.

ENVELOPE:
`

type fwRunResult struct {
	SessionID string `json:"session_id"`
	Role      string `json:"role"`
	Model     string `json:"model"`
	Response  string `json:"response"`
	Status    string `json:"status"`
}

// SessionRuntime implements agent.SessionRuntime using `goated-fw`.
type SessionRuntime struct {
	workspaceDir string
	logDir       string
	binary       string
	configPath   string
	redactor     *msglog.Redactor

	mu         sync.Mutex
	proc       *exec.Cmd
	procErr    error
	lastStderr string
	done       chan struct{}

	// Activity published while a turn runs (see internal/agent.ActivitySource).
	activityMu    sync.Mutex
	activitySinks map[uint64]agent.ActivitySink
	activitySeq   uint64
	activityStop  chan struct{}
}

func NewSessionRuntime(workspaceDir, logDir, binary, configPath string) *SessionRuntime {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = "goated-fw"
	}
	credsDir := filepath.Join(workspaceDir, "creds")
	return &SessionRuntime{
		workspaceDir: workspaceDir,
		logDir:       logDir,
		binary:       bin,
		configPath:   strings.TrimSpace(configPath),
		redactor:     msglog.NewRedactor(credsDir),
	}
}

func (r *SessionRuntime) Descriptor() agent.RuntimeDescriptor {
	return agent.RuntimeDescriptor{
		Provider:    agent.RuntimeFireworks,
		DisplayName: "Fireworks Bash-Only Runtime (goated-fw)",
		SessionName: "",
		Capabilities: agent.Capabilities{
			SupportsInteractiveSession: false,
			SupportsContextEstimate:    true,
			SupportsCompaction:         false,
			SupportsReset:              true,
		},
	}
}

func (r *SessionRuntime) sessionDir() string {
	return filepath.Join(r.logDir, "fireworks_session")
}

func (r *SessionRuntime) runsDir() string {
	return filepath.Join(r.sessionDir(), "runs")
}

func (r *SessionRuntime) sessionIDPath() string {
	return filepath.Join(r.sessionDir(), "session_id")
}

func (r *SessionRuntime) readOrInitSessionID() string {
	if data, err := os.ReadFile(r.sessionIDPath()); err == nil {
		if sid := strings.TrimSpace(string(data)); sid != "" {
			return sid
		}
	}
	sid := fmt.Sprintf("alan-%d", time.Now().UTC().Unix())
	_ = os.MkdirAll(r.sessionDir(), 0o755)
	_ = os.WriteFile(r.sessionIDPath(), []byte(sid+"\n"), 0o644)
	return sid
}

func (r *SessionRuntime) baseArgs() []string {
	var args []string
	if r.configPath != "" {
		args = append(args, "--config", r.configPath)
	}
	return args
}

func (r *SessionRuntime) EnsureSession(ctx context.Context) error {
	for _, dir := range []string{r.sessionDir(), r.runsDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	_ = r.readOrInitSessionID()
	return nil
}

func (r *SessionRuntime) SendUserPrompt(ctx context.Context, channel, chatID, userPrompt string, attachments *agent.MessageAttachments, messageID, threadID string, msgCtx *agent.MessageContext) error {
	envelope := agent.BuildPromptEnvelope(channel, chatID, userPrompt, attachments, messageID, threadID, msgCtx)
	return r.sendEnvelope(ctx, chatID, "chat", fwDeliveryPreamble+envelope)
}

func (r *SessionRuntime) SendBatchPrompt(ctx context.Context, channel, chatID string, messages []agent.PromptMessage) error {
	envelope := agent.BuildBatchEnvelope(channel, chatID, messages)
	return r.sendEnvelope(ctx, chatID, "chat", fwDeliveryPreamble+envelope)
}

func (r *SessionRuntime) SendSystemNotice(ctx context.Context, channel, chatID, source, message string, metadata map[string]string) error {
	envelope := agent.BuildSystemNoticeEnvelope(channel, chatID, source, message, metadata)
	if strings.TrimSpace(source) == "" {
		source = "system_notice"
	}
	return r.sendEnvelope(ctx, chatID, source, envelope)
}

func (r *SessionRuntime) sendEnvelope(ctx context.Context, chatID, source, prompt string) error {
	if err := r.EnsureSession(ctx); err != nil {
		return err
	}

	sid := r.readOrInitSessionID()
	reqID := msglog.RequestIDFromContext(ctx)
	args := append(r.baseArgs(),
		"run",
		"--role", "chat",
		"--session", sid,
		"--chat", strings.TrimSpace(chatID),
		"--source", strings.TrimSpace(source),
		"--workdir", r.workspaceDir,
		"--output-format", "json",
	)
	if reqID != "" {
		args = append(args, "--request-id", reqID)
	}
	progressPath := ""
	if sink := r.firstActivitySink(); sink != nil {
		progressPath = filepath.Join(r.runsDir(), fmt.Sprintf("progress-%d.ndjson", time.Now().UnixNano()))
		args = append(args, "--progress-file", progressPath)
	}

	cmd := exec.CommandContext(ctx, r.binary, args...)
	cmd.Dir = r.workspaceDir
	cmd.Stdin = strings.NewReader(prompt)
	if reqID := msglog.RequestIDFromContext(ctx); reqID != "" {
		cmd.Env = append(filterEnv(os.Environ(), "GOAT_REQUEST_ID"), "GOAT_REQUEST_ID="+reqID)
	}

	runFile := filepath.Join(r.runsDir(), fmt.Sprintf("%d.json", time.Now().UnixNano()))
	outFile, err := os.Create(runFile)
	if err != nil {
		return fmt.Errorf("create run log: %w", err)
	}

	var stdoutBuf, stderrBuf strings.Builder
	cmd.Stdout = &safeTee{file: outFile, buf: &stdoutBuf, redactor: r.redactor}
	cmd.Stderr = &safeTee{file: outFile, buf: &stderrBuf, redactor: r.redactor}

	r.mu.Lock()
	for r.proc != nil {
		done := r.done
		r.mu.Unlock()

		fmt.Fprintf(os.Stderr, "[%s] queued: waiting for in-flight goated-fw process to finish\n",
			time.Now().Format(time.RFC3339))

		select {
		case <-done:
		case <-time.After(postSendWaitTimeout):
			outFile.Close()
			return fmt.Errorf("timed out waiting for previous goated-fw process to finish")
		case <-ctx.Done():
			outFile.Close()
			return ctx.Err()
		}

		r.mu.Lock()
	}

	if err := cmd.Start(); err != nil {
		r.mu.Unlock()
		outFile.Close()
		return fmt.Errorf("start goated-fw: %w", err)
	}

	r.proc = cmd
	r.procErr = nil
	r.lastStderr = ""
	r.done = make(chan struct{})
	done := r.done
	activityStop := make(chan struct{})
	r.activityStop = activityStop
	r.mu.Unlock()

	if progressPath != "" {
		if sink := r.firstActivitySink(); sink != nil {
			go tailProgressFile(progressPath, strings.TrimSpace(chatID), sink, activityStop, r.redactor)
		}
	}

	go func() {
		runErr := cmd.Wait()
		close(activityStop)
		outFile.Close()
		r.mu.Lock()
		r.proc = nil
		r.procErr = runErr
		r.lastStderr = strings.TrimSpace(stderrBuf.String())
		r.mu.Unlock()
		close(done)
	}()

	return nil
}

// SetActivitySink installs a live progress sink and returns its handle.
func (r *SessionRuntime) SetActivitySink(sink agent.ActivitySink) uint64 {
	r.activityMu.Lock()
	defer r.activityMu.Unlock()
	if r.activitySinks == nil {
		r.activitySinks = make(map[uint64]agent.ActivitySink)
	}
	r.activitySeq++
	id := r.activitySeq
	r.activitySinks[id] = sink
	return id
}

// ClearActivitySink removes one previously installed sink.
func (r *SessionRuntime) ClearActivitySink(id uint64) {
	r.activityMu.Lock()
	defer r.activityMu.Unlock()
	delete(r.activitySinks, id)
}

// firstActivitySink returns the most recently installed sink, or nil.
func (r *SessionRuntime) firstActivitySink() agent.ActivitySink {
	r.activityMu.Lock()
	defer r.activityMu.Unlock()
	if len(r.activitySinks) == 0 {
		return nil
	}
	var bestID uint64
	for id := range r.activitySinks {
		if id > bestID {
			bestID = id
		}
	}
	return r.activitySinks[bestID]
}

func (r *SessionRuntime) WaitForAwaitingInput(ctx context.Context, timeout time.Duration) (agent.SessionState, error) {
	r.mu.Lock()
	done := r.done
	proc := r.proc
	r.mu.Unlock()

	if proc == nil || done == nil {
		return agent.SessionState{Kind: agent.SessionStateAwaitingInput, Summary: "idle"}, nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
		r.mu.Lock()
		lastErr := r.procErr
		r.mu.Unlock()
		if lastErr != nil {
			return agent.SessionState{
				Kind:    agent.SessionStateAwaitingInput,
				Summary: fmt.Sprintf("process exited with error: %v", lastErr),
			}, nil
		}
		return agent.SessionState{Kind: agent.SessionStateAwaitingInput, Summary: "completed"}, nil
	case <-timer.C:
		return agent.SessionState{Kind: agent.SessionStateGenerating, Summary: "timed out waiting for goated-fw"}, fmt.Errorf("timed out waiting for goated-fw")
	case <-ctx.Done():
		return agent.SessionState{}, ctx.Err()
	}
}

func (r *SessionRuntime) StopSession(ctx context.Context) error {
	r.mu.Lock()
	proc := r.proc
	r.mu.Unlock()
	if proc != nil && proc.Process != nil {
		_ = proc.Process.Kill()
	}
	return nil
}

func (r *SessionRuntime) RestartSession(ctx context.Context) error {
	_ = r.StopSession(ctx)
	return r.EnsureSession(ctx)
}

func (r *SessionRuntime) ResetConversation(ctx context.Context, chatID string) (agent.ResetResult, error) {
	oldID := r.readOrInitSessionID()
	args := append(r.baseArgs(), "session", "reset", oldID)
	_ = exec.CommandContext(ctx, r.binary, args...).Run()

	newID := fmt.Sprintf("alan-%d", time.Now().UTC().Unix())
	_ = os.MkdirAll(r.sessionDir(), 0o755)
	if err := os.WriteFile(r.sessionIDPath(), []byte(newID+"\n"), 0o644); err != nil {
		return agent.ResetResult{Scope: agent.ResetScopeUnavailable}, err
	}
	return agent.ResetResult{
		Scope:   agent.ResetScopeHard,
		Summary: fmt.Sprintf("Cleared Fireworks session (%s → %s). Next message starts fresh.", oldID, newID),
	}, nil
}

func (r *SessionRuntime) SendControlCommand(ctx context.Context, text string) error {
	return nil
}

func (r *SessionRuntime) GetContextEstimate(ctx context.Context, chatID string) (agent.ContextEstimate, error) {
	sid := r.readOrInitSessionID()
	args := append(r.baseArgs(), "session", "stats", sid)
	out, err := exec.CommandContext(ctx, r.binary, args...).Output()
	if err != nil {
		return agent.ContextEstimate{State: agent.ContextEstimateUnknown}, err
	}
	var stats struct {
		PercentUsed int `json:"percent_used"`
	}
	if err := json.Unmarshal(out, &stats); err != nil {
		return agent.ContextEstimate{State: agent.ContextEstimateUnknown}, err
	}
	return agent.ContextEstimate{
		State:       agent.ContextEstimateKnown,
		PercentUsed: stats.PercentUsed,
		RawSummary:  strings.TrimSpace(string(out)),
	}, nil
}

func (r *SessionRuntime) GetSessionState(ctx context.Context) (agent.SessionState, error) {
	r.mu.Lock()
	busy := r.proc != nil
	r.mu.Unlock()
	if busy {
		return agent.SessionState{Kind: agent.SessionStateGenerating, Summary: "running goated-fw"}, nil
	}
	return agent.SessionState{Kind: agent.SessionStateAwaitingInput, Summary: "idle"}, nil
}

func (r *SessionRuntime) GetHealth(ctx context.Context) (agent.HealthStatus, error) {
	args := append(r.baseArgs(), "doctor")
	out, err := exec.CommandContext(ctx, r.binary, args...).CombinedOutput()
	if err != nil {
		return agent.HealthStatus{
			OK:          false,
			Recoverable: true,
			Summary:     fmt.Sprintf("goated-fw doctor failed: %v (%s)", err, strings.TrimSpace(string(out))),
		}, nil
	}
	return agent.HealthStatus{OK: true, Recoverable: true, Summary: "goated-fw healthy"}, nil
}

func (r *SessionRuntime) DetectRetryableError(ctx context.Context) string {
	r.mu.Lock()
	errText := r.lastStderr
	r.mu.Unlock()
	lower := strings.ToLower(errText)
	if strings.Contains(lower, "http 429") || strings.Contains(lower, "http 502") || strings.Contains(lower, "http 503") || strings.Contains(lower, "timeout") {
		return errText
	}
	return ""
}

func (r *SessionRuntime) Version(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, r.binary, "version").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func filterEnv(env []string, dropKey string) []string {
	prefix := dropKey + "="
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}

type safeTee struct {
	mu       sync.Mutex
	file     *os.File
	buf      *strings.Builder
	redactor *msglog.Redactor
}

func (w *safeTee) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := string(p)
	if w.redactor != nil {
		s = w.redactor.Redact(s)
	}
	w.buf.WriteString(s)
	if w.file != nil {
		_, _ = w.file.WriteString(s)
	}
	return len(p), nil
}
