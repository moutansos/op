package herdr

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/domain"
)

func TestTerminalEnvironment(t *testing.T) {
	const hidden = "OP_API_TOKEN:TMUX:TMUX_PANE:HERDR_ENV"
	for shared, want := range map[string]string{
		"":        "WSLENV=" + hidden,
		"WSLENV=": "WSLENV=" + hidden,
		"WSLENV=OP_API_TOKEN/u:HERDR_ENV/u:TMUX/w:HERDR_PANE_ID:P/p": "WSLENV=HERDR_PANE_ID:P/p:" + hidden,
	} {
		got := terminalEnvironment([]string{"HERDR_ENV=1", "HERDR_SOCKET_PATH=/s", "OP_API_TOKEN=secret", "TMUX=/t,1,0", shared})
		for _, entry := range []string{want, "HERDR_ENV=0", "HERDR_SOCKET_PATH=/s"} {
			if !slices.Contains(got, entry) {
				t.Errorf("%q: environment = %q, want %q", shared, got, entry)
			}
		}
		for _, entry := range []string{"HERDR_ENV=1", "OP_API_TOKEN=secret", "TMUX=/t,1,0"} {
			if slices.Contains(got, entry) {
				t.Errorf("%q: environment has %q", shared, entry)
			}
		}
	}
}

// A pane can close between finding and focusing it.
func TestSelectPaneThatCloses(t *testing.T) {
	session := Session{Client: Client{RunCommand: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		if args[1] == "get" {
			return []byte(`{"result":{"pane":{"pane_id":"w1:p1"}}}`), nil, nil
		}
		return []byte(`{"error":{"code":"pane_not_found","message":"pane w1:p1 not found"}}`), nil, nil
	}}}
	if _, err := session.SelectPane(t.Context(), "w1:p1"); domain.CodeOf(err) != domain.ErrorCodeNotFound {
		t.Fatalf("SelectPane() error = %v", err)
	}
}

func TestSelectPaneRejectsAMissingPane(t *testing.T) {
	for response, want := range map[string]domain.ErrorCode{
		`{"error":{"code":"pane_not_found","message":"pane w1:p9 not found"}}`: domain.ErrorCodeNotFound,
		`{"error":{"code":"server_not_running","message":"no server"}}`:        domain.ErrorCodeDependency,
		`{"result":{"pane":{"pane_id":"w1:p1"}}}`:                              domain.ErrorCodeNotFound,
	} {
		var calls []string
		session := Session{Client: Client{RunCommand: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			calls = append(calls, strings.Join(args, " "))
			if strings.Contains(response, "error") {
				return nil, []byte(response + "\n"), errors.New("exit status 1")
			}
			return []byte(response), nil, nil
		}}}
		_, err := session.SelectPane(t.Context(), "w1:p9")
		if domain.CodeOf(err) != want || len(calls) != 1 || calls[0] != "pane get w1:p9" {
			t.Errorf("%s: %v after %q", response, err, calls)
		}
	}
}
