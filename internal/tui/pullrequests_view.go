package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
)

var (
	prBadgeStyle    = lipgloss.NewStyle().Bold(true).Padding(0, 1).Foreground(selectorSelectedText)
	prAppBadge      = prBadgeStyle.Copy().Background(accentColor)
	prOpenBadge     = prBadgeStyle.Copy().Background(cleanColor)
	prDraftBadge    = prBadgeStyle.Copy().Background(dimColor)
	prForkBadge     = prBadgeStyle.Copy().Background(branchColor)
	prTabActive     = lipgloss.NewStyle().Bold(true).Padding(0, 1).Foreground(selectorSelectedText).Background(accentColor)
	prTabInactive   = lipgloss.NewStyle().Padding(0, 1).Foreground(dimColor)
	prKeyStyle      = lipgloss.NewStyle().Bold(true).Foreground(accentColor)
	prLabelStyle    = lipgloss.NewStyle().Foreground(dimColor).Width(9)
	prBoldStyle     = lipgloss.NewStyle().Bold(true)
	prHeadingStyle  = lipgloss.NewStyle().Bold(true).Foreground(accentColor)
	prCodeStyle     = lipgloss.NewStyle().Foreground(branchColor)
	prQuoteStyle    = lipgloss.NewStyle().Foreground(dimColor).Italic(true)
	prCurrentMarker = lipgloss.NewStyle().Bold(true).Foreground(accentColor).Render("●")
)

func checkIcon(state pullrequest.CheckState) string {
	switch state {
	case pullrequest.CheckPass:
		return workingStyle.Copy().Bold(true).Render("✓")
	case pullrequest.CheckFail:
		return errorStyle.Copy().Bold(true).Render("✗")
	case pullrequest.CheckPending:
		return waitingStyle.Render("●")
	case pullrequest.CheckNeutral:
		return waitingStyle.Render("!")
	case pullrequest.CheckCancelled:
		return dimStyle.Render("⊘")
	default:
		return dimStyle.Render("○")
	}
}

// checkCounts renders a compact "✗1 ●2 ✓5" summary.
func checkCounts(summary pullrequest.Checks) string {
	var parts []string
	if summary.Failed > 0 {
		parts = append(parts, checkIcon(pullrequest.CheckFail)+errorStyle.Render(fmt.Sprint(summary.Failed)))
	}
	if summary.Pending > 0 {
		parts = append(parts, checkIcon(pullrequest.CheckPending)+waitingStyle.Render(fmt.Sprint(summary.Pending)))
	}
	if summary.Passed > 0 {
		parts = append(parts, checkIcon(pullrequest.CheckPass)+workingStyle.Render(fmt.Sprint(summary.Passed)))
	}
	return strings.Join(parts, " ")
}

func checksSummary(checks pullrequest.Checks) string {
	if checks.Total() == 0 {
		return ""
	}
	var parts []string
	if checks.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", checks.Failed))
	}
	if checks.Pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", checks.Pending))
	}
	if checks.Passed > 0 {
		parts = append(parts, fmt.Sprintf("%d passed", checks.Passed))
	}
	return strings.Join(parts, ", ")
}

func relativeTime(then, now time.Time) string {
	elapsed := now.Sub(then)
	switch {
	case elapsed < time.Minute:
		return "just now"
	case elapsed < time.Hour:
		return fmt.Sprintf("%dm ago", int(elapsed/time.Minute))
	case elapsed < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(elapsed/time.Hour))
	default:
		return fmt.Sprintf("%dd ago", int(elapsed/(24*time.Hour)))
	}
}

func shortDuration(duration time.Duration) string {
	switch {
	case duration <= 0:
		return ""
	case duration < time.Minute:
		return fmt.Sprintf("%ds", int(duration.Seconds()))
	case duration < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(duration.Minutes()), int(duration.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(duration.Hours()), int(duration.Minutes())%60)
	}
}

// pad fits a styled string to exactly width cells.
func pad(value string, width int) string {
	value = ansi.Truncate(value, width, "…")
	return value + strings.Repeat(" ", max(0, width-lipgloss.Width(value)))
}

