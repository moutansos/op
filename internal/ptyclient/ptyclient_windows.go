package ptyclient

import (
	"errors"
	"os/exec"
)

// Start is not supported: op.exe only passes commands on to op in WSL.
func Start(*exec.Cmd, int, int) (*Terminal, error) { return nil, errors.ErrUnsupported }

// Resize is not supported.
func (t *Terminal) Resize(int, int) error { return errors.ErrUnsupported }
