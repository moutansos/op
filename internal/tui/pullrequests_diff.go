package tui

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
)

var (
	diffAddedBackground   = lipgloss.AdaptiveColor{Light: "#E6FFEC", Dark: "#1B3A27"}
	diffRemovedBackground = lipgloss.AdaptiveColor{Light: "#FFEBE9", Dark: "#3F1D22"}
	diffHeaderBackground  = lipgloss.AdaptiveColor{Light: "#E8EEF6", Dark: "#24324A"}
	diffAddedStyle        = lipgloss.NewStyle().Background(diffAddedBackground)
	diffRemovedStyle      = lipgloss.NewStyle().Background(diffRemovedBackground)
	diffAddedSign         = lipgloss.NewStyle().Foreground(cleanColor).Background(diffAddedBackground).Bold(true)
	diffRemovedSign       = lipgloss.NewStyle().Foreground(errorColor).Background(diffRemovedBackground).Bold(true)
	diffAddedGutter       = lipgloss.NewStyle().Foreground(dimColor).Background(diffAddedBackground)
	diffRemovedGutter     = lipgloss.NewStyle().Foreground(dimColor).Background(diffRemovedBackground)
	diffFileHeaderStyle   = lipgloss.NewStyle().Bold(true).Background(diffHeaderBackground)
	diffHunkStyle         = lipgloss.NewStyle().Foreground(branchColor).Faint(true)
	addCountStyle         = lipgloss.NewStyle().Foreground(cleanColor)
	deleteCountStyle      = lipgloss.NewStyle().Foreground(errorColor)
)

type diffRowKind int

const (
	diffRowFile diffRowKind = iota
	diffRowLine
	diffRowGap
)

type diffRow struct {
	kind diffRowKind
	file int
	line pullrequest.DiffLine
}

// buildDiffRows flattens files into scrollable rows: a header per file, its
// lines, and a blank gap. starts holds each file header's row.
func buildDiffRows(files []pullrequest.DiffFile) (rows []diffRow, starts []int) {
	for index, file := range files {
		starts = append(starts, len(rows))
		rows = append(rows, diffRow{kind: diffRowFile, file: index})
		for _, line := range file.Lines {
			rows = append(rows, diffRow{kind: diffRowLine, file: index, line: line})
		}
		if len(file.Lines) == 0 {
			rows = append(rows, diffRow{kind: diffRowLine, file: index, line: pullrequest.DiffLine{Kind: pullrequest.DiffNote, Text: "No content changes."}})
		}
		rows = append(rows, diffRow{kind: diffRowGap, file: index})
	}
	return rows, starts
}

func currentDiffFile(starts []int, scroll int) int {
	current := 0
	for index, start := range starts {
		if start <= scroll {
			current = index
		}
	}
	return current
}

func diffStatusLetter(status pullrequest.DiffFileStatus) string {
	return diffStatusLetterOn(status, lipgloss.NewStyle())
}

// diffStatusLetterOn keeps base's background behind the letter, since each
// styled span ends with a reset.
func diffStatusLetterOn(status pullrequest.DiffFileStatus, base lipgloss.Style) string {
	style, letter := branchStyle.Copy().Bold(true), "M"
	switch status {
	case pullrequest.DiffCreated:
		style, letter = addCountStyle.Copy().Bold(true), "A"
	case pullrequest.DiffDeleted:
		style, letter = deleteCountStyle.Copy().Bold(true), "D"
	case pullrequest.DiffRenamed:
		style, letter = waitingStyle.Copy(), "R"
	}
	return style.Inherit(base).Render(letter)
}

func diffCounts(additions, deletions int) string {
	return diffCountsOn(additions, deletions, lipgloss.NewStyle())
}

func diffCountsOn(additions, deletions int, base lipgloss.Style) string {
	return addCountStyle.Copy().Inherit(base).Render(fmt.Sprintf("+%d", additions)) + base.Render(" ") + deleteCountStyle.Copy().Inherit(base).Render(fmt.Sprintf("−%d", deletions))
}

// truncateLeft keeps the end of a path, which names the file.
func truncateLeft(value string, width int) string {
	if width <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= width {
		return value
	}
	if width == 1 {
		return "…"
	}
	return "…" + string(runes[len(runes)-width+1:])
}

func expandTabs(value string) string {
	return strings.ReplaceAll(value, "\t", "    ")
}

