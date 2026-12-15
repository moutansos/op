package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os/exec"
	"slices"

	"github.com/moutansos/op/internal/config"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/process"
)

func (r *runner) runConfig(ctx context.Context, args []string) error {
	usage := func() {
		fmt.Fprintf(r.options.Stdout, `Usage: op config

Opens the configuration file in the command set by "editor" (default: %s).
A configuration that does not load still opens, using the default editor.
`, config.DefaultEditor)
	}
	positionals, err := parseFlags("config", args, nil, usage, func(*flag.FlagSet) {})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usageError("config accepts no arguments")
	}

	path, editor := "", config.DefaultEditor
	loaded, loadErr := r.options.LoadConfig(r.globals.configPath)
	if loadErr == nil {
		path, editor = loaded.Config.SourcePath, loaded.Config.Editor
	} else {
		if domain.IsCode(loadErr, domain.ErrorCodeNotFound) {
			return loadErr
		}
		if path, err = r.options.LocateConfig(r.globals.configPath); err != nil {
			return loadErr
		}
		fmt.Fprintf(r.options.Stderr, "warning: %v\nwarning: opening the configuration with %s\n", loadErr, editor)
	}

	words, err := process.SplitCommandLine(editor)
	if err != nil {
		return domain.FieldError(domain.ErrorCodeConfig, "cli.config", "editor", "must be an executable and optional arguments without shell operators")
	}
	if err := r.options.RunEditor(ctx, words[0], append(slices.Clone(words[1:]), path)); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return domain.ResourceError(domain.ErrorCodeDependency, "cli.config", words[0], "editor executable was not found in PATH", err)
		}
		return domain.ResourceError(domain.CodeOf(err), "cli.config", words[0], "run editor: "+err.Error(), err)
	}

	saved, err := r.options.LoadConfig(r.globals.configPath)
	if err != nil {
		return domain.NewError(domain.CodeOf(err), "cli.config", "the saved configuration does not load: "+err.Error(), err)
	}
	writeWarnings(r.options.Stderr, saved.Warnings)
	return nil
}