func joinSides(left, right string, width int) string {
	if right == "" {
		return ansi.Truncate(left, width, "…")
	}
	left = ansi.Truncate(left, max(1, width-lipgloss.Width(right)-1), "…")
	return left + strings.Repeat(" ", max(1, width-lipgloss.Width(left)-lipgloss.Width(right))) + right
}

func (m pullRequestModel) View() string {
	width, height := max(1, m.width), max(1, m.height)
	top, bottom := m.topLines(width), m.bottomLines(width)
	bodyHeight := max(1, height-len(top)-len(bottom))
	body := m.bodyLines(width, bodyHeight)
	if len(body) > bodyHeight {
		body = body[:bodyHeight]
	}
	for len(body) < bodyHeight {
		body = append(body, "")
	}
	lines := append(append(top, body...), bottom...)
	if len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	return strings.Join(lines, "\n")
}

func (m pullRequestModel) bodyHeight() int {
	width := max(1, m.width)
	return max(1, m.height-len(m.topLines(width))-len(m.bottomLines(width)))
}

func (m pullRequestModel) topLines(width int) []string {
	workspace := m.snapshot.Workspace
	left := prAppBadge.Render("Pull Requests")
	if workspace.Repo != "" {
		forge := "GitHub"
		switch workspace.Forge {
		case pullrequest.ForgeGitea:
			forge = "Gitea"
		case pullrequest.ForgeAzureDevOps:
			forge = "Azure DevOps"
		}
		left += "  " + prBoldStyle.Render(workspace.Repo) + dimStyle.Render(" · "+forge)
		if workspace.Branch != "" {
			left += dimStyle.Render(" · on ") + branchStyle.Render(workspace.Branch)
		}
	}
	right := ""
	if m.loading && m.loaded {
		right = dimStyle.Render("refreshing…")
	}
	lines := []string{joinSides(left, right, width), dimStyle.Render(strings.Repeat("─", width))}
	if m.screen == prListScreen {
		return lines
	}
	pull, ok := m.viewed()
	if !ok {
		return lines
	}
	lines = append(lines, ansi.Truncate(prHeadingStyle.Render(m.ref(pull.Number))+" "+prBoldStyle.Render(pull.Title), width, "…"))
	lines = append(lines, ansi.Truncate(m.pullMeta(pull), width, "…"))
	if m.screen == prJobScreen {
		lines = append(lines, m.jobHeader(width)...)
	} else {
		lines = append(lines, m.tabsLine(pull, width))
	}
	return append(lines, dimStyle.Render(strings.Repeat("─", width)))
}

func (m pullRequestModel) pullMeta(pull pullrequest.PullRequest) string {
	var badges []string
	if pull.Draft {
		badges = append(badges, prDraftBadge.Render("DRAFT"))
	} else {
		badges = append(badges, prOpenBadge.Render(strings.ToUpper(pull.State)))
	}
	if pull.CrossRepository {
		badges = append(badges, prForkBadge.Render("FORK"))
	}
	meta := []string{}
	if pull.Author != "" {
		meta = append(meta, dimStyle.Render(pull.Author))
	}
	if !pull.UpdatedAt.IsZero() {
		meta = append(meta, dimStyle.Render("updated "+relativeTime(pull.UpdatedAt, time.Now())))
	}
	meta = append(meta, branchStyle.Render(pull.HeadBranch)+dimStyle.Render(" → ")+branchStyle.Render(pull.BaseBranch))
	additions, deletions, files := pull.Additions, pull.Deletions, pull.ChangedFiles
	if state := m.diffs[pull.Number]; state != nil && state.loaded && state.err == nil && state.head == pull.HeadCommit {
		additions, deletions, files = 0, 0, len(state.files)
		for _, file := range state.files {
			additions += file.Additions
			deletions += file.Deletions
		}
	}
	if files > 0 {
		meta = append(meta, diffCounts(additions, deletions)+dimStyle.Render(fmt.Sprintf(" in %d files", files)))
	}
	return strings.Join(badges, " ") + "  " + strings.Join(meta, dimStyle.Render(" · "))
}

// pullChecks is the best known check summary: loaded checks, else the list's.
func (m pullRequestModel) pullChecks(pull pullrequest.PullRequest) (pullrequest.Checks, bool) {
	if state := m.checks[pull.Number]; state != nil && state.loaded && state.err == nil && state.head == pull.HeadCommit && len(state.checks) > 0 {
		return pullrequest.Summarize(state.checks), true
	}
	return pull.Checks, pull.Checks.Total() > 0
}

