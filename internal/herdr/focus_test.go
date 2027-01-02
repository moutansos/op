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

// The layout is one tall pane beside two stacked ones, with p1 focused.
const testLayout = `{"result":{"layout":{"tab_id":"w3:t2","focused_pane_id":"w3:p1","panes":[
	{"pane_id":"w3:p1","rect":{"x":0,"y":0,"width":60,"height":40}},
	{"pane_id":"w3:p2","rect":{"x":60,"y":0,"width":60,"height":20}},
	{"pane_id":"w3:p3","rect":{"x":60,"y":20,"width":60,"height":20}}]}}}`

func TestFocusPaneWithoutAnAgent(t *testing.T) {
	for _, test := range []struct {
		name, pane string
		// reached is the pane Herdr focuses after each move.
		reached []string
		want    []string
		fails   bool
	}{
		{name: "already focused in its tab", pane: "w3:p1"},
		{name: "first move", pane: "w3:p3", reached: []string{"w3:p3"}, want: []string{"down w3:p2"}},
		{name: "second move", pane: "w3:p3", reached: []string{"w3:p2", "w3:p3"}, want: []string{"down w3:p2", "right w3:p1"}},
		{name: "never", pane: "w3:p3", reached: []string{"w3:p2", "w3:p2"}, want: []string{"down w3:p2", "right w3:p1"}, fails: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls, want []string
			client := Client{RunCommand: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
				calls = append(calls, strings.Join(args, " "))
				switch args[0] + " " + args[1] {
				case "agent focus":
					return []byte(`{"error":{"code":"agent_not_found","message":"no agent"}}`), nil, nil
				case "pane layout":
					return []byte(testLayout), nil, nil
				case "pane focus":
					next := test.reached[0]
					test.reached = test.reached[1:]
					return []byte(`{"result":{"focus":{"focused_pane_id":"` + next + `"}}}`), nil, nil
				}
				return []byte(`{"result":{}}`), nil, nil
			}}
			want = append(want, "agent focus "+test.pane, "pane layout --pane "+test.pane, "tab focus w3:t2")
			for _, move := range test.want {
				direction, from, _ := strings.Cut(move, " ")
				want = append(want, "pane focus --direction "+direction+" --pane "+from)
			}
			if err := client.FocusPane(t.Context(), test.pane); (err != nil) != test.fails {
				t.Fatalf("FocusPane() error = %v", err)
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("calls = %q, want %q", calls, want)
			}
		})
	}
}

func TestFocusPaneReportsAMissingPane(t *testing.T) {
	client := Client{RunCommand: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
		return []byte(`{"error":{"code":"pane_not_found","message":"missing ` + args[1] + `"}}`), nil, nil
	}}
	err := client.FocusPane(t.Context(), "w9:p1")
	if err == nil || !strings.Contains(err.Error(), "missing layout") {
		t.Fatalf("FocusPane() error = %v, want the layout error", err)
	}
}

func TestStepsToAcrossGaps(t *testing.T) {
	// What Herdr reports without pane borders.
	panes := []layoutPane{
		{"w1:p1", paneRect{0, 0, 59, 40}},
		{"w1:p2", paneRect{60, 0, 60, 19}},
		{"w1:p3", paneRect{60, 20, 60, 20}},
	}
	for pane, want := range map[string]string{"w1:p1": "left w1:p2", "w1:p2": "up w1:p3", "w1:p3": "down w1:p2"} {
		steps := stepsTo(pane, panes)
		if len(steps) != 2 || steps[0].direction+" "+steps[0].from != want {
			t.Errorf("stepsTo(%s) = %+v, want %s first", pane, steps, want)
		}
	}
}