// renderDiff draws the diff tab: a file list beside the diff on wide
// terminals, or the diff alone.
func (m pullRequestModel) renderDiff(state *prDiff, width, height int) []string {
	if len(state.files) == 0 {
		return []string{dimStyle.Render("  No changes.")}
	}
	current := currentDiffFile(state.starts, m.scroll)
	sidebarWidth := 0
	if width >= 100 && len(state.files) > 1 {
		sidebarWidth = min(44, width/3)
	}
	mainWidth := width
	if sidebarWidth > 0 {
		mainWidth = width - sidebarWidth - 1
	}
	main := make([]string, 0, height)
	for row := m.scroll; row < min(len(state.rows), m.scroll+height); row++ {
		if row == m.scroll && state.rows[row].kind != diffRowFile {
			// Keep the current file's header in view while scrolling it.
			main = append(main, renderDiffRow(state, diffRow{kind: diffRowFile, file: current}, mainWidth))
			continue
		}
		main = append(main, renderDiffRow(state, state.rows[row], mainWidth))
	}
	for len(main) < height {
		main = append(main, "")
	}
	if sidebarWidth == 0 {
		return main
	}
	sidebar := renderDiffSidebar(state.files, current, sidebarWidth, height)
	separator := dimStyle.Render("│")
	lines := make([]string, height)
	for index := range lines {
		lines[index] = sidebar[index] + separator + main[index]
	}
	return lines
}

func renderDiffSidebar(files []pullrequest.DiffFile, current, width, height int) []string {
	lines := []string{pad(titleStyle.Render(fmt.Sprintf(" Files (%d)", len(files))), width)}
	visible := max(1, height-1)
	offset := max(0, min(current-visible/2, len(files)-visible))
	for index := offset; index < min(len(files), offset+visible); index++ {
		file := files[index]
		counts := diffCounts(file.Additions, file.Deletions)
		available := max(1, width-4-lipgloss.Width(counts))
		row := " " + diffStatusLetter(file.Status) + " " + truncateLeft(file.Path, available)
		gap := max(1, width-lipgloss.Width(row)-lipgloss.Width(counts))
		row += strings.Repeat(" ", gap) + counts
		if index == current {
			row = selectorSelectedStyle.Copy().Width(width).Render(ansi.Strip(row))
		}
		lines = append(lines, lipgloss.NewStyle().Width(width).MaxWidth(width).Render(row))
	}
	for len(lines) < height {
		lines = append(lines, strings.Repeat(" ", width))
	}
	return lines
}

func renderDiffRow(state *prDiff, row diffRow, width int) string {
	file := state.files[row.file]
	switch row.kind {
	case diffRowGap:
		return ""
	case diffRowFile:
		name := file.Path
		if file.Status == pullrequest.DiffRenamed {
			name = file.OldPath + " → " + file.Path
		}
		base := diffFileHeaderStyle
		header := base.Render(" ") + diffStatusLetterOn(file.Status, base) + base.Render("  "+name+"  ") + diffCountsOn(file.Additions, file.Deletions, base)
		header = ansi.Truncate(header, width, "…")
		return header + base.Render(strings.Repeat(" ", max(0, width-lipgloss.Width(header))))
	}
	line := row.line
	gutter := func(number int) string {
		if number == 0 {
			return "     "
		}
		return fmt.Sprintf("%5d", number)
	}
	numbers := gutter(line.Old) + gutter(line.New) + " "
	text := expandTabs(line.Text)
	switch line.Kind {
	case pullrequest.DiffHunk:
		label := "  ⋯"
		if text != "" {
			label += " " + text
		}
		return diffHunkStyle.Render(ansi.Truncate(label, width, "…"))
	case pullrequest.DiffNote:
		return dimStyle.Render(ansi.Truncate(strings.Repeat(" ", 12)+text, width, "…"))
	case pullrequest.DiffAdded:
		body := ansi.Truncate(text, max(1, width-len(numbers)-2), "…")
		return diffAddedStyle.Copy().Width(width).Render(diffAddedGutter.Render(numbers) + diffAddedSign.Render("+ ") + diffAddedStyle.Render(body))
	case pullrequest.DiffRemoved:
		body := ansi.Truncate(text, max(1, width-len(numbers)-2), "…")
		return diffRemovedStyle.Copy().Width(width).Render(diffRemovedGutter.Render(numbers) + diffRemovedSign.Render("- ") + diffRemovedStyle.Render(body))
	default:
		return dimStyle.Render(numbers) + "  " + ansi.Truncate(text, max(1, width-len(numbers)-2), "…")
	}
}

type logKind int

const (
	logPlain logKind = iota
	logGroup
	logCommand
	logError
	logWarning
	logDim
)

type logLine struct {
	kind logKind
	text string
}

var logTimestamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z ?`)

var logErrorMarkers = []string{"--- FAIL", "FAIL\t", "panic:", "Error:", "error:", "ERROR", "fatal:", "FAILED", "Process completed with exit code"}

// parseLog removes timestamps and Actions markers from a job log and
// classifies lines for coloring. errors and groups index the error lines and
// the group (step) headings.
func parseLog(log string) (lines []logLine, errors, groups []int) {
	for _, raw := range strings.Split(strings.TrimRight(log, "\n"), "\n") {
		text := expandTabs(logTimestamp.ReplaceAllString(raw, ""))
		line := logLine{text: text}
		switch {
		case strings.HasPrefix(text, "##[endgroup]"), strings.HasPrefix(text, "::endgroup::"), strings.HasPrefix(text, "##[section]Finishing: "):
			continue
		case strings.HasPrefix(text, "##[group]"), strings.HasPrefix(text, "::group::"):
			line = logLine{kind: logGroup, text: "▸ " + strings.TrimPrefix(strings.TrimPrefix(text, "##[group]"), "::group::")}
		case strings.HasPrefix(text, "##[section]Starting: "):
			// Azure Pipelines starts each step with a section.
			line = logLine{kind: logGroup, text: "▸ " + strings.TrimPrefix(text, "##[section]Starting: ")}
		case strings.HasPrefix(text, "##[command]"):
			line = logLine{kind: logCommand, text: "$ " + strings.TrimPrefix(text, "##[command]")}
		case strings.HasPrefix(text, "##[error]"), strings.HasPrefix(text, "::error"):
			line = logLine{kind: logError, text: "✗ " + afterMarker(text)}
		case strings.HasPrefix(text, "##[warning]"), strings.HasPrefix(text, "::warning"):
			line = logLine{kind: logWarning, text: "! " + afterMarker(text)}
		case strings.HasPrefix(text, "##[debug]"), strings.HasPrefix(text, "##[notice]"), strings.HasPrefix(text, "##[section]"), strings.HasPrefix(text, "::debug::"):
			line = logLine{kind: logDim, text: afterMarker(text)}
		case strings.HasPrefix(text, "[command]"):
			line = logLine{kind: logCommand, text: "$ " + strings.TrimPrefix(text, "[command]")}
		case strings.HasPrefix(text, "::") && strings.Count(text, "::") >= 2:
			line = logLine{kind: logDim, text: text}
		default:
			for _, marker := range logErrorMarkers {
				if strings.Contains(text, marker) {
					line.kind = logError
					break
				}
			}
		}
		switch line.kind {
		case logError:
			errors = append(errors, len(lines))
		case logGroup:
			groups = append(groups, len(lines))
		}
		lines = append(lines, line)
	}
	if len(lines) == 1 && lines[0].text == "" {
		return nil, nil, nil
	}
	return lines, errors, groups
}

func afterMarker(text string) string {
	if strings.HasPrefix(text, "##[") {
		if end := strings.Index(text, "]"); end >= 0 {
			return text[end+1:]
		}
	}
	// ::error file=x,line=1::message
	if index := strings.Index(text[2:], "::"); index >= 0 {
		return text[index+4:]
	}
	return text
}

// initialLogScroll opens a failed job at its first error and any other job
// at the end, where the outcome is.
func initialLogScroll(state *prJob, height int) int {
	if len(state.errors) > 0 {
		return max(0, state.errors[0]-3)
	}
	return max(0, len(state.lines)-height)
}

// nextMarkScroll moves to the next or previous marked line (an error or a
// group heading), showing context lines above it.
func nextMarkScroll(marks []int, scroll, context int, forward bool) int {
	if forward {
		for _, line := range marks {
			if line-context > scroll {
				return line - context
			}
		}
	} else {
		for index := len(marks) - 1; index >= 0; index-- {
			if target := max(0, marks[index]-context); target < scroll {
				return target
			}
		}
	}
	return scroll
}

func renderLogLine(line logLine, number, gutterWidth, width int) string {
	gutter := dimStyle.Render(fmt.Sprintf("%*s ", gutterWidth, strconv.Itoa(number)))
	text := ansi.Truncate(line.text, max(1, width-gutterWidth-1), "…")
	switch line.kind {
	case logGroup:
		text = lipgloss.NewStyle().Bold(true).Render(text)
	case logCommand:
		text = branchStyle.Render(text)
	case logError:
		text = errorStyle.Copy().Bold(true).Render(text)
	case logWarning:
		text = waitingStyle.Render(text)
	case logDim:
		text = dimStyle.Render(text)
	}
	return gutter + text
}