func (m pullRequestModel) tabsLine(pull pullrequest.PullRequest, width int) string {
	labels := []string{"1 Overview", "2 Checks", "3 Diff"}
	if summary, ok := m.pullChecks(pull); ok && summary.Total() > 0 {
		labels[1] += " " + ansi.Strip(checkCounts(summary))
	}
	if state := m.diffs[pull.Number]; state != nil && state.loaded && state.err == nil {
		labels[2] += fmt.Sprintf(" %d", len(state.files))
	}
	var tabs []string
	for index, label := range labels {
		if prTab(index) == m.tab {
			tabs = append(tabs, prTabActive.Render(label))
		} else {
			tabs = append(tabs, prTabInactive.Render(label))
		}
	}
	return ansi.Truncate(strings.Join(tabs, " "), width, "…")
}

func (m pullRequestModel) jobHeader(width int) []string {
	check := m.jobCheck
	crumb := dimStyle.Render("Checks › ") + checkIcon(check.State) + " " + prBoldStyle.Render(check.Name)
	var details []string
	if check.Workflow != "" {
		details = append(details, check.Workflow)
	}
	if duration := shortDuration(check.Duration()); duration != "" {
		details = append(details, duration)
	}
	if len(details) > 0 {
		crumb += dimStyle.Render(" · " + strings.Join(details, " · "))
	}
	lines := []string{ansi.Truncate(crumb, width, "…")}
	state := m.jobs[check.JobKey()]
	if state == nil || !state.loaded || len(state.job.Steps) == 0 {
		return lines
	}
	return append(lines, jobSteps(state.job, width)...)
}

func jobSteps(job pullrequest.Job, width int) []string {
	// Steps wrap as chips onto at most three lines.
	var current strings.Builder
	var steps []string
	for _, step := range job.Steps {
		chip := checkIcon(step.State) + " " + step.Name
		if step.State == pullrequest.CheckFail {
			chip = checkIcon(step.State) + " " + errorStyle.Copy().Bold(true).Render(step.Name)
		}
		if current.Len() > 0 && lipgloss.Width(current.String())+lipgloss.Width(chip)+3 > width {
			steps = append(steps, current.String())
			current.Reset()
		}
		if current.Len() > 0 {
			current.WriteString(dimStyle.Render("  "))
		}
		current.WriteString(chip)
	}
	if current.Len() > 0 {
		steps = append(steps, current.String())
	}
	if len(steps) > 3 {
		steps = append(steps[:2], ansi.Truncate(steps[2], max(1, width-2), "…")+dimStyle.Render(" …"))
		steps = steps[:3]
	}
	return steps
}

func (m pullRequestModel) bodyLines(width, height int) []string {
	if !m.loaded {
		if m.loading {
			return []string{"", dimStyle.Render("  Loading pull requests…")}
		}
		return nil
	}
	switch m.screen {
	case prJobScreen:
		return m.jobLines(width, height)
	case prDetailScreen:
		switch m.tab {
		case prChecksTab:
			return m.checkLines(width, height)
		case prDiffTab:
			state := m.diffs[m.detail]
			switch {
			case state == nil || (state.loading && !state.loaded):
				return []string{"", dimStyle.Render("  Loading diff…")}
			case state.err != nil && len(state.rows) == 0:
				return []string{"", errorStyle.Render("  " + state.err.Error())}
			}
			return m.renderDiff(state, width, height)
		default:
			lines := m.overviewLines(width)
			start := max(0, min(m.scroll, len(lines)))
			return lines[start:min(len(lines), start+height)]
		}
	}
	return m.listLines(width, height)
}

