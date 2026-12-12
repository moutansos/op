package cli

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/moutansos/op/internal/agents"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/harness"
)

// harnessStatePath is where runs are kept across restarts, beside op's other
// state.
func harnessStatePath(lookupEnv func(string) string) (string, error) {
	if root := lookupEnv("XDG_STATE_HOME"); root != "" {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return "", errors.New("XDG_STATE_HOME must be an absolute normalized path")
		}
		return filepath.Join(root, "op", "runs.json"), nil
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "op", "state", "runs.json"), nil
}

func (r *runner) newHarnessService(service domain.Service, logger *slog.Logger) (*harness.Service, error) {
	statePath, err := harnessStatePath(r.options.LookupEnv)
	if err != nil {
		// Without runs there is nothing to keep, so a broken state path
		// must not stop op serve.
		if r.config.Runs.Enabled {
			return nil, domain.NewError(domain.ErrorCodeConfig, "cli.serve", "locate the runs file: "+err.Error(), err)
		}
		statePath = ""
	}
	options := harness.Options{
		Enabled:     r.config.Runs.Enabled,
		MaxActive:   r.config.Runs.MaxActive,
		StatePath:   statePath,
		RunRoot:     r.config.Runs.Directory,
		TmuxSocket:  r.config.Tmux.Socket,
		TmuxSession: r.config.Tmux.Session,
		Projects:    service.ListProjects,
		Logger:      logger,
	}
	if r.config.Agents.Enabled {
		cfg := r.config
		options.NewAgentDetector = func() (*agents.Detector, error) {
			return agents.New(agents.Options{
				Definitions: cfg.AgentDefinitions(),
				QuietAfter:  cfg.Agents.QuietAfter.Duration,
				IdleAfter:   cfg.Agents.IdleAfter.Duration,
				ScanLines:   cfg.Agents.ScanLines,
			})
		}
	}
	return harness.New(options)
}
