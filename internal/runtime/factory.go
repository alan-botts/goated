package runtime

import (
	"fmt"

	"goated/internal/agent"
	"goated/internal/agy"
	"goated/internal/app"
	"goated/internal/claude"
	"goated/internal/claudetui"
	"goated/internal/codex"
	"goated/internal/codextui"
	"goated/internal/fireworks"
	"goated/internal/no1"
	"goated/internal/pi"
)

type runtimeImpl struct {
	session    agent.SessionRuntime
	headless   agent.HeadlessRuntime
	descriptor agent.RuntimeDescriptor
}

func (r *runtimeImpl) Session() agent.SessionRuntime {
	return r.session
}

func (r *runtimeImpl) Headless() agent.HeadlessRuntime {
	return r.headless
}

func (r *runtimeImpl) Descriptor() agent.RuntimeDescriptor {
	return r.descriptor
}

func New(cfg app.Config) (agent.Runtime, error) {
	switch agent.RuntimeProvider(cfg.AgentRuntime) {
	case "", agent.RuntimeClaude:
		session := claude.NewSessionRuntime(cfg.WorkspaceDir, cfg.LogDir, cfg.Model)
		headless := claude.NewHeadlessRuntime(cfg.WorkspaceDir, cfg.Model)
		return &runtimeImpl{
			session:    session,
			headless:   headless,
			descriptor: session.Descriptor(),
		}, nil
	case agent.RuntimeClaudeTUI:
		session := claudetui.NewSessionRuntime(cfg.WorkspaceDir, cfg.LogDir)
		headless := claudetui.NewHeadlessRuntime(cfg.WorkspaceDir)
		return &runtimeImpl{
			session:    session,
			headless:   headless,
			descriptor: session.Descriptor(),
		}, nil
	case agent.RuntimeCodex:
		session := codex.NewSessionRuntime(cfg.WorkspaceDir, cfg.LogDir)
		headless := codex.NewHeadlessRuntime(cfg.WorkspaceDir)
		return &runtimeImpl{
			session:    session,
			headless:   headless,
			descriptor: session.Descriptor(),
		}, nil
	case agent.RuntimeCodexTUI:
		session := codextui.NewSessionRuntime(cfg.WorkspaceDir, cfg.LogDir)
		headless := codextui.NewHeadlessRuntime(cfg.WorkspaceDir)
		return &runtimeImpl{
			session:    session,
			headless:   headless,
			descriptor: session.Descriptor(),
		}, nil
	case agent.RuntimePi:
		session := pi.NewSessionRuntime(cfg.WorkspaceDir, cfg.LogDir, cfg.DBPath, cfg.PiProvider, cfg.PiModel)
		headless := pi.NewHeadlessRuntime(cfg.WorkspaceDir, cfg.PiProvider, cfg.PiModel)
		return &runtimeImpl{
			session:    session,
			headless:   headless,
			descriptor: session.Descriptor(),
		}, nil
	case agent.RuntimeAgy:
		session := agy.NewSessionRuntime(cfg.WorkspaceDir, cfg.LogDir, cfg.AgyModel, cfg.AgyEffort)
		headless := agy.NewHeadlessRuntime(cfg.WorkspaceDir, cfg.AgyModel, cfg.AgyEffort)
		return &runtimeImpl{
			session:    session,
			headless:   headless,
			descriptor: session.Descriptor(),
		}, nil
	case agent.RuntimeFireworks:
		session := fireworks.NewSessionRuntime(cfg.WorkspaceDir, cfg.LogDir, cfg.FireworksBinary, cfg.FireworksConfigPath)
		headless := fireworks.NewHeadlessRuntime(cfg.WorkspaceDir, cfg.FireworksBinary, cfg.FireworksConfigPath)
		return &runtimeImpl{
			session:    session,
			headless:   headless,
			descriptor: session.Descriptor(),
		}, nil
	case agent.RuntimeNo1:
		session := no1.NewSessionRuntime(cfg.WorkspaceDir, cfg.LogDir, cfg.No1Binary, cfg.No1ConfigPath, cfg.No1Thread)
		headless := no1.NewHeadlessRuntime(cfg.WorkspaceDir, cfg.No1Binary, cfg.No1ConfigPath, cfg.No1Thread)
		return &runtimeImpl{
			session:    session,
			headless:   headless,
			descriptor: session.Descriptor(),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported GOAT_AGENT_RUNTIME %q (use claude, codex, pi, agy, fireworks, no1, claude_tui, or codex_tui)", cfg.AgentRuntime)
	}
}