func (m pullRequestModel) listLines(width, height int) []string {
	pulls := m.snapshot.PullRequests
	if len(pulls) == 0 {
		return []string{"", dimStyle.Render("  No open pull requests.")}
	}
	var lines []string
	if branch := m.snapshot.Workspace.Branch; branch != "" && m.snapshot.Current < 0 {
		lines = append(lines, dimStyle.Render(truncate("  No open pull request for "+branch+".", width)), "")
	}
	// Right-hand columns are aligned across rows and dropped when narrow.
	now := time.Now()
	checks := make([]string, len(pulls))
	branches := make([]string, len(pulls))
	authors := make([]string, len(pulls))
	checksWidth, branchWidth, authorWidth := 0, 0, 0
	for index, pull := range pulls {
		summary, _ := m.pullChecks(pull)
		checks[index] = checkCounts(summary)
		branches[index] = branchStyle.Render(truncateLeft(pull.HeadBranch, 28)) + dimStyle.Render(" → ") + branchStyle.Render(pull.BaseBranch)
		authors[index] = pull.Author
		if !pull.UpdatedAt.IsZero() {
			authors[index] += " · " + relativeTime(pull.UpdatedAt, now)
		}
		authors[index] = dimStyle.Render(authors[index])
		checksWidth = max(checksWidth, lipgloss.Width(checks[index]))
		branchWidth = max(branchWidth, lipgloss.Width(branches[index]))
		authorWidth = max(authorWidth, lipgloss.Width(authors[index]))
	}
	const numberWidth, titleMinimum = 9, 24
	rightWidth := func(columns ...int) int {
		total := 0
		for _, column := range columns {
			if column > 0 {
				total += column + 3
			}
		}
		return total
	}
	if width-numberWidth-titleMinimum < rightWidth(checksWidth, branchWidth, authorWidth) {
		authorWidth = 0
	}
	if width-numberWidth-titleMinimum < rightWidth(checksWidth, branchWidth, authorWidth) {
		branchWidth = 0
	}
	titleWidth := max(8, width-numberWidth-rightWidth(checksWidth, branchWidth, authorWidth))

	visible := max(1, height-len(lines))
	offset := max(0, min(m.cursor-visible+1, len(pulls)-visible))
	for index := offset; index < min(len(pulls), offset+visible); index++ {
		pull := pulls[index]
		marker := "  "
		if index == m.snapshot.Current {
			marker = prCurrentMarker + " "
		}
		title := pull.Title
		if pull.Draft {
			title = dimStyle.Render("[draft] " + title)
		}
		row := marker + prHeadingStyle.Render(fmt.Sprintf("%-7s", m.ref(pull.Number))) + pad(title, titleWidth)
		for _, column := range []struct {
			value string
			width int
		}{{checks[index], checksWidth}, {branches[index], branchWidth}, {authors[index], authorWidth}} {
			if column.width > 0 {
				row += "   " + pad(column.value, column.width)
			}
		}
		row = ansi.Truncate(row, width, "…")
		if index == m.cursor {
			row = selectorSelectedStyle.Copy().Width(width).Render(ansi.Strip(row))
		}
		lines = append(lines, row)
	}
	return lines
}

func (m pullRequestModel) overviewLines(width int) []string {
	pull, ok := m.viewed()
	if !ok {
		return nil
	}
	lines := []string{""}
	field := func(label, value string) {
		lines = append(lines, ansi.Truncate("  "+prLabelStyle.Render(label)+value, width, "…"))
	}
	state := m.checks[pull.Number]
	switch summary, known := m.pullChecks(pull); {
	case known && summary.Total() > 0:
		field("Checks", checkCounts(summary)+dimStyle.Render("  "+checksSummary(summary)))
		if state != nil && state.loaded {
			shown := 0
			for _, check := range state.checks {
				// Required failures are listed under Required.
				if check.State == pullrequest.CheckFail && !check.Required && shown < 3 {
					field("", checkIcon(check.State)+" "+check.Name)
					shown++
				}
			}
		}
	case state != nil && state.loading:
		field("Checks", dimStyle.Render("loading…"))
	case state != nil && state.err != nil:
		field("Checks", errorStyle.Render(state.err.Error()))
	default:
		field("Checks", dimStyle.Render("none reported"))
	}
	if pull.RequiredChecks && state != nil && state.loaded && state.head == pull.HeadCommit {
		required, blocking := 0, pullrequest.Blocking(state.checks)
		for _, check := range state.checks {
			if check.Required {
				required++
			}
		}
		switch {
		case len(blocking) > 0:
			field("Required", errorStyle.Render(fmt.Sprintf("%d of %d not passing; can't be completed yet", len(blocking), required)))
			for index, check := range blocking {
				if index == 5 {
					field("", dimStyle.Render(fmt.Sprintf("… and %d more", len(blocking)-index)))
					break
				}
				field("", checkIcon(check.State)+" "+check.Blocker())
			}
		case required > 0:
			field("Required", workingStyle.Render(fmt.Sprintf("all %d passing", required)))
		}
	}
	if pull.ReviewDecision != "" {
		style := dimStyle
		switch pull.ReviewDecision {
		case "approved", "approved with suggestions":
			style = workingStyle
		case "changes requested", "rejected":
			style = errorStyle
		case "waiting for author":
			style = waitingStyle
		}
		field("Review", style.Render(pull.ReviewDecision))
	}
	if pull.Mergeable != "" {
		style := workingStyle
		switch pull.Mergeable {
		case "conflicts", "not mergeable", "rejected by policy", "merge failed":
			style = errorStyle
		case "unknown", "checking":
			style = dimStyle
		}
		field("Merge", style.Render(pull.Mergeable))
	}
	if pull.URL != "" {
		field("Link", dimStyle.Render(pull.URL))
	}
	lines = append(lines, "")
	body := strings.TrimSpace(pull.Body)
	if body == "" {
		return append(lines, dimStyle.Render("  No description provided."))
	}
	return append(lines, markdownLines(body, max(10, width-4))...)
}

