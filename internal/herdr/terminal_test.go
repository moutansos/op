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
	for shared, want := range map[string]string{
		"":                                     "WSLENV=HERDR_ENV",
		"WSLENV=":                              "WSLENV=HERDR_ENV",
		"WSLENV=HERDR_ENV/u:HERDR_PANE_ID:P/p": "WSLENV=HERDR_PANE_ID:P/p:HERDR_ENV",
	} {
		got := terminalEnvironment([]string{"HERDR_ENV=1", "HERDR_SOCKET_PATH=/s", "OP_API_TOKEN=secret", shared})
		if !slices.Contains(got, want) || !slices.Contains(got, "HERDR_ENV=0") || !slices.Contains(got, "HERDR_SOCKET_PATH=/s") ||
			slices.Contains(got, "HERDR_ENV=1") || slices.Contains(got, "OP_API_TOKEN=secret") {
			t.Errorf("%q: environment = %q", shared, got)
		}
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
