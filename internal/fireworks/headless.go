package fireworks

import (
	"context"
	"os/exec"
	"strings"

	"goated/internal/agent"
	"goated/internal/db"
	"goated/internal/subagent"
)

// HeadlessRuntime implements agent.HeadlessRuntime for cron jobs and subagents using `goated-fw`.
type HeadlessRuntime struct {
	WorkspaceDir string
	Binary       string
	ConfigPath   string
}

func NewHeadlessRuntime(workspaceDir, binary, configPath string) *HeadlessRuntime {
	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = "goated-fw"
	}
	return &HeadlessRuntime{
		WorkspaceDir: workspaceDir,
		Binary:       bin,
		ConfigPath:   strings.TrimSpace(configPath),
	}
}

func (h *HeadlessRuntime) Descriptor() agent.RuntimeDescriptor {
	return NewSessionRuntime(h.WorkspaceDir, "", h.Binary, h.ConfigPath).Descriptor()
}

func (h *HeadlessRuntime) fwArgs(req agent.HeadlessRequest, workdir string) []string {
	var args []string
	if h.ConfigPath != "" {
		args = append(args, "--config", h.ConfigPath)
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "subagent"
	}
	args = append(args,
		"run",
		"--role", "chat",
		"--source", source,
		"--chat", strings.TrimSpace(req.ChatID),
		"--workdir", workdir,
		"--prompt", req.Prompt,
	)
	if strings.TrimSpace(req.Model) != "" {
		args = append(args, "--model", strings.TrimSpace(req.Model))
	}
	return args
}

func (h *HeadlessRuntime) RunSync(ctx context.Context, store *db.Store, req agent.HeadlessRequest) (agent.HeadlessResult, error) {
	version := h.Version(ctx)
	workdir := strings.TrimSpace(req.WorkspaceDir)
	if workdir == "" {
		workdir = h.WorkspaceDir
	}
	cmd := exec.CommandContext(ctx, h.Binary, h.fwArgs(req, workdir)...)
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
			Provider: "fireworks",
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
	cmd := exec.Command(h.Binary, h.fwArgs(req, workdir)...)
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
			Provider: "fireworks",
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

func (h *HeadlessRuntime) Version(ctx context.Context) string {
	return NewSessionRuntime(h.WorkspaceDir, "", h.Binary, h.ConfigPath).Version(ctx)
}