// markdownLines styles the common parts of descriptions and comments:
// headings, lists, task boxes, quotes, code, and bold text.
func markdownLines(body string, width int) []string {
	var lines []string
	inCode := false
	wrap := func(text, indent string) {
		wrapped := lipgloss.NewStyle().Width(max(1, width-lipgloss.Width(indent))).Render(text)
		for index, line := range strings.Split(wrapped, "\n") {
			prefix := indent
			if index > 0 {
				prefix = strings.Repeat(" ", lipgloss.Width(indent))
			}
			lines = append(lines, "  "+prefix+strings.TrimRight(line, " "))
		}
	}
	for _, raw := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			lines = append(lines, "  "+dimStyle.Render("│ ")+prCodeStyle.Render(ansi.Truncate(expandTabs(raw), max(1, width-2), "…")))
			continue
		}
		indent := strings.Repeat(" ", min(8, len(raw)-len(strings.TrimLeft(raw, " "))))
		// A leading issue reference such as #17 is not a Markdown heading.
		afterHashes := strings.TrimLeft(trimmed, "#")
		hashes := len(trimmed) - len(afterHashes)
		switch {
		case trimmed == "":
			lines = append(lines, "")
		case hashes >= 1 && hashes <= 6 && (strings.HasPrefix(afterHashes, " ") || strings.HasPrefix(afterHashes, "\t")):
			wrap(prHeadingStyle.Render(strings.TrimSpace(afterHashes)), indent)
		case strings.HasPrefix(trimmed, "- [x] "), strings.HasPrefix(trimmed, "- [X] "), strings.HasPrefix(trimmed, "* [x] "):
			wrap(inlineMarkdown(trimmed[6:]), indent+workingStyle.Render("✓ "))
		case strings.HasPrefix(trimmed, "- [ ] "), strings.HasPrefix(trimmed, "* [ ] "):
			wrap(inlineMarkdown(trimmed[6:]), indent+dimStyle.Render("☐ "))
		case strings.HasPrefix(trimmed, "- "), strings.HasPrefix(trimmed, "* "):
			wrap(inlineMarkdown(trimmed[2:]), indent+prKeyStyle.Render("• "))
		case strings.HasPrefix(trimmed, ">"):
			wrap(prQuoteStyle.Render(strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))), dimStyle.Render("▎ "))
		default:
			wrap(inlineMarkdown(trimmed), indent)
		}
	}
	return lines
}

