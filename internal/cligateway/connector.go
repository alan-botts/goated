package cligateway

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
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"goated/internal/adminctl"
	"goated/internal/gateway"
	"goated/internal/msglog"
)

const (
	defaultSendTimeout     = 30 * time.Second
	defaultStatusTimeout   = 5 * time.Second
	defaultActivityTimeout = 10 * time.Second
	defaultInfoTimeout     = 15 * time.Second
	defaultRestartDelay    = 3 * time.Second
	shutdownGracePeriod    = 5 * time.Second
	maxReceiveLineBytes    = 4 * 1024 * 1024 // 4 MiB per NDJSON event line
	defaultChannelPrefix   = "cli"
)

// Config configures a generic CLI runtime gateway connector.
type Config struct {
	Command      []string
	Args         []string
	Env          map[string]string
	Name         string
	WorkspaceDir string
	LogDir       string
	AdminChatID  string
	SendTimeout  time.Duration
	RestartDelay time.Duration
}

// Connector adapts any conforming external CLI executable to Goated's gateway
// Connector, Responder, ThreadedResponder, and MediaResponder interfaces.
type Connector struct {
	cfg Config

	mu   sync.RWMutex
	info *InfoResponse

	// Test seams for /admin escape-hatch commands.
	adminSend    func(context.Context, string, string) error
	adminExecute func(string) adminctl.Result
}

// NewConnector validates config and constructs a CLI gateway connector.
func NewConnector(cfg Config) (*Connector, error) {
	if len(cfg.Command) == 0 || strings.TrimSpace(cfg.Command[0]) == "" {
		return nil, fmt.Errorf("cli_gateway.command is required")
	}
	if cfg.SendTimeout <= 0 {
		cfg.SendTimeout = defaultSendTimeout
	}
	if cfg.RestartDelay <= 0 {
		cfg.RestartDelay = defaultRestartDelay
	}
	return &Connector{cfg: cfg}, nil
}

// Info queries `<cli> info`, validates protocol compatibility, and caches capabilities.
func (c *Connector) Info(ctx context.Context) (*InfoResponse, error) {
	infoCtx, cancel := context.WithTimeout(ctx, defaultInfoTimeout)
	defer cancel()

	stdout, stderr, err := c.runSubcommand(infoCtx, nil, "info")
	if err != nil {
		detail := strings.TrimSpace(string(stderr))
		if detail != "" {
			return nil, fmt.Errorf("cli gateway info failed: %w (%s)", err, detail)
		}
		return nil, fmt.Errorf("cli gateway info failed: %w", err)
	}

	var resp InfoResponse
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &resp); err != nil {
		return nil, fmt.Errorf("cli gateway info returned invalid JSON: %w (stdout=%q)", err, truncateForError(string(stdout)))
	}
	if resp.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("cli gateway protocol_version=%d unsupported (expected %d)", resp.ProtocolVersion, ProtocolVersion)
	}
	if strings.TrimSpace(resp.Name) == "" {
		resp.Name = c.displayName()
	}

	c.mu.Lock()
	c.info = &resp
	c.mu.Unlock()
	return &resp, nil
}

// Run validates the CLI runtime via `info` and runs `<cli> receive` until ctx is canceled.
func (c *Connector) Run(ctx context.Context, handler gateway.Handler) error {
	if handler == nil {
		return fmt.Errorf("handler is required")
	}
	info, err := c.Info(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[%s] cli gateway connected: name=%s version=%s protocol=%d\n",
		time.Now().Format(time.RFC3339), info.Name, info.Version, info.ProtocolVersion)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := c.runReceiveOnce(ctx, handler)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(os.Stderr, "[%s] cli gateway (%s) receive exited (%v), restarting in %s...\n",
			time.Now().Format(time.RFC3339), c.displayName(), err, c.cfg.RestartDelay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.cfg.RestartDelay):
		}
	}
}

