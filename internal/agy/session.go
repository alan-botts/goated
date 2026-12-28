package agy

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

const agyWarmupPrompt = "You are being initialized for a Goated session. Internalize the workspace context below and reply with only the word 'ready' — do not run any commands or send any messages yet."

// agyDeliveryPreamble is prepended to user/batch envelopes sent to agy headless.
// In headless print mode (`agy -p --output-format json`), stdout is captured by
// Goated for conversation tracking and never shown to the user; user-facing
// replies must be sent via the shell command in the envelope's `respond_with`.
const agyDeliveryPreamble = `CRITICAL DELIVERY CONTRACT — READ BEFORE RESPONDING

You are running inside the Goated runtime via headless agy. Your stdout text
response is NOT visible to the user. The only way to deliver a reply is to run
the shell command in the envelope's ` + "`respond_with`" + ` field, piping your markdown reply
into it via stdin.

Required workflow for every user message:

1. Parse the envelope below.
2. Read the file named in ` + "`formatting`" + ` (e.g. TELEGRAM_MESSAGE_FORMATTING.md or
   SLACK_MESSAGE_FORMATTING.md) if you have not already read it in this session.
3. Deliver your reply by piping markdown into ` + "`respond_with`" + `. For example:

       ./goat send_user_message --chat <CHAT_ID> <<'EOF'
       Your markdown reply here.
       EOF

4. After the send command exits 0, stop. Do not duplicate the full reply in
   stdout.

Rules:
- Any text written only to stdout is invisible to the user and looks dropped.
- Always send a reply via ` + "`respond_with`" + `, even for quick acknowledgments.
- For work taking more than ~30 seconds, send a brief status message via
  ` + "`respond_with`" + ` first, then do the work, then send the final reply.

ENVELOPE:
`

type agyJSONEnvelope struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
}

// SessionRuntime implements agent.SessionRuntime using `agy -p --conversation <id>`.
// Each turn spawns a short-lived headless `agy` process and resumes the persisted
// conversation ID across turns.
type SessionRuntime struct {
	workspaceDir string
	logDir       string
	model        string // optional agy --model value
	effort       string // optional agy --effort value
	redactor     *msglog.Redactor

	mu         sync.Mutex
	proc       *exec.Cmd
	procErr    error
	lastStderr string
	done       chan struct{}
}

func NewSessionRuntime(workspaceDir, logDir, model, effort string) *SessionRuntime {
	credsDir := filepath.Join(workspaceDir, "creds")
	return &SessionRuntime{
		workspaceDir: workspaceDir,
		logDir:       logDir,
		model:        strings.TrimSpace(model),
		effort:       strings.TrimSpace(effort),
		redactor:     msglog.NewRedactor(credsDir),
	}
}

func (r *SessionRuntime) Descriptor() agent.RuntimeDescriptor {
	return agent.RuntimeDescriptor{
		Provider:    agent.RuntimeAgy,
		DisplayName: "Antigravity CLI (agy)",
		SessionName: "",
		Capabilities: agent.Capabilities{
			SupportsInteractiveSession: false,
			SupportsContextEstimate:    false,
			SupportsCompaction:         false,
			SupportsReset:              true,
		},
	}
}

func (r *SessionRuntime) baseArgs() []string {
	args := []string{
		"--output-format", "json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
	}
	if r.model != "" {
		args = append(args, "--model", r.model)
	}
	if r.effort != "" {
		args = append(args, "--effort", r.effort)
	}
	return args
}

func (r *SessionRuntime) sessionDir() string {
	return filepath.Join(r.logDir, "agy_session")
}

func (r *SessionRuntime) runsDir() string {
	return filepath.Join(r.sessionDir(), "runs")
}

func (r *SessionRuntime) conversationIDPath() string {
	return filepath.Join(r.sessionDir(), "conversation_id")
}