// inlineMarkdown styles `code` and **bold** spans.
func inlineMarkdown(text string) string {
	var out strings.Builder
	for {
		tick := strings.Index(text, "`")
		bold := strings.Index(text, "**")
		switch {
		case tick >= 0 && (bold < 0 || tick < bold):
			end := strings.Index(text[tick+1:], "`")
			if end < 0 {
				out.WriteString(text)
				return out.String()
			}
			out.WriteString(text[:tick])
			out.WriteString(prCodeStyle.Render(text[tick+1 : tick+1+end]))
			text = text[tick+2+end:]
		case bold >= 0:
			end := strings.Index(text[bold+2:], "**")
			if end < 0 {
				out.WriteString(text)
				return out.String()
			}
			out.WriteString(text[:bold])
			out.WriteString(prBoldStyle.Render(text[bold+2 : bold+2+end]))
			text = text[bold+4+end:]
		default:
			out.WriteString(text)
			return out.String()
		}
	}
}

func (m pullRequestModel) checkLines(width, height int) []string {
	state := m.checks[m.detail]
	switch {
	case state == nil || (state.loading && !state.loaded):
		return []string{"", dimStyle.Render("  Loading checks…")}
	case state.err != nil && len(state.checks) == 0:
		return []string{"", errorStyle.Render("  " + state.err.Error())}
	case len(state.checks) == 0:
		return []string{"", dimStyle.Render("  No checks reported for this pull request.")}
	}
	nameWidth := 0
	for _, check := range state.checks {
		nameWidth = max(nameWidth, lipgloss.Width(check.Name))
	}
	nameWidth = min(nameWidth, max(12, width/2-6))
	workflowWidth := 0
	if width >= 70 {
		for _, check := range state.checks {
			workflowWidth = max(workflowWidth, lipgloss.Width(check.Workflow))
		}
		workflowWidth = min(workflowWidth, 20)
	}
	lines := []string{""}
	visible := max(1, height-1)
	offset := max(0, min(m.checkCursor-visible+1, len(state.checks)-visible))
	for index := offset; index < min(len(state.checks), offset+visible); index++ {
		check := state.checks[index]
		row := "  " + checkIcon(check.State) + "  " + pad(check.Name, nameWidth)
		if workflowWidth > 0 {
			row += "  " + dimStyle.Render(pad(check.Workflow, workflowWidth))
		}
		detail := shortDuration(check.Duration())
		if check.State == pullrequest.CheckPending {
			detail = "running"
		}
		if check.Description != "" {
			if detail != "" {
				detail += " · "
			}
			detail += check.Description
		}
		if !check.HasJob && check.Link != "" {
			detail += " ↗"
		}
		row += "  " + dimStyle.Render(detail)
		row = ansi.Truncate(row, width, "…")
		if index == m.checkCursor {
			row = selectorSelectedStyle.Copy().Width(width).Render(ansi.Strip(row))
		}
		lines = append(lines, row)
	}
	return lines
}

func (m pullRequestModel) jobLines(width, height int) []string {
	return renderJobLines(m.jobs[m.jobCheck.JobKey()], m.scroll, width, height)
}

func renderJobLines(state *prJob, scroll, width, height int) []string {
	switch {
	case state == nil || (state.loading && !state.loaded):
		return []string{"", dimStyle.Render("  Loading job…")}
	case len(state.lines) == 0 && state.loaded && state.follow.follows(state.job):
		lines := []string{"", dimStyle.Render("  Waiting for the log; it appears here as soon as it is available.")}
		if state.err != nil {
			lines = append(lines, errorStyle.Render("  "+state.err.Error()))
		} else if state.job.LogError != "" {
			lines = append(lines, dimStyle.Render("  "+state.job.LogError))
		}
		return lines
	case state.err != nil && len(state.lines) == 0:
		return []string{"", errorStyle.Render("  " + state.err.Error())}
	case len(state.lines) == 0 && state.job.LogError != "":
		return []string{"", dimStyle.Render("  " + state.job.LogError)}
	case len(state.lines) == 0:
		return []string{"", dimStyle.Render("  The log is empty.")}
	}
	gutter := len(fmt.Sprint(len(state.lines)))
	lines := make([]string, 0, height)
	for index := scroll; index < min(len(state.lines), scroll+height); index++ {
		lines = append(lines, renderLogLine(state.lines[index], index+1, gutter, width))
	}
	return lines
}

func (m pullRequestModel) bottomLines(width int) []string {
	lines := m.noticeLines(width)
	return append(lines, m.help(width))
}

