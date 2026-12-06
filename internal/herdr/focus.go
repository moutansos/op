package herdr

import (
	"context"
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

// FocusPane focuses paneID and its workspace in the attached Herdr client.
// Herdr only focuses a pane by ID when an agent runs in it, so any other pane
// falls back to focusing its workspace.
func (c Client) FocusPane(ctx context.Context, paneID string) error {
	err := c.call(ctx, nil, "agent", "focus", paneID)
	if err == nil || ctx.Err() != nil || Unavailable(err) {
		return err
	}
	if focusErr := c.Focus(ctx, WorkspaceOfPane(paneID)); focusErr != nil {
		return err
	}
	return nil
}