func (r *SessionRuntime) readConversationID() string {
	data, err := os.ReadFile(r.conversationIDPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func (r *SessionRuntime) writeConversationID(id string) error {
	return os.WriteFile(r.conversationIDPath(), []byte(id+"\n"), 0o644)
}

func (r *SessionRuntime) EnsureSession(ctx context.Context) error {
	for _, dir := range []string{r.sessionDir(), r.runsDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}

	if r.readConversationID() == "" {
		if err := r.warmUpSession(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "[%s] agy session warm-up failed: %v\n", time.Now().Format(time.RFC3339), err)
			// Non-fatal — first real message will initialize the conversation instead.
		}
	}

	return nil
}

func (r *SessionRuntime) warmUpSession(ctx context.Context) error {
	fmt.Fprintf(os.Stderr, "[%s] warming up agy session...\n", time.Now().Format(time.RFC3339))

	prompt := agyWarmupPrompt
	if preamble := agent.BuildSessionPreamble(r.workspaceDir); preamble != "" {
		prompt = prompt + "\n\n" + preamble
	}

	args := append([]string{"-p", prompt}, r.baseArgs()...)
	cmd := exec.CommandContext(ctx, "agy", args...)
	cmd.Dir = r.workspaceDir

	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("warm-up agy -p: %w (stderr: %s)", err, strings.TrimSpace(stderrBuf.String()))
	}

	env := parseRunEnvelope(string(out))
	if env.Status != "" && env.Status != "SUCCESS" {
		return fmt.Errorf("warm-up agy returned status %s: %s", env.Status, env.Error)
	}
	if env.ConversationID == "" {
		return fmt.Errorf("warm-up did not return a conversation_id")
	}

	if err := r.writeConversationID(env.ConversationID); err != nil {
		return fmt.Errorf("save warm-up conversation ID: %w", err)
	}

	fmt.Fprintf(os.Stderr, "[%s] agy session ready (id=%s)\n", time.Now().Format(time.RFC3339), env.ConversationID)
	return nil
}

func (r *SessionRuntime) SendUserPrompt(ctx context.Context, channel, chatID, userPrompt string, attachments *agent.MessageAttachments, messageID, threadID string, msgCtx *agent.MessageContext) error {
	envelope := agent.BuildPromptEnvelope(channel, chatID, userPrompt, attachments, messageID, threadID, msgCtx)
	return r.sendEnvelope(ctx, agyDeliveryPreamble+envelope)
}

func (r *SessionRuntime) SendBatchPrompt(ctx context.Context, channel, chatID string, messages []agent.PromptMessage) error {
	envelope := agent.BuildBatchEnvelope(channel, chatID, messages)
	return r.sendEnvelope(ctx, agyDeliveryPreamble+envelope)
}

func (r *SessionRuntime) SendSystemNotice(ctx context.Context, channel, chatID, source, message string, metadata map[string]string) error {
	envelope := agent.BuildSystemNoticeEnvelope(channel, chatID, source, message, metadata)
	return r.sendEnvelope(ctx, envelope)
}

func (r *SessionRuntime) sendEnvelope(ctx context.Context, prompt string) error {
	if err := r.EnsureSession(ctx); err != nil {
		return err
	}

	conversationID := r.readConversationID()
	if conversationID == "" {
		if preamble := agent.BuildSessionPreamble(r.workspaceDir); preamble != "" {
			prompt = prompt + "\n\n" + preamble
		}
	}

	args := append([]string{"-p", prompt}, r.baseArgs()...)
	if conversationID != "" {
		args = append(args, "--conversation", conversationID)
	}

	cmd := exec.CommandContext(ctx, "agy", args...)
	cmd.Dir = r.workspaceDir
	if reqID := msglog.RequestIDFromContext(ctx); reqID != "" {
		cmd.Env = append(filterEnv(os.Environ(), "GOAT_REQUEST_ID"), "GOAT_REQUEST_ID="+reqID)
	}

	runFile := filepath.Join(r.runsDir(), fmt.Sprintf("%d.json", time.Now().UnixNano()))
	outFile, err := os.Create(runFile)
	if err != nil {
		return fmt.Errorf("create run log: %w", err)
	}

	var stdoutBuf strings.Builder
	cmd.Stdout = &teeWriter{file: outFile, buf: &stdoutBuf, redactor: r.redactor}

	var stderrBuf strings.Builder
	cmd.Stderr = &stderrWriter{file: outFile, buf: &stderrBuf, redactor: r.redactor}

	r.mu.Lock()
	for r.proc != nil {
		done := r.done
		r.mu.Unlock()

		fmt.Fprintf(os.Stderr, "[%s] queued: waiting for in-flight agy process to finish\n",
			time.Now().Format(time.RFC3339))

		select {
		case <-done:
		case <-time.After(postSendWaitTimeout):
			outFile.Close()
			return fmt.Errorf("timed out waiting for previous agy process to finish")
		case <-ctx.Done():
			outFile.Close()
			return ctx.Err()
		}

		r.mu.Lock()
	}

	if err := cmd.Start(); err != nil {
		r.mu.Unlock()
		outFile.Close()
		return fmt.Errorf("start agy: %w", err)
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
		r.recordRunCompletion(stdoutBuf.String(), stderrBuf.String(), runErr)
		close(done)
	}()

	return nil
}

