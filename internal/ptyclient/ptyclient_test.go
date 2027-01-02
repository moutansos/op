package ptyclient

import (
	"slices"
	"testing"
)

func TestEnvironment(t *testing.T) {
	got := Environment([]string{"HOME=/home/me", "TMUX=/tmp/x,1,0", "TMUX_PANE=%1", "TERM=dumb", "OP_API_TOKEN=secret"}, "TMUX", "TMUX_PANE")
	if want := []string{"HOME=/home/me", "TERM=xterm-256color", "COLORTERM=truecolor"}; !slices.Equal(got, want) {
		t.Fatalf("environment = %q", got)
	}
}
