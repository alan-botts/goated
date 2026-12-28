package no1

import (
	"context"
	"os/exec"
	"strings"

	"goated/internal/agent"
	"goated/internal/db"
	"goated/internal/subagent"
)

// HeadlessRuntime implements agent.HeadlessRuntime for cron jobs and subagents
// using the `no1` CLI's one-shot chat mode.
type HeadlessRuntime struct {
	WorkspaceDir string
	Binary       string
	ConfigPath   string
	ThreadID     string
}

func NewHeadlessRuntime(workspaceDir, binary, configPath, threadID string) *HeadlessRuntime {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = "no1"
	}
	thread := strings.TrimSpace(threadID)
	if thread == "" {
		thread = "main"
	}
	return &HeadlessRuntime{
		WorkspaceDir: workspaceDir,
		Binary:       bin,
		ConfigPath:   strings.TrimSpace(configPath),
		ThreadID:     thread,
	}
}

func (h *HeadlessRuntime) Descriptor() agent.RuntimeDescriptor {
	return NewSessionRuntime(h.WorkspaceDir, "", h.Binary, h.ConfigPath, h.ThreadID).Descriptor()
}

func (h *HeadlessRuntime) no1Args(prompt string) []string {
	var args []string
	if h.ConfigPath != "" {
		args = append(args, "--config", h.ConfigPath)
	}
	args = append(args,
		"chat",
		"--thread", h.ThreadID,
		"--format", "text",
		"--oneshot", prompt,
	)
	return args
}

func (h *HeadlessRuntime) RunSync(ctx context.Context, store *db.Store, req agent.HeadlessRequest) (agent.HeadlessResult, error) {
	version := h.Version(ctx)
	workdir := strings.TrimSpace(req.WorkspaceDir)
	if workdir == "" {
		workdir = h.WorkspaceDir
	}
	cmd := exec.CommandContext(ctx, h.Binary, h.no1Args(req.Prompt)...)
	cmd.Dir = workdir

	result, err := subagent.RunSyncCommand(ctx, store, cmd, subagent.RunOpts{
		WorkspaceDir:      workdir,
		Prompt:            req.Prompt,
		LogPath:           req.LogPath,
		Source:            req.Source,
		CronID:            req.CronID,
		ChatID:            req.ChatID,
		NotifyMainSession: req.NotifyMainSession,
		LogCaller:         req.LogCaller,
		Runtime: db.ExecutionRuntime{
			Provider: "no1",
			Mode:     "headless_exec",
			Version:  version,
		},
	})
	return agent.HeadlessResult{
		PID:             result.PID,
		Status:          result.Status,
		RuntimeProvider: result.RuntimeProvider,
		RuntimeMode:     result.RuntimeMode,
		RuntimeVersion:  result.RuntimeVersion,
		Output:          result.Output,
	}, err
}

func (h *HeadlessRuntime) RunBackground(store *db.Store, req agent.HeadlessRequest) (agent.HeadlessResult, error) {
	version := h.Version(context.Background())
	workdir := strings.TrimSpace(req.WorkspaceDir)
	if workdir == "" {
		workdir = h.WorkspaceDir
	}
	cmd := exec.Command(h.Binary, h.no1Args(req.Prompt)...)
	cmd.Dir = workdir

	result, err := subagent.RunBackgroundCommand(store, cmd, subagent.RunOpts{
		WorkspaceDir:      workdir,
		Prompt:            req.Prompt,
		LogPath:           req.LogPath,
		Source:            req.Source,
		CronID:            req.CronID,
		ChatID:            req.ChatID,
		NotifyMainSession: req.NotifyMainSession,
		LogCaller:         req.LogCaller,
		Runtime: db.ExecutionRuntime{
			Provider: "no1",
			Mode:     "headless_exec",
			Version:  version,
		},
	})
	return agent.HeadlessResult{
		PID:             result.PID,
		Status:          result.Status,
		RuntimeProvider: result.RuntimeProvider,
		RuntimeMode:     result.RuntimeMode,
		RuntimeVersion:  result.RuntimeVersion,
	}, err
}

func (h *HeadlessRuntime) Version(ctx context.Context) string {
	args := []string{}
	if h.ConfigPath != "" {
		args = append(args, "--config", h.ConfigPath)
	}
	args = append(args, "version")
	out, err := exec.CommandContext(ctx, h.Binary, args...).Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}