func (r *SessionRuntime) recordRunCompletion(stdout, stderr string, runErr error) {
	env := parseRunEnvelope(stdout)

	combinedErrText := stderr
	if env.Error != "" {
		if combinedErrText != "" {
			combinedErrText += "\n"
		}
		combinedErrText += env.Error
		if runErr == nil && env.Status != "" && env.Status != "SUCCESS" {
			runErr = fmt.Errorf("agy status %s: %s", env.Status, env.Error)
		}
	}

	lowerErr := strings.ToLower(combinedErrText)
	if strings.Contains(lowerErr, "conversation not found") || strings.Contains(lowerErr, "invalid conversation") {
		fmt.Fprintf(os.Stderr, "[%s] invalid agy conversation — clearing conversation_id for fresh start\n",
			time.Now().Format(time.RFC3339))
		_ = os.Remove(r.conversationIDPath())
	} else if env.ConversationID != "" {
		_ = r.writeConversationID(env.ConversationID)
	}

	r.mu.Lock()
	r.proc = nil
	r.procErr = runErr
	r.lastStderr = combinedErrText
	r.mu.Unlock()
}

func (r *SessionRuntime) WaitForAwaitingInput(ctx context.Context, timeout time.Duration) (agent.SessionState, error) {
	r.mu.Lock()
	done := r.done
	proc := r.proc
	r.mu.Unlock()

	if proc == nil || done == nil {
		return agent.SessionState{
			Kind:    agent.SessionStateAwaitingInput,
			Summary: "idle (no process)",
		}, nil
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
		return agent.SessionState{
			Kind:    agent.SessionStateAwaitingInput,
			Summary: "process completed",
		}, nil

	case <-timer.C:
		return agent.SessionState{
			Kind:    agent.SessionStateGenerating,
			Summary: "timed out waiting for process",
		}, fmt.Errorf("timed out waiting for agy process to finish")

	case <-ctx.Done():
		return agent.SessionState{}, ctx.Err()
	}
}

func (r *SessionRuntime) GetSessionState(ctx context.Context) (agent.SessionState, error) {
	r.mu.Lock()
	proc := r.proc
	done := r.done
	lastErr := r.procErr
	lastStderr := r.lastStderr
	r.mu.Unlock()

	if proc != nil && done != nil {
		select {
		case <-done:
		default:
			return agent.SessionState{
				Kind:    agent.SessionStateGenerating,
				Summary: "processing",
			}, nil
		}
	}

	if pat := detectAuthError(lastStderr); pat != "" {
		return agent.SessionState{
			Kind:    agent.SessionStateBlockedIntervene,
			Summary: "Antigravity CLI (agy) requires manual login",
		}, nil
	}

	if lastErr != nil {
		return agent.SessionState{
			Kind:    agent.SessionStateAwaitingInput,
			Summary: fmt.Sprintf("last process error: %v", lastErr),
		}, nil
	}

	return agent.SessionState{
		Kind:    agent.SessionStateAwaitingInput,
		Summary: "idle",
	}, nil
}

func (r *SessionRuntime) StopSession(ctx context.Context) error {
	r.mu.Lock()
	proc := r.proc
	done := r.done
	r.mu.Unlock()

	if proc != nil && proc.Process != nil {
		_ = proc.Process.Kill()
		if done != nil {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
		}
	}
	return nil
}

func (r *SessionRuntime) RestartSession(ctx context.Context) error {
	if err := r.StopSession(ctx); err != nil {
		return err
	}
	return r.EnsureSession(ctx)
}

