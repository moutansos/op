package tmux

import (
	"slices"
	"testing"
)

func TestTerminalEnvironment(t *testing.T) {
	got := terminalEnvironment([]string{"HOME=/home/me", "TMUX=/tmp/x,1,0", "TMUX_PANE=%1", "TERM=dumb", "OP_API_TOKEN=secret"})
	if want := []string{"HOME=/home/me", "TERM=xterm-256color", "COLORTERM=truecolor"}; !slices.Equal(got, want) {
		t.Fatalf("environment = %q", got)
	}
}