func (c *Connector) runReceiveOnce(ctx context.Context, handler gateway.Handler) error {
	cmd := c.buildCommand("receive")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start receive: %w", err)
	}

	// Forward child stderr lines into daemon stderr for observability.
	var stderrWG sync.WaitGroup
	stderrWG.Add(1)
	go func() {
		defer stderrWG.Done()
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line != "" {
				fmt.Fprintf(os.Stderr, "[cli-gateway:%s] %s\n", c.displayName(), line)
			}
		}
	}()

	// Terminate child cleanly when context is canceled.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			terminateProcess(cmd, shutdownGracePeriod)
		case <-done:
		}
	}()

	// Serialize handler dispatches so ordered messages are handled deterministically
	// while keeping the receive loop unblocked for /admin escape-hatch commands.
	dispatchCh := make(chan func(), 128)
	var workerWG sync.WaitGroup
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		for fn := range dispatchCh {
			fn()
		}
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), maxReceiveLineBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev ReceiveEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			fmt.Fprintf(os.Stderr, "[cli-gateway:%s] ignoring invalid receive JSON: %v\n", c.displayName(), err)
			continue
		}
		c.handleReceiveEvent(ctx, handler, dispatchCh, ev)
	}
	scanErr := scanner.Err()

	close(dispatchCh)
	workerWG.Wait()

	waitErr := cmd.Wait()
	close(done)
	stderrWG.Wait()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if scanErr != nil {
		return fmt.Errorf("read receive stdout: %w", scanErr)
	}
	if waitErr != nil {
		return waitErr
	}
	return errors.New("receive exited unexpectedly with status 0")
}

func (c *Connector) handleReceiveEvent(ctx context.Context, handler gateway.Handler, dispatchCh chan<- func(), ev ReceiveEvent) {
	switch strings.ToLower(strings.TrimSpace(ev.Type)) {
	case "", "ping", "ready":
		return
	case "message":
		msg := c.eventToIncomingMessage(ev)
		if c.tryHandleAdminCommand(ctx, msg) {
			return
		}
		dispatchCh <- func() {
			c.sendStatusBestEffort(ctx, msg.ChatID, "thinking", "")
			err := handler.HandleMessage(ctx, msg, c)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[cli-gateway:%s] HandleMessage error: %v\n", c.displayName(), err)
				c.sendStatusBestEffort(ctx, msg.ChatID, "error", err.Error())
			}
			c.sendStatusBestEffort(ctx, msg.ChatID, "idle", "")
		}
	case "batch":
		if len(ev.Messages) == 0 {
			return
		}
		msgs := make([]gateway.IncomingMessage, 0, len(ev.Messages))
		for _, item := range ev.Messages {
			if item.ChatID == "" {
				item.ChatID = ev.ChatID
			}
			m := c.eventToIncomingMessage(item)
			if c.tryHandleAdminCommand(ctx, m) {
				continue
			}
			msgs = append(msgs, m)
		}
		if len(msgs) == 0 {
			return
		}
		chatID := msgs[0].ChatID
		dispatchCh <- func() {
			c.sendStatusBestEffort(ctx, chatID, "thinking", "")
			err := handler.HandleBatchMessage(ctx, msgs, c)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[cli-gateway:%s] HandleBatchMessage error: %v\n", c.displayName(), err)
				c.sendStatusBestEffort(ctx, chatID, "error", err.Error())
			}
			c.sendStatusBestEffort(ctx, chatID, "idle", "")
		}
	case "reaction":
		msg := c.eventToIncomingMessage(ev)
		dispatchCh <- func() {
			if err := handler.HandleMessage(ctx, msg, c); err != nil {
				fmt.Fprintf(os.Stderr, "[cli-gateway:%s] HandleMessage (reaction) error: %v\n", c.displayName(), err)
			}
		}
	default:
		fmt.Fprintf(os.Stderr, "[cli-gateway:%s] ignoring unknown event type %q\n", c.displayName(), ev.Type)
	}
}