func (m pullRequestModel) noticeLines(width int) []string {
	wrap := func(text string, style lipgloss.Style) []string {
		var lines []string
		for _, line := range strings.Split(lipgloss.NewStyle().Width(width).Render(text), "\n") {
			lines = append(lines, style.Render(line))
		}
		return lines
	}
	switch {
	case m.pending != nil:
		return wrap(m.confirmPrompt(), waitingStyle)
	case m.merging:
		return wrap("Merging…", waitingStyle)
	}
	// A refresh that fails after a merge must not hide what the merge did.
	var lines []string
	if m.result != nil {
		lines = wrap(strings.Join(m.result.Steps, " "), workingStyle)
		for _, warning := range m.result.Warnings {
			lines = append(lines, wrap(warning, waitingStyle)...)
		}
	}
	if m.notice != "" {
		lines = append(lines, wrap(m.notice, workingStyle)...)
	}
	if m.err != nil {
		lines = append(lines, wrap(m.err.Error(), errorStyle)...)
	}
	return lines
}

func (m pullRequestModel) confirmPrompt() string {
	pull, _ := m.viewed()
	prompt := fmt.Sprintf("%s %s into %s", m.pending.label, m.ref(pull.Number), pull.BaseBranch)
	if m.snapshot.Workspace.Forge == pullrequest.ForgeAzureDevOps {
		strategy := "Merge (no fast forward)"
		if m.pending.method == pullrequest.MergeMethodSquash {
			strategy = "Squash commit"
		}
		prompt = fmt.Sprintf("Complete %s into %s with %s", m.ref(pull.Number), pull.BaseBranch, strategy)
	}
	if m.pending.deleteBranch {
		prompt += " and delete " + pull.HeadBranch
	}
	prompt += "?"
	workspace := m.snapshot.Workspace
	onHead, onBase := workspace.IsHead(pull), workspace.Branch == pull.BaseBranch
	switch {
	case m.pending.deleteBranch && pull.CrossRepository:
		prompt += " The branch is in a fork and will be kept."
	case (onHead || onBase) && workspace.Dirty:
		prompt += fmt.Sprintf(" %s has uncommitted changes and stays checked out.", workspace.Branch)
	case onHead:
		prompt += fmt.Sprintf(" Then switch to %s and pull.", pull.BaseBranch)
	case onBase:
		prompt += fmt.Sprintf(" Then pull %s.", pull.BaseBranch)
	}
	return prompt + " [y/N]"
}

// keyHints renders alternating key and description pairs, dropping trailing
// pairs that do not fit.
func keyHints(width int, pairs ...string) string {
	var out string
	for index := 0; index+1 < len(pairs); index += 2 {
		hint := prKeyStyle.Render(pairs[index]) + " " + dimStyle.Render(pairs[index+1])
		next := hint
		if out != "" {
			next = out + "  " + hint
		}
		if lipgloss.Width(next) > width {
			break
		}
		out = next
	}
	return out
}

func (m pullRequestModel) help(width int) string {
	switch {
	case m.pending != nil:
		return keyHints(width, "y", "confirm", "n", "cancel")
	case m.merging:
		return keyHints(width, "ctrl+c", "quit (the merge may still complete)")
	case m.screen == prListScreen:
		return keyHints(width, "↑↓", "move", "enter", "open", "w", "browser", "y", "copy link", "r", "refresh", "q", "quit")
	case m.screen == prJobScreen:
		return keyHints(width, "↑↓", "scroll", "e/E", "next/prev error", "n/p", "step", "g/G", "top/bottom", "r", "refresh", "w", "browser", "y", "copy link", "esc", "back", "q", "quit")
	}
	merge := []string{"m", "merge", "s", "squash", "M/S", "+delete branch", "w", "browser", "y", "copy link"}
	switch m.tab {
	case prChecksTab:
		return keyHints(width, append([]string{"↑↓", "move", "enter", "log", "1-3", "tabs"}, append(merge, "esc", "back", "q", "quit")...)...)
	case prDiffTab:
		return keyHints(width, append([]string{"↑↓", "scroll", "n/p", "file", "1-3", "tabs"}, append(merge, "esc", "back", "q", "quit")...)...)
	}
	return keyHints(width, append([]string{"↑↓", "scroll", "1-3", "tabs"}, append(merge, "esc", "back", "q", "quit")...)...)
}
