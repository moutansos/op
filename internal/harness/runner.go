package harness

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Command is one program to run. Env entries are added to op's environment.
type Command struct {
	Path string
	Args []string
	Dir  string
	Env  []string
}

type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner runs a program to completion. Tests replace it.
type Runner interface {
	Run(context.Context, Command) (Result, error)
}

// ExecRunner runs programs with os/exec.
type ExecRunner struct{}

const maxOutput = 8 << 20

type cappedBuffer struct {
	bytes.Buffer
	over bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxOutput {
		b.over = true
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// scrubbedEnv holds op's own credentials. A tmux server or OpenCode service
// that a run starts keeps the environment it was started with, and every
// agent under it would see them.
var scrubbedEnv = []string{"OP_API_TOKEN", "OP_PARENT_TOKEN"}

func environment(extra []string) []string {
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !slices.Contains(scrubbedEnv, name) {
			env = append(env, entry)
		}
	}
	return append(env, extra...)
}

func (ExecRunner) Run(ctx context.Context, command Command) (Result, error) {
	cmd := exec.CommandContext(ctx, command.Path, command.Args...)
	cmd.Dir = command.Dir
	cmd.Env = environment(command.Env)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr cappedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	result := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if stdout.over {
		return result, fmt.Errorf("%s: output is over %d bytes", command.Path, maxOutput)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, fmt.Errorf("%s: %w", command.Path, ctxErr)
		}
		return result, commandError(command, result, err)
	}
	return result, nil
}

func commandError(command Command, result Result, err error) error {
	detail := strings.TrimSpace(result.Stderr)
	if detail == "" {
		detail = strings.TrimSpace(result.Stdout)
	}
	if len(detail) > 400 {
		detail = detail[len(detail)-400:]
	}
	name := command.Path
	if len(command.Args) > 0 {
		name += " " + command.Args[0]
	}
	if detail == "" {
		return fmt.Errorf("%s: %w", name, err)
	}
	return fmt.Errorf("%s: %w: %s", name, err, detail)
}
