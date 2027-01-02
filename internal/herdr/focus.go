package herdr

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
)

// IsPaneID reports whether id has the shape of a Herdr pane ID, such as
// "w3:p1": a workspace ID and a pane ID joined by a colon.
func IsPaneID(id string) bool {
	workspace, pane, ok := strings.Cut(id, ":")
	if !ok || len(workspace) < 2 || workspace[0] != 'w' || len(pane) < 2 || pane[0] != 'p' {
		return false
	}
	return strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

// WorkspaceOfPane returns the workspace part of a Herdr pane ID.
func WorkspaceOfPane(paneID string) string {
	workspace, _, _ := strings.Cut(paneID, ":")
	return workspace
}

type paneRect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

type layoutPane struct {
	ID   string   `json:"pane_id"`
	Rect paneRect `json:"rect"`
}

// FocusPane focuses paneID, its tab, and its workspace in Herdr's clients.
// Herdr only focuses a pane by ID when an agent runs in it. Any other pane is
// reached by focusing its tab, then moving to it from a pane beside it.
func (c Client) FocusPane(ctx context.Context, paneID string) error {
	agentErr := c.call(ctx, nil, "agent", "focus", paneID)
	if agentErr == nil || ctx.Err() != nil || Unavailable(agentErr) {
		return agentErr
	}
	var decoded struct {
		Layout struct {
			TabID   string       `json:"tab_id"`
			Focused string       `json:"focused_pane_id"`
			Panes   []layoutPane `json:"panes"`
		} `json:"layout"`
	}
	if err := c.call(ctx, &decoded, "pane", "layout", "--pane", paneID); err != nil {
		return err
	}
	layout := decoded.Layout
	if err := c.call(ctx, nil, "tab", "focus", layout.TabID); err != nil {
		return err
	}
	if layout.Focused == paneID {
		return nil
	}
	for _, step := range stepsTo(paneID, layout.Panes) {
		var moved struct {
			Focus struct {
				Focused string `json:"focused_pane_id"`
			} `json:"focus"`
		}
		if err := c.call(ctx, &moved, "pane", "focus", "--direction", step.direction, "--pane", step.from); err != nil {
			return err
		}
		if moved.Focus.Focused == paneID {
			return nil
		}
	}
	return errors.New("herdr did not focus the pane")
}

type focusStep struct {
	from, direction string
	// share is how much of the edge of from touches the target.
	share float64
}

// stepsTo lists the moves that could lead to paneID from a pane beside it, most
// likely first.
func stepsTo(paneID string, panes []layoutPane) []focusStep {
	index := slices.IndexFunc(panes, func(pane layoutPane) bool { return pane.ID == paneID })
	if index < 0 {
		return nil
	}
	to := panes[index].Rect
	var steps []focusStep
	for _, pane := range panes {
		from := pane.Rect
		rows := overlap(from.Y, from.Height, to.Y, to.Height)
		columns := overlap(from.X, from.Width, to.X, to.Width)
		switch {
		case rows > 0 && beside(from.X+from.Width, to.X):
			steps = append(steps, focusStep{pane.ID, "right", float64(rows) / float64(from.Height)})
		case rows > 0 && beside(to.X+to.Width, from.X):
			steps = append(steps, focusStep{pane.ID, "left", float64(rows) / float64(from.Height)})
		case columns > 0 && beside(from.Y+from.Height, to.Y):
			steps = append(steps, focusStep{pane.ID, "down", float64(columns) / float64(from.Width)})
		case columns > 0 && beside(to.Y+to.Height, from.Y):
			steps = append(steps, focusStep{pane.ID, "up", float64(columns) / float64(from.Width)})
		}
	}
	slices.SortStableFunc(steps, func(a, b focusStep) int { return cmp.Compare(b.share, a.share) })
	return steps
}

// beside reports whether a pane that ends at end is next to one that starts at
// start. Without pane borders, Herdr can leave a gap of one cell.
func beside(end, start int) bool {
	return start == end || start == end+1
}

func overlap(a, aLength, b, bLength int) int {
	return min(a+aLength, b+bLength) - max(a, b)
}
