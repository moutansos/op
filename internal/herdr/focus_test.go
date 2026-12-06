package herdr

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestIsPaneID(t *testing.T) {
	for id, want := range map[string]bool{
		"w3:p1":   true,
		"wN:p3":   true,
		"%12":     false,
		"w3":      false,
		"w:p1":    false,
		"w3:p":    false,
		"x3:p1":   false,
		"w3:p 1":  false,
		"w3:p1\n": false,
		"":        false,
	} {
		if got := IsPaneID(id); got != want {
			t.Errorf("IsPaneID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestFocusPaneFocusesAgent(t *testing.T) {
	var calls [][]string
	client := Client{RunCommand: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		calls = append(calls, args)
		return []byte(`{"result":{}}`), nil, nil
	}}
	if err := client.FocusPane(context.Background(), "w3:p1"); err != nil {
		t.Fatalf("FocusPane() error = %v", err)
	}
	want := [][]string{{"agent", "focus", "w3:p1"}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}

func TestFocusPaneFallsBackToWorkspace(t *testing.T) {
	var calls [][]string
	client := Client{RunCommand: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		calls = append(calls, args)
		if args[0] == "agent" {
			return []byte(`{"error":{"code":"not_found","message":"no agent in pane"}}`), nil, nil
		}
		return []byte(`{"result":{}}`), nil, nil
	}}
	if err := client.FocusPane(context.Background(), "w3:p2"); err != nil {
		t.Fatalf("FocusPane() error = %v", err)
	}
	want := [][]string{{"agent", "focus", "w3:p2"}, {"workspace", "focus", "w3"}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}

func TestFocusPaneReportsAgentErrorWhenWorkspaceFails(t *testing.T) {
	client := Client{RunCommand: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		return []byte(`{"error":{"code":"not_found","message":"missing ` + args[0] + `"}}`), nil, nil
	}}
	err := client.FocusPane(context.Background(), "w9:p1")
	if err == nil || !strings.Contains(err.Error(), "missing agent") {
		t.Fatalf("FocusPane() error = %v, want the agent focus error", err)
	}
}