func (c *Connector) tryHandleAdminCommand(ctx context.Context, msg gateway.IncomingMessage) bool {
	adminChatID := strings.TrimSpace(c.cfg.AdminChatID)
	if adminChatID == "" || strings.TrimSpace(msg.ChatID) != adminChatID {
		return false
	}
	sub, ok := adminctl.Parse(msg.Text)
	if !ok {
		return false
	}
	execFn := c.adminExecute
	if execFn == nil {
		execFn = adminctl.Execute
	}
	sendFn := c.adminSend
	if sendFn == nil {
		sendFn = c.SendMessage
	}
	res := execFn(sub)
	if err := sendFn(ctx, msg.ChatID, res.Reply); err != nil {
		fmt.Fprintf(os.Stderr, "[cli-gateway:%s] admin reply failed: %v\n", c.displayName(), err)
	}
	if res.After != nil {
		res.After()
	}
	return true
}

func (c *Connector) eventToIncomingMessage(ev ReceiveEvent) gateway.IncomingMessage {
	chatType := strings.TrimSpace(ev.ChatType)
	if chatType == "" {
		chatType = "private"
	}
	msg := gateway.IncomingMessage{
		Channel:           c.channelName(),
		ChatID:            strings.TrimSpace(ev.ChatID),
		UserID:            strings.TrimSpace(ev.UserID),
		UserName:          strings.TrimSpace(ev.UserName),
		UserUsername:      strings.TrimSpace(ev.UserUsername),
		ChatType:          chatType,
		Text:              ev.Text,
		MessageID:         strings.TrimSpace(ev.MessageID),
		ThreadID:          strings.TrimSpace(ev.ThreadID),
		Reaction:          strings.TrimSpace(ev.Reaction),
		ReactionMessageID: strings.TrimSpace(ev.ReactionMessageID),
		ReplyToText:       ev.ReplyToText,
		ReplyToUserName:   ev.ReplyToUserName,
	}

	for i, att := range ev.Attachments {
		idx := att.Index
		if idx == 0 {
			idx = i + 1
		}
		outcome := strings.TrimSpace(att.Outcome)
		if outcome == "" {
			if strings.TrimSpace(att.Path) != "" {
				outcome = "succeeded"
			} else {
				outcome = "failed"
			}
		}
		res := gateway.AttachmentResult{
			Index:      idx,
			FileID:     att.FileID,
			Filename:   att.Filename,
			Path:       att.Path,
			Outcome:    outcome,
			ReasonCode: att.ReasonCode,
			Reason:     att.Reason,
			Bytes:      att.Bytes,
			MIMEType:   att.MIMEType,
		}
		msg.AttachmentResults = append(msg.AttachmentResults, res)
		if outcome == "succeeded" && strings.TrimSpace(att.Path) != "" {
			msg.Attachments = append(msg.Attachments, att.Path)
			msg.AttachmentsSucceeded = append(msg.AttachmentsSucceeded, res)
		} else {
			msg.AttachmentsFailed = append(msg.AttachmentsFailed, res)
		}
	}
	return msg
}

// SendMessage implements gateway.Responder.
func (c *Connector) SendMessage(ctx context.Context, chatID, text string) error {
	return c.sendMessageInternal(ctx, chatID, "", text)
}

// SendThreadMessage implements gateway.ThreadedResponder.
func (c *Connector) SendThreadMessage(ctx context.Context, chatID, threadTS, text string) error {
	return c.sendMessageInternal(ctx, chatID, threadTS, text)
}

func (c *Connector) sendMessageInternal(ctx context.Context, chatID, threadTS, text string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return fmt.Errorf("chatID is required")
	}

	args := []string{"send-message", "--chat", chatID, "--format", "markdown"}
	if strings.TrimSpace(threadTS) != "" {
		args = append(args, "--thread", strings.TrimSpace(threadTS))
	}
	if reqID := msglog.RequestIDFromContext(ctx); reqID != "" {
		args = append(args, "--request-id", reqID)
	}

	sendCtx, cancel := context.WithTimeout(ctx, c.cfg.SendTimeout)
	defer cancel()

	stdout, stderr, err := c.runSubcommand(sendCtx, strings.NewReader(text), args...)
	return parseSendOutcome("send-message", stdout, stderr, err)
}

