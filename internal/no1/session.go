package no1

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

// no1DeliveryPreamble is prepended to user/batch envelopes sent to the Number One
// (`no1`) runtime. no1's own stdout is not shown to the user; replies must be
// delivered with the command in the envelope's `respond_with`.
const no1DeliveryPreamble = `CRITICAL DELIVERY CONTRACT — READ BEFORE RESPONDING

You are running inside Goated on the Number One (no1) runtime. Your stdout text is
NOT shown directly to the user; user-facing replies MUST be sent by piping UTF-8
Markdown into the shell command in the envelope's ` + "`respond_with`" + ` field via your
` + "`bash`" + ` tool.

Required workflow for every user message:
1. Parse the envelope below (note chat_id, respond_with, formatting, and any attachments).
2. On a fresh session, read GOATED.md, self/AGENTS.md, and CLI_MESSAGE_FORMATTING.md in
   the Goated workspace if you have not already read them.
3. Deliver your reply via the shell command in respond_with. For example:

       ./goat send_user_message --chat <CHAT_ID> <<'EOF'
       Your markdown reply here.
       EOF

4. After the send command exits 0, stop with a short confirmation.

ENVELOPE:
`

// SessionRuntime implements agent.SessionRuntime using the `no1` CLI's stdio
// chat mode. Each turn spawns `no1 chat --format text`, which reads one NDJSON
// request on stdin and writes the assistant's text to stdout. Conversation
// history is persisted by no1 itself per thread (projects/<slug>/.state/sessions),
// so no external session ID needs to be tracked here.
type SessionRuntime struct {
	workspaceDir string
	logDir       string
	binary       string
	configPath   string
	threadID     string
	redactor     *msglog.Redactor

	mu         sync.Mutex
	proc       *exec.Cmd
	procErr    error
	lastStderr string
	done       chan struct{}
}

func NewSessionRuntime(workspaceDir, logDir, binary, configPath, threadID string) *SessionRuntime {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = "no1"
	}
	thread := strings.TrimSpace(threadID)
	if thread == "" {
		thread = "main"
	}
	credsDir := filepath.Join(workspaceDir, "creds")
	return &SessionRuntime{
		workspaceDir: workspaceDir,
		logDir:       logDir,
		binary:       bin,
		configPath:   strings.TrimSpace(configPath),
		threadID:     thread,
		redactor:     msglog.NewRedactor(credsDir),
	}
}

func (r *SessionRuntime) Descriptor() agent.RuntimeDescriptor {
	return agent.RuntimeDescriptor{
		Provider:    agent.RuntimeNo1,
		DisplayName: "Number One (no1) native Go runtime",
		SessionName: "",
		Capabilities: agent.Capabilities{
			SupportsInteractiveSession: false,
			SupportsContextEstimate:    false,
			SupportsCompaction:         false,
			SupportsReset:              true,
		},
	}
}

func (r *SessionRuntime) sessionDir() string {
	return filepath.Join(r.logDir, "no1_session")
}

func (r *SessionRuntime) runsDir() string {
	return filepath.Join(r.sessionDir(), "runs")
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
	return nil
}

func (r *SessionRuntime) SendUserPrompt(ctx context.Context, channel, chatID, userPrompt string, attachments *agent.MessageAttachments, messageID, threadID string, msgCtx *agent.MessageContext) error {
	envelope := agent.BuildPromptEnvelope(channel, chatID, userPrompt, attachments, messageID, threadID, msgCtx)
	return r.sendEnvelope(ctx, chatID, "chat", no1DeliveryPreamble+envelope)
}

func (r *SessionRuntime) SendBatchPrompt(ctx context.Context, channel, chatID string, messages []agent.PromptMessage) error {
	envelope := agent.BuildBatchEnvelope(channel, chatID, messages)
	return r.sendEnvelope(ctx, chatID, "chat", no1DeliveryPreamble+envelope)
}

func (r *SessionRuntime) SendSystemNotice(ctx context.Context, channel, chatID, source, message string, metadata map[string]string) error {
	envelope := agent.BuildSystemNoticeEnvelope(channel, chatID, source, message, metadata)
	if strings.TrimSpace(source) == "" {
		source = "system_notice"
	}
	return r.sendEnvelope(ctx, chatID, source, envelope)
}