func (r *SessionRuntime) ResetConversation(ctx context.Context, chatID string) (agent.ResetResult, error) {
	_ = os.Remove(r.conversationIDPath())
	return agent.ResetResult{
		Scope:   agent.ResetScopeHard,
		Summary: "Antigravity conversation ID cleared. We are now in a fresh chat session.",
	}, nil
}

func (r *SessionRuntime) SendControlCommand(ctx context.Context, text string) error {
	return nil
}

func (r *SessionRuntime) GetContextEstimate(ctx context.Context, chatID string) (agent.ContextEstimate, error) {
	return agent.ContextEstimate{
		State:      agent.ContextEstimateUnknown,
		RawSummary: "agy headless manages context automatically",
	}, nil
}

func (r *SessionRuntime) GetHealth(ctx context.Context) (agent.HealthStatus, error) {
	if _, err := exec.LookPath("agy"); err != nil {
		return agent.HealthStatus{
			OK:          false,
			Recoverable: false,
			Summary:     "agy binary not found on PATH",
		}, nil
	}

	r.mu.Lock()
	lastStderr := r.lastStderr
	r.mu.Unlock()

	if pat := detectAuthError(lastStderr); pat != "" {
		return agent.HealthStatus{
			OK:          false,
			Recoverable: false,
			Summary:     fmt.Sprintf("auth error: %s", pat),
		}, nil
	}

	return agent.HealthStatus{
		OK:          true,
		Recoverable: true,
		Summary:     "ok",
	}, nil
}

func (r *SessionRuntime) DetectRetryableError(ctx context.Context) string {
	r.mu.Lock()
	lastStderr := strings.ToLower(r.lastStderr)
	r.mu.Unlock()

	for _, pat := range []string{
		"status 500",
		"status 502",
		"status 503",
		"status 529",
		"status 429",
		"internal server error",
		"overloaded",
		"rate limit",
		"resource_exhausted",
		"unavailable",
		"deadline exceeded",
		"conversation not found",
		"invalid conversation",
	} {
		if strings.Contains(lastStderr, pat) {
			return pat
		}
	}
	return ""
}

func (r *SessionRuntime) Version(ctx context.Context) string {
	cmd := exec.CommandContext(ctx, "agy", "--version")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func detectAuthError(text string) string {
	if text == "" {
		return ""
	}
	lower := strings.ToLower(text)
	for _, pat := range []string{
		"authentication required",
		"not authenticated",
		"unauthenticated",
		"invalid_grant",
		"token expired",
		"please log in",
		"please sign in",
	} {
		if strings.Contains(lower, pat) {
			return pat
		}
	}
	return ""
}

// parseRunEnvelope parses the JSON object emitted by `agy -p --output-format json`.
// It handles a clean single-line JSON document as well as trailing/leading log lines.
func parseRunEnvelope(output string) agyJSONEnvelope {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return agyJSONEnvelope{}
	}

	var env agyJSONEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err == nil {
		return env
	}

	// Fallback: scan lines in reverse for the terminal JSON object.
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var candidate agyJSONEnvelope
		if err := json.Unmarshal([]byte(line), &candidate); err == nil && (candidate.ConversationID != "" || candidate.Status != "" || candidate.Error != "") {
			return candidate
		}
	}

	return agyJSONEnvelope{}
}

func filterEnv(env []string, remove string) []string {
	prefix := remove + "="
	var out []string
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

type teeWriter struct {
	file     *os.File
	buf      *strings.Builder
	redactor *msglog.Redactor
}

func (w *teeWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	if w.redactor != nil {
		redacted := w.redactor.Redact(string(p))
		if _, err := w.file.WriteString(redacted); err != nil {
			return 0, err
		}
	} else {
		if _, err := w.file.Write(p); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

type stderrWriter struct {
	file     *os.File
	buf      *strings.Builder
	redactor *msglog.Redactor
}

func (w *stderrWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	if w.redactor != nil {
		redacted := w.redactor.Redact(string(p))
		if _, err := w.file.WriteString(redacted); err != nil {
			return 0, err
		}
	} else {
		if _, err := w.file.Write(p); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}