// SendMedia implements gateway.MediaResponder.
func (c *Connector) SendMedia(ctx context.Context, chatID, filePath, caption, mediaType string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return fmt.Errorf("chatID is required")
	}
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return fmt.Errorf("filePath is required")
	}
	if info := c.cachedInfo(); info != nil && !info.Capabilities.Media {
		return fmt.Errorf("cli gateway %s does not advertise media capability", c.displayName())
	}
	if strings.TrimSpace(mediaType) == "" {
		mediaType = "auto"
	}

	args := []string{"send-file", "--chat", chatID, "--path", filePath, "--media-type", mediaType}
	if strings.TrimSpace(caption) != "" {
		args = append(args, "--caption", strings.TrimSpace(caption))
	}
	if reqID := msglog.RequestIDFromContext(ctx); reqID != "" {
		args = append(args, "--request-id", reqID)
	}

	sendCtx, cancel := context.WithTimeout(ctx, c.cfg.SendTimeout)
	defer cancel()

	stdout, stderr, err := c.runSubcommand(sendCtx, nil, args...)
	return parseSendOutcome("send-file", stdout, stderr, err)
}

// SendStatus publishes agent activity state when the CLI advertises typing support.
func (c *Connector) SendStatus(ctx context.Context, chatID, state, detail string) error {
	info := c.cachedInfo()
	if info == nil || !info.Capabilities.Typing {
		return nil
	}
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return nil
	}
	args := []string{"status", "--chat", chatID, "--state", strings.TrimSpace(state)}
	if strings.TrimSpace(detail) != "" {
		args = append(args, "--detail", strings.TrimSpace(detail))
	}
	statusCtx, cancel := context.WithTimeout(ctx, defaultStatusTimeout)
	defer cancel()

	stdout, stderr, err := c.runSubcommand(statusCtx, nil, args...)
	return parseSendOutcome("status", stdout, stderr, err)
}

func (c *Connector) sendStatusBestEffort(ctx context.Context, chatID, state, detail string) {
	if ctx.Err() != nil {
		return
	}
	if err := c.SendStatus(ctx, chatID, state, detail); err != nil {
		fmt.Fprintf(os.Stderr, "[cli-gateway:%s] status(%s) warning: %v\n", c.displayName(), state, err)
	}
}

// SendActivity implements gateway.ActivityResponder by forwarding one live
// activity event to `<cli> activity`, which persists it durably for clients.
// Runtimes that do not advertise the activity capability are skipped silently so
// the daemon keeps working with older CLI runtimes.
func (c *Connector) SendActivity(ctx context.Context, chatID string, event json.RawMessage) error {
	info := c.cachedInfo()
	if info == nil || !info.Capabilities.Activity {
		return nil
	}
	chatID = strings.TrimSpace(chatID)
	if chatID == "" || len(event) == 0 {
		return nil
	}
	args := []string{"activity", "--chat", chatID}
	if turnID := activityTurnID(event); turnID != "" {
		args = append(args, "--turn", turnID)
	}
	activityCtx, cancel := context.WithTimeout(ctx, defaultActivityTimeout)
	defer cancel()

	stdout, stderr, err := c.runSubcommand(activityCtx, bytes.NewReader(event), args...)
	return parseSendOutcome("activity", stdout, stderr, err)
}

// activityTurnID pulls the runtime's turn identifier out of a progress event so
// the CLI can group events into turns. Empty means "let the CLI decide".
func activityTurnID(event json.RawMessage) string {
	var probe struct {
		TurnID string `json:"turn_id"`
	}
	if json.Unmarshal(event, &probe) != nil {
		return ""
	}
	return strings.TrimSpace(probe.TurnID)
}

func (c *Connector) cachedInfo() *InfoResponse {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.info
}