// sendEnvelope runs one no1 turn, serialized against any in-flight turn.
func (r *SessionRuntime) sendEnvelope(ctx context.Context, chatID, source, prompt string) error {
	if err := r.EnsureSession(ctx); err != nil {
		return err
	}

	args := append(r.baseArgs(), "chat", "--thread", r.threadID, "--format", "text")
	cmd := exec.CommandContext(ctx, r.binary, args...)
	cmd.Dir = r.workspaceDir

	// One NDJSON request on stdin (no1's stream-json/text stdio protocol).
	reqLine, err := json.Marshal(map[string]any{
		"type":    "turn",
		"content": prompt,
	})
	if err != nil {
		return fmt.Errorf("encode no1 request: %w", err)
	}
	cmd.Stdin = strings.NewReader(string(reqLine) + "\n")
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

		fmt.Fprintf(os.Stderr, "[%s] queued: waiting for in-flight no1 turn to finish\n",
			time.Now().Format(time.RFC3339))

		select {
		case <-done:
		case <-time.After(postSendWaitTimeout):
			outFile.Close()
			return fmt.Errorf("timed out waiting for previous no1 turn to finish")
		case <-ctx.Done():
			outFile.Close()
			return ctx.Err()
		}

		r.mu.Lock()
	}

	if err := cmd.Start(); err != nil {
		r.mu.Unlock()
		outFile.Close()
		return fmt.Errorf("start no1: %w", err)
	}

	r.proc = cmd
	r.procErr = nil
	r.lastStderr = ""
	r.done = make(chan struct{})
	done := r.done
	r.mu.Unlock()

	go func() {
		runErr := cmd.Wait()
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
				Summary: fmt.Sprintf("no1 exited with error: %v", lastErr),
			}, nil
		}
		return agent.SessionState{Kind: agent.SessionStateAwaitingInput, Summary: "completed"}, nil
	case <-timer.C:
		return agent.SessionState{Kind: agent.SessionStateGenerating, Summary: "timed out waiting for no1"}, fmt.Errorf("timed out waiting for no1")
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

// ResetConversation archives the no1 thread transcript so the next turn starts fresh.
// no1 has no `reset` subcommand, so the JSONL transcript file is moved aside; no1
// recreates it on the next turn.
func (r *SessionRuntime) ResetConversation(ctx context.Context, chatID string) (agent.ResetResult, error) {
	transcript, err := r.transcriptPath(ctx)
	if err != nil || transcript == "" {
		return agent.ResetResult{Scope: agent.ResetScopeUnavailable}, fmt.Errorf("locate no1 transcript: %v", err)
	}
	if _, statErr := os.Stat(transcript); os.IsNotExist(statErr) {
		return agent.ResetResult{
			Scope:   agent.ResetScopeHard,
			Summary: "No no1 transcript to clear; next message starts fresh.",
		}, nil
	}
	archived := transcript + ".reset-" + time.Now().UTC().Format("20060102T150405Z")
	if err := os.Rename(transcript, archived); err != nil {
		return agent.ResetResult{Scope: agent.ResetScopeUnavailable}, err
	}
	return agent.ResetResult{
		Scope:   agent.ResetScopeHard,
		Summary: fmt.Sprintf("Cleared Number One thread transcript (archived to %s). Next message starts fresh.", filepath.Base(archived)),
	}, nil
}

// transcriptPath asks no1 where its transcript for this thread lives.
func (r *SessionRuntime) transcriptPath(ctx context.Context) (string, error) {
	args := append(r.baseArgs(), "project", "list")
	out, err := exec.CommandContext(ctx, r.binary, args...).Output()
	if err != nil {
		return "", err
	}
	var manifest struct {
		DataRoot string `json:"data_root"`
		Projects []struct {
			Slug   string `json:"slug"`
			Path   string `json:"path"`
			IsMain bool   `json:"is_main"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(out, &manifest); err != nil {
		return "", err
	}
	dir := ""
	for _, p := range manifest.Projects {
		if p.IsMain && r.threadID == "main" {
			dir = p.Path
			break
		}
		if p.Slug == r.threadID {
			dir = p.Path
			break
		}
	}
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) && manifest.DataRoot != "" {
		dir = filepath.Join(manifest.DataRoot, dir)
	}
	return filepath.Join(dir, ".state", "sessions", "current.jsonl"), nil
}

func (r *SessionRuntime) SendControlCommand(ctx context.Context, text string) error {
	return nil
}

func (r *SessionRuntime) GetContextEstimate(ctx context.Context, chatID string) (agent.ContextEstimate, error) {
	return agent.ContextEstimate{State: agent.ContextEstimateUnknown}, nil
}

func (r *SessionRuntime) GetSessionState(ctx context.Context) (agent.SessionState, error) {
	r.mu.Lock()
	busy := r.proc != nil
	r.mu.Unlock()
	if busy {
		return agent.SessionState{Kind: agent.SessionStateGenerating, Summary: "running no1 turn"}, nil
	}
	return agent.SessionState{Kind: agent.SessionStateAwaitingInput, Summary: "idle"}, nil
}

func (r *SessionRuntime) GetHealth(ctx context.Context) (agent.HealthStatus, error) {
	args := append(r.baseArgs(), "version")
	out, err := exec.CommandContext(ctx, r.binary, args...).CombinedOutput()
	if err != nil {
		return agent.HealthStatus{
			OK:          false,
			Recoverable: true,
			Summary:     fmt.Sprintf("no1 version failed: %v (%s)", err, strings.TrimSpace(string(out))),
		}, nil
	}
	return agent.HealthStatus{OK: true, Recoverable: true, Summary: "no1 healthy (" + strings.TrimSpace(string(out)) + ")"}, nil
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
	args := append(r.baseArgs(), "version")
	out, err := exec.CommandContext(ctx, r.binary, args...).Output()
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
