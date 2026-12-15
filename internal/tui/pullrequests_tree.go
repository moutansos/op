package tui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
)

const maxDiffSidebarWidth = 44

type diffTree struct {
	rows           []diffTreeRow
	fileRows       []int // diff file index to sidebar row, excluding the title
	maxCountsWidth int
}

type diffTreeRow struct {
	prefix string
	name   string
	file   int // -1 for a directory
}

// Keep siblings in first-seen order. Files from the same directory need not
// be adjacent in the patch, so the tree has its own order for display only.
func buildDiffTree(files []pullrequest.DiffFile) diffTree {
	type node struct {
		name     string
		file     int
		dirs     map[string]*node
		children []*node
	}
	root := &node{dirs: make(map[string]*node)}
	tree := diffTree{fileRows: make([]int, len(files))}
	for index, file := range files {
		// Two signs and a space separate the counts in "+N −N".
		countsWidth := len(strconv.Itoa(file.Additions)) + len(strconv.Itoa(file.Deletions)) + 3
		tree.maxCountsWidth = max(tree.maxCountsWidth, countsWidth)
		parent := root
		path := file.Path
		for {
			name, rest, found := strings.Cut(path, "/")
			if !found {
				parent.children = append(parent.children, &node{name: name, file: index})
				break
			}
			dir := parent.dirs[name]
			if dir == nil {
				dir = &node{name: name, file: -1, dirs: make(map[string]*node)}
				parent.dirs[name] = dir
				parent.children = append(parent.children, dir)
			}
			parent, path = dir, rest
		}
	}

	var walk func(*node, string)
	walk = func(parent *node, prefix string) {
		for i, child := range parent.children {
			branch, trunk := treeBranch(i == len(parent.children)-1)
			if child.file >= 0 {
				tree.fileRows[child.file] = len(tree.rows)
			}
			tree.rows = append(tree.rows, diffTreeRow{prefix + branch, diffPathLabel(child.name), child.file})
			if child.file < 0 {
				walk(child, truncateLeft(prefix+trunk, maxDiffSidebarWidth))
			}
		}
	}
	walk(root, " ")
	return tree
}

func renderDiffSidebar(state *prDiff, current, width, height int) []string {
	lines := []string{pad(titleStyle.Render(fmt.Sprintf(" Files (%d)", len(state.files))), width)}
	visible := max(0, height-1)
	rows := state.tree.rows
	selected := state.tree.fileRows[current]
	offset := max(0, min(selected-visible/2, len(rows)-visible))
	// Use one indentation limit for the whole tree so siblings line up even
	// with different counts. Reserve the status, spacing and six name cells.
	indent := min(width/2, width-state.tree.maxCountsWidth-3-6)
	for _, row := range rows[offset:min(len(rows), offset+visible)] {
		prefix := dimStyle.Render(truncateLeft(row.prefix, indent))
		if row.file < 0 {
			lines = append(lines, pad(prefix+branchStyle.Render(row.name+"/"), width))
			continue
		}
		file := state.files[row.file]
		counts := diffCounts(file.Additions, file.Deletions)
		available := width - lipgloss.Width(counts) - lipgloss.Width(prefix) - 3
		line := joinSides(prefix+diffStatusLetter(file.Status)+" "+truncateLeft(row.name, available), counts, width)
		if row.file == current {
			line = selectorSelectedStyle.Render(ansi.Strip(line))
		}
		lines = append(lines, line)
	}
	for len(lines) < height {
		lines = append(lines, strings.Repeat(" ", width))
	}
	return lines
}