func (c *Connector) displayName() string {
	if strings.TrimSpace(c.cfg.Name) != "" {
		return strings.TrimSpace(c.cfg.Name)
	}
	if info := c.cachedInfo(); info != nil && strings.TrimSpace(info.Name) != "" {
		return strings.TrimSpace(info.Name)
	}
	return defaultChannelPrefix
}

func (c *Connector) channelName() string {
	name := c.displayName()
	if name == defaultChannelPrefix {
		return defaultChannelPrefix
	}
	return defaultChannelPrefix + ":" + name
}

func (c *Connector) buildCommand(subcommandAndArgs ...string) *exec.Cmd {
	bin := c.cfg.Command[0]
	allArgs := make([]string, 0, len(c.cfg.Command)-1+len(c.cfg.Args)+len(subcommandAndArgs))
	if len(c.cfg.Command) > 1 {
		allArgs = append(allArgs, c.cfg.Command[1:]...)
	}
	allArgs = append(allArgs, c.cfg.Args...)
	allArgs = append(allArgs, subcommandAndArgs...)

	cmd := exec.Command(bin, allArgs...)
	cmd.Env = c.buildEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func (c *Connector) buildEnv() []string {
	env := append([]string{}, os.Environ()...)
	env = append(env,
		"GOATED_PROTOCOL_VERSION="+strconv.Itoa(ProtocolVersion),
		"GOATED_GATEWAY_NAME="+c.displayName(),
	)
	if c.cfg.WorkspaceDir != "" {
		env = append(env, "GOATED_WORKSPACE_DIR="+c.cfg.WorkspaceDir)
	}
	if c.cfg.LogDir != "" {
		env = append(env, "GOATED_LOG_DIR="+c.cfg.LogDir)
	}
	if c.cfg.AdminChatID != "" {
		env = append(env, "GOATED_ADMIN_CHAT_ID="+c.cfg.AdminChatID)
	}
	if len(c.cfg.Env) > 0 {
		keys := make([]string, 0, len(c.cfg.Env))
		for k := range c.cfg.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, k+"="+c.cfg.Env[k])
		}
	}
	return env
}

func (c *Connector) runSubcommand(ctx context.Context, stdin io.Reader, subcommandAndArgs ...string) ([]byte, []byte, error) {
	bin := c.cfg.Command[0]
	allArgs := make([]string, 0, len(c.cfg.Command)-1+len(c.cfg.Args)+len(subcommandAndArgs))
	if len(c.cfg.Command) > 1 {
		allArgs = append(allArgs, c.cfg.Command[1:]...)
	}
	allArgs = append(allArgs, c.cfg.Args...)
	allArgs = append(allArgs, subcommandAndArgs...)

	cmd := exec.CommandContext(ctx, bin, allArgs...)
	cmd.Env = c.buildEnv()
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func parseSendOutcome(op string, stdout, stderr []byte, runErr error) error {
	trimmedOut := bytes.TrimSpace(stdout)
	var resp SendResponse
	hasJSON := len(trimmedOut) > 0 && json.Unmarshal(trimmedOut, &resp) == nil

	if runErr != nil {
		if hasJSON && resp.Error != "" {
			return fmt.Errorf("cli gateway %s: %s (%w)", op, resp.Error, runErr)
		}
		if msg := strings.TrimSpace(string(stderr)); msg != "" {
			return fmt.Errorf("cli gateway %s: %w (%s)", op, runErr, msg)
		}
		return fmt.Errorf("cli gateway %s: %w", op, runErr)
	}

	if !hasJSON {
		return fmt.Errorf("cli gateway %s returned invalid JSON: %q", op, truncateForError(string(trimmedOut)))
	}
	if !resp.OK {
		if resp.Error == "" {
			resp.Error = "unknown CLI runtime error"
		}
		return fmt.Errorf("cli gateway %s rejected: %s", op, resp.Error)
	}
	return nil
}

func terminateProcess(cmd *exec.Cmd, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	<-timer.C
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Process.Signal(syscall.SIGKILL)
}

func truncateForError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
