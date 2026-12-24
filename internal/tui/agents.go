package tui

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/domain"
)

// agentRank orders operator attention the same way muxplane's agents view does.
// Lower ranks sort first.
type agentRank int

const (
	agentRankInput agentRank = iota
	agentRankWorking
	agentRankIdle
	agentRankUnknown
	agentRankExited
)

type agentLineKind int

const (
	agentGroupLine agentLineKind = iota
	agentPaneLine
	agentDetailLine
)

// agentLine is one row of the agents popup. Group rows are windows that hold
// at least one agent. Pane rows are those agents, and detail rows quote a
// permission or approval prompt.
type agentLine struct {
	kind     agentLineKind
	text     string // group or detail text, or the pane's tree prefix
	body     string // pane description, truncated before the badge
	windowID string
	paneID   string
	rank     agentRank
	waiting  int
	badge    string
}

type agentEntry struct {
	pane  domain.TmuxPane
	state domain.PaneAgentState
	rank  agentRank
}

type agentGroup struct {
	window  domain.TmuxWindow
	source  string
	agents  []agentEntry
	rank    agentRank
	waiting int
}

// agentsSource is where the popup reads agent state from. The dashboard keeps
// a warm detector and publishes it to the snapshot cache, so the popup follows
// that cache and only samples agents itself when no dashboard is publishing.
type agentsSource int

const (
	agentsFromLive agentsSource = iota
	agentsFromCache
)

const (
	agentsCachePollInterval = time.Second
	// agentsLiveWarmSamples is how many samples a fresh detector needs before
	// it can tell anything apart from "starting".
	agentsLiveWarmSamples = 2
)

type agentsCacheTickMsg struct{}

type agentsCacheLoadedMsg struct {
	snapshot cachedDashboardSnapshot
	ok       bool
}

type agentsModel struct {
	Model
	err          error
	source       agentsSource
	cacheAt      time.Time
	cacheReading bool
	liveSamples  int
	lines        []agentLine
	cursor       int
	offset       int
	count        int
	gPending     bool
	expanded     map[string]bool
	// placed is set once a live tmux snapshot or the operator owns the cursor.
	// A cache preview must not keep that cursor after the live session arrives.
	placed   bool
	liveTmux bool
}

func newAgentsModel(ctx context.Context, service domain.Service, options Options) agentsModel {
	m := NewModel(ctx, service, options)
	model := agentsModel{Model: m}
	model.width, model.height = 80, 24
	if snapshot, ok := readSnapshotCache(m.options.SnapshotCachePath, m.options.SnapshotMaxAge, time.Now()); ok {
		model.applyCache(snapshot)
	}
	model.tmuxRefreshing = true
	model.statsRefreshing = model.source == agentsFromLive
	return model
}

func (m agentsModel) Init() tea.Cmd {
	cmds := []tea.Cmd{m.loadTmuxCmd(), m.tmuxTickCmd(), m.statsTickCmd(), m.agentsCacheTickCmd()}
	if m.source == agentsFromLive {
		cmds = append(cmds, m.loadStatsCmd())
	}
	return tea.Batch(cmds...)
}

func (m agentsModel) agentsCacheTickCmd() tea.Cmd {
	if m.options.SnapshotCachePath == "" {
		return nil
	}
	return m.tickCmd(agentsCachePollInterval, agentsCacheTickMsg{})
}

func (m agentsModel) readAgentsCacheCmd() tea.Cmd {
	path, maxAge := m.options.SnapshotCachePath, m.options.SnapshotMaxAge
	return func() tea.Msg {
		snapshot, ok := readSnapshotCache(path, maxAge, time.Now())
		return agentsCacheLoadedMsg{snapshot: snapshot, ok: ok}
	}
}

// applyCache shows the dashboard's latest published state. Its tmux snapshot
// only replaces a newer live one when it was captured later.
func (m *agentsModel) applyCache(snapshot cachedDashboardSnapshot) {
	m.source, m.cacheAt = agentsFromCache, snapshot.PublishedAt
	if !m.haveTmux || snapshot.Tmux.CapturedAt.After(m.tmux.CapturedAt) {
		m.tmux, m.haveTmux = snapshot.Tmux, true
	}
	m.stats, m.haveStats = snapshot.Stats, true
	m.err = nil
	m.syncLines()
}

func (m *agentsModel) startLiveLoads() tea.Cmd {
	var cmds []tea.Cmd
	if !m.tmuxRefreshing {
		m.tmuxRefreshing = true
		cmds = append(cmds, m.loadTmuxCmd())
	}
	if !m.statsRefreshing {
		m.statsRefreshing = true
		cmds = append(cmds, m.loadStatsCmd())
	}
	return tea.Batch(cmds...)
}

// liveWarming reports whether a sample from this process's own collector is
// still missing information the state on screen already has: the Windows
// process sampler has not replied yet, or the detector has no baseline.
func (m *agentsModel) liveWarming(snapshot domain.StatsSnapshot) bool {
	if host := snapshot.WindowsHost; host != nil && !host.Ready && host.Error == "" {
		return true
	}
	m.liveSamples++
	return m.liveSamples < agentsLiveWarmSamples
}

func (m agentsModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.ensureCursorVisible()
	case tmuxLoadedMsg:
		m.tmuxRefreshing = false
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		m.tmux, m.haveTmux, m.liveTmux = msg.snapshot, true, true
		if m.haveStats {
			m.err = nil
			m.syncLines()
		}
	case statsLoadedMsg:
		m.statsRefreshing = false
		if m.source == agentsFromCache {
			return m, nil
		}
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		if m.liveWarming(msg.snapshot) {
			return m, nil
		}
		msg.snapshot.Agents = preserveStartingAgents(msg.snapshot.Agents, m.stats.Agents)
		m.stats, m.haveStats = msg.snapshot, true
		if m.haveTmux {
			m.err = nil
			m.syncLines()
		}
	case tmuxTickMsg:
		cmds := []tea.Cmd{m.tmuxTickCmd()}
		if m.source == agentsFromLive && !m.tmuxRefreshing {
			m.tmuxRefreshing = true
			cmds = append(cmds, m.loadTmuxCmd())
		}
		return m, tea.Batch(cmds...)
	case statsTickMsg:
		cmds := []tea.Cmd{m.statsTickCmd()}
		if m.source == agentsFromLive && !m.statsRefreshing {
			m.statsRefreshing = true
			cmds = append(cmds, m.loadStatsCmd())
		}
		return m, tea.Batch(cmds...)
	case agentsCacheTickMsg:
		cmds := []tea.Cmd{m.agentsCacheTickCmd()}
		if !m.cacheReading {
			m.cacheReading = true
			cmds = append(cmds, m.readAgentsCacheCmd())
		}
		return m, tea.Batch(cmds...)
	case agentsCacheLoadedMsg:
		m.cacheReading = false
		switch {
		case msg.ok && msg.snapshot.PublishedAt.After(m.cacheAt):
			m.applyCache(msg.snapshot)
		case !msg.ok && m.source == agentsFromCache:
			m.source, m.liveSamples = agentsFromLive, 0
			cmd := m.startLiveLoads()
			return m, cmd
		}
	case selectPaneFinishedMsg:
		m.operation = ""
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		m.cancel()
		return m, tea.Quit
	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m agentsModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	gPending := m.gPending
	jump := m.pressJump(key)
	if digit, ok := agentCountDigit(key); ok {
		if digit != 0 || m.count != 0 {
			m.count = appendAgentCount(m.count, digit)
		}
		return m, nil
	}
	switch key {
	case "backspace", "ctrl+h", "delete":
		m.count /= 10
		return m, nil
	case "esc":
		if m.count > 0 || gPending {
			m.count = 0
			return m, nil
		}
		m.cancel()
		return m, tea.Quit
	}
	if jump == agentJumpPending {
		return m, nil
	}
	step := m.count
	if step < 1 {
		step = 1
	}
	switch key {
	case "ctrl+c", "q":
		m.count = 0
		m.cancel()
		return m, tea.Quit
	case "up", "k":
		m.ownCursor()
		m.count = 0
		m.moveCursor(-step)
	case "down", "j":
		m.ownCursor()
		m.count = 0
		m.moveCursor(step)
	case "home":
		m.ownCursor()
		m.count = 0
		m.cursor, m.offset = 0, 0
	case "g", "G":
		m.ownCursor()
		target := 0
		if jump == agentJumpBottom {
			target = len(m.lines) - 1
		}
		if m.count > 0 {
			target = min(m.count, len(m.lines)) - 1
		}
		m.count = 0
		m.jumpCursor(target)
	case " ":
		m.ownCursor()
		m.count = 0
		m.toggleGroup()
	case "r":
		// A load already in flight is the newest request. Starting another
		// would let the slower one overwrite it.
		if m.source == agentsFromCache {
			if m.tmuxRefreshing && m.cacheReading {
				return m, nil
			}
			m.count = 0
			m.err = nil
			var cmds []tea.Cmd
			if !m.tmuxRefreshing {
				m.tmuxRefreshing = true
				cmds = append(cmds, m.loadTmuxCmd())
			}
			if !m.cacheReading {
				m.cacheReading = true
				cmds = append(cmds, m.readAgentsCacheCmd())
			}
			return m, tea.Batch(cmds...)
		}
		if m.tmuxRefreshing && m.statsRefreshing {
			return m, nil
		}
		m.count = 0
		m.err = nil
		cmd := m.startLiveLoads()
		return m, cmd
	case "enter":
		m.count = 0
		if m.operation != "" || m.cursor < 0 || m.cursor >= len(m.lines) {
			return m, nil
		}
		paneID := m.lines[m.cursor].paneID
		if paneID == "" {
			m.err = errors.New("no pane to focus")
			return m, nil
		}
		m.operation = "select-pane"
		m.err = nil
		return m, m.selectPaneCmd(paneID)
	default:
		m.count = 0
	}
	return m, nil
}

type agentJump int

const (
	agentJumpNone agentJump = iota
	agentJumpPending
	agentJumpTop
	agentJumpBottom
)

// pressJump recognizes gg and G. Any other key cancels a pending g.
func (m *agentsModel) pressJump(key string) agentJump {
	wasPending := m.gPending
	m.gPending = false
	switch key {
	case "G":
		return agentJumpBottom
	case "g":
		if wasPending {
			return agentJumpTop
		}
		m.gPending = true
		return agentJumpPending
	}
	return agentJumpNone
}

func agentCountDigit(key string) (int, bool) {
	if len(key) != 1 || key[0] < '0' || key[0] > '9' {
		return 0, false
	}
	return int(key[0] - '0'), true
}

func appendAgentCount(count, digit int) int {
	const maxAgentCount = 1_000_000_000
	if count > (maxAgentCount-digit)/10 {
		return maxAgentCount
	}
	return count*10 + digit
}

func (m *agentsModel) moveCursor(step int) {
	count := len(m.lines)
	if count == 0 {
		return
	}
	m.cursor = (m.cursor + step%count + count) % count
	m.ensureCursorVisible()
}

func (m *agentsModel) jumpCursor(index int) {
	if len(m.lines) == 0 {
		return
	}
	m.cursor = min(max(0, index), len(m.lines)-1)
	m.ensureCursorVisible()
}

func (m *agentsModel) ensureCursorVisible() {
	if len(m.lines) == 0 {
		m.cursor, m.offset = 0, 0
		return
	}
	m.cursor = min(max(0, m.cursor), len(m.lines)-1)
	bodyHeight := max(1, m.height-2)
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+bodyHeight {
		m.offset = m.cursor - bodyHeight + 1
	}
	m.offset = max(0, min(m.offset, len(m.lines)-bodyHeight))
}

// toggleGroup folds or unfolds the project under the cursor. Space on an
// agent collapses back to its project, matching muxplane.
func (m *agentsModel) toggleGroup() {
	if m.cursor >= len(m.lines) {
		return
	}
	index := m.cursor
	for index >= 0 && m.lines[index].kind != agentGroupLine {
		index--
	}
	if index < 0 {
		return
	}
	if m.expanded == nil {
		m.expanded = make(map[string]bool)
	}
	id := m.lines[index].windowID
	if m.expanded[id] {
		delete(m.expanded, id)
	} else {
		m.expanded[id] = true
	}
	before := len(m.lines)
	m.rebuild()
	m.cursor = index
	if added := len(m.lines) - before; added > 0 {
		m.offset = max(m.offset, min(index, index+added+1-max(1, m.height-2)))
	}
	m.ensureCursorVisible()
}

// ownCursor keeps a keypress from being replaced when the first live snapshot
// arrives. A cache preview does not count.
func (m *agentsModel) ownCursor() {
	if len(m.lines) > 0 {
		m.placed = true
	}
}

func (m *agentsModel) syncLines() {
	var selected agentLine
	hasSelection := m.placed && m.cursor >= 0 && m.cursor < len(m.lines)
	if hasSelection {
		selected = m.lines[m.cursor]
	}
	m.rebuild()
	switch {
	case !m.placed:
		if len(m.lines) == 0 {
			return
		}
		m.cursor = m.initialCursor()
		if m.liveTmux {
			m.placed = true
		}
	case hasSelection:
		m.cursor = m.restoreCursor(selected)
	}
	m.ensureCursorVisible()
}

// initialCursor prefers the active window, then another window of that
// project, then the nearest window that actually has an agent. Rank order is
// only the fallback, so an editor pane does not jump to an unrelated project.
func (m agentsModel) initialCursor() int {
	if len(m.lines) == 0 {
		return 0
	}
	var active *domain.TmuxWindow
	// siblings are the active window's session, where window indexes compare.
	siblings := make(map[string]bool)
	for _, session := range m.tmux.Sessions() {
		for i := range session.Windows {
			if session.Windows[i].Active {
				active = &session.Windows[i]
				break
			}
		}
		if active != nil {
			for _, window := range session.Windows {
				siblings[window.ID] = true
			}
			break
		}
	}
	if active == nil {
		return 0
	}
	if i, ok := m.groupIndex(active.ID); ok {
		return i
	}
	if active.ProjectID != "" {
		for _, line := range m.lines {
			if line.kind != agentGroupLine {
				continue
			}
			window, ok := m.windowByID(line.windowID)
			if ok && window.ProjectID == active.ProjectID {
				if i, found := m.groupIndex(line.windowID); found {
					return i
				}
			}
		}
	}
	best, bestDist, found := 0, 0, false
	for i, line := range m.lines {
		if line.kind != agentGroupLine {
			continue
		}
		window, ok := m.windowByID(line.windowID)
		if !ok || !siblings[window.ID] {
			continue
		}
		dist := distance(window.Index, active.Index)
		if !found || dist < bestDist {
			best, bestDist, found = i, dist, true
		}
	}
	if found {
		return best
	}
	return 0
}

func (m agentsModel) groupIndex(windowID string) (int, bool) {
	for i, line := range m.lines {
		if line.kind == agentGroupLine && line.windowID == windowID {
			return i, true
		}
	}
	return 0, false
}

func (m agentsModel) windowByID(windowID string) (domain.TmuxWindow, bool) {
	for _, window := range m.tmux.Windows() {
		if window.ID == windowID {
			return window, true
		}
	}
	return domain.TmuxWindow{}, false
}

func (m agentsModel) restoreCursor(selected agentLine) int {
	group, pane, detail := -1, -1, -1
	for i, line := range m.lines {
		if line.windowID != selected.windowID {
			continue
		}
		switch line.kind {
		case agentGroupLine:
			if group < 0 {
				group = i
			}
		case agentPaneLine:
			if line.paneID == selected.paneID && pane < 0 {
				pane = i
			}
		case agentDetailLine:
			if line.paneID == selected.paneID && detail < 0 {
				detail = i
			}
		}
	}
	switch selected.kind {
	case agentDetailLine:
		if detail >= 0 {
			return detail
		}
		if pane >= 0 {
			return pane
		}
	case agentPaneLine:
		if pane >= 0 {
			return pane
		}
	}
	if group >= 0 {
		return group
	}
	if len(m.lines) == 0 {
		return 0
	}
	return min(m.cursor, len(m.lines)-1)
}

func (m *agentsModel) rebuild() {
	groups := m.agentGroups()
	lines := make([]agentLine, 0, len(groups))
	for _, group := range groups {
		open := m.expanded[group.window.ID]
		marker := "[+] "
		if open {
			marker = "[-] "
		}
		top := group.agents[0]
		lines = append(lines, agentLine{
			kind:     agentGroupLine,
			text:     marker + agentGroupLabel(group),
			windowID: group.window.ID,
			paneID:   top.pane.ID,
			rank:     group.rank,
			waiting:  group.waiting,
			badge:    agentGroupBadge(group),
		})
		if !open {
			continue
		}
		for i, agent := range group.agents {
			last := i == len(group.agents)-1
			branch, trunk := treeBranch(last)
			lines = append(lines, agentLine{
				kind:     agentPaneLine,
				text:     branch,
				body:     agentPaneBody(agent),
				windowID: group.window.ID,
				paneID:   agent.pane.ID,
				rank:     agent.rank,
				badge:    agentPaneBadge(agent),
			})
			if detail := agentPaneDetail(agent); detail != "" {
				lines = append(lines, agentLine{
					kind:     agentDetailLine,
					text:     trunk + "  " + detail,
					windowID: group.window.ID,
					paneID:   agent.pane.ID,
					rank:     agent.rank,
				})
			}
		}
	}
	m.lines = lines
}

func (m agentsModel) agentGroups() []agentGroup {
	byPane := m.agentsByPane()
	var groups []agentGroup
	for _, session := range m.tmux.Sessions() {
		groups = append(groups, sessionAgentGroups(session, byPane)...)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		if groups[i].rank != groups[j].rank {
			return groups[i].rank < groups[j].rank
		}
		left, right := strings.ToLower(groups[i].window.Name), strings.ToLower(groups[j].window.Name)
		if left != right {
			return left < right
		}
		return groups[i].window.Name < groups[j].window.Name
	})
	return groups
}

func sessionAgentGroups(session domain.TmuxSession, byPane map[string]domain.PaneAgentState) []agentGroup {
	groups := make([]agentGroup, 0, len(session.Windows))
	for _, window := range session.Windows {
		var agents []agentEntry
		for _, pane := range window.Panes {
			state, ok := byPane[pane.ID]
			if !ok || state.AgentName == "" {
				continue
			}
			agents = append(agents, agentEntry{pane: pane, state: state, rank: rankAgent(pane, state)})
		}
		if len(agents) == 0 {
			continue
		}
		sort.SliceStable(agents, func(i, j int) bool {
			if agents[i].rank != agents[j].rank {
				return agents[i].rank < agents[j].rank
			}
			return agents[i].pane.Index < agents[j].pane.Index
		})
		group := agentGroup{window: window, source: sourceName(session.Mode), agents: agents, rank: agents[0].rank}
		for _, agent := range agents {
			if !agent.pane.Dead && agent.state.Activity.NeedsAttention() {
				group.waiting++
			}
		}
		groups = append(groups, group)
	}
	return groups
}

func rankAgent(pane domain.TmuxPane, state domain.PaneAgentState) agentRank {
	if pane.Dead {
		return agentRankExited
	}
	switch state.Activity {
	case domain.AgentActivityAwaitingInput, domain.AgentActivityPermissionRequired, domain.AgentActivityAwaitingApproval:
		return agentRankInput
	case domain.AgentActivityWorking, domain.AgentActivityStarting:
		return agentRankWorking
	case domain.AgentActivityIdle:
		return agentRankIdle
	default:
		return agentRankUnknown
	}
}

func agentGroupLabel(group agentGroup) string {
	name := group.window.Name
	if name == "" {
		name = group.agents[0].state.WindowName
	}
	if name == "" {
		name = group.window.ID
	}
	agent := group.agents[0].state.AgentName
	if len(group.agents) != 1 {
		agent = fmt.Sprintf("%d agents", len(group.agents))
	}
	if group.source != "" {
		agent += "  " + group.source
	}
	return name + "  " + agent
}

func agentGroupBadge(group agentGroup) string {
	if group.waiting > 0 {
		return fmt.Sprintf("● %d waiting", group.waiting)
	}
	switch group.rank {
	case agentRankUnknown:
		return "? unknown"
	case agentRankExited:
		return "× exited"
	default:
		return agentStatusBadge(group.agents[0], false)
	}
}

func agentPaneBody(agent agentEntry) string {
	body := shortPaneID(agent.pane.ID) + "  " + agent.state.AgentName
	if agent.pane.Dead {
		body += "  [dead]"
	}
	return body
}

func agentPaneBadge(agent agentEntry) string {
	return agentStatusBadge(agent, true)
}

func agentStatusBadge(agent agentEntry, quiet bool) string {
	if agent.pane.Dead {
		return "× exited"
	}
	duration := ""
	if quiet {
		duration = " " + formatDuration(agent.state.QuietSeconds)
	}
	switch agent.state.Activity {
	case domain.AgentActivityPermissionRequired:
		return "△ permission" + duration
	case domain.AgentActivityAwaitingApproval:
		return "▲ approve" + duration
	case domain.AgentActivityAwaitingInput:
		return "● input" + duration
	case domain.AgentActivityWorking:
		return "◐ working"
	case domain.AgentActivityIdle:
		return "○ idle" + duration
	case domain.AgentActivityStarting:
		return "◔ starting"
	case domain.AgentActivityUnknown:
		if agent.state.AgentName != "" {
			return "? unknown"
		}
	}
	return ""
}

func agentPaneDetail(agent agentEntry) string {
	if agent.pane.Dead {
		return ""
	}
	switch agent.state.Activity {
	case domain.AgentActivityPermissionRequired, domain.AgentActivityAwaitingApproval:
	default:
		return ""
	}
	if agent.state.Detail == "" {
		return ""
	}
	return "↳ " + collapseSpaces(strings.TrimLeft(agent.state.Detail, " \t│┃"))
}

func (m agentsModel) View() string {
	width, height := max(1, m.width), max(1, m.height)
	header := ansi.Truncate(agentsMenuSelectionStyle.Render("Agents"), width, "…")
	footer := ansi.Truncate(m.agentsFooter(), width, "…")
	body := m.renderAgentsBody(width, max(1, height-2))
	view := header + "\n" + body + "\n" + footer
	return lipgloss.NewStyle().Width(width).Height(height).Render(view)
}

func (m agentsModel) agentsFooter() string {
	switch {
	case m.operation != "":
		return dimStyle.Render("Selecting pane...")
	case m.err != nil:
		return errorStyle.Render(m.err.Error())
	case m.count > 0:
		return dimStyle.Render(fmt.Sprintf("%d  j down  k up  G line  esc cancel", m.count))
	default:
		return dimStyle.Render("space expand/collapse  enter select  r refresh  q close")
	}
}

func (m agentsModel) renderAgentsBody(width, height int) string {
	if len(m.lines) == 0 {
		message := "No agents discovered"
		if !m.haveTmux || !m.haveStats {
			message = "Loading agents..."
		}
		return dimStyle.Render(agentTruncate(message, width))
	}
	end := min(len(m.lines), m.offset+height)
	gutter := agentsGutterWidth(width, m.offset, end, m.cursor)
	contentWidth := width - gutter
	rows := make([]string, 0, end-m.offset)
	for i := m.offset; i < end; i++ {
		row := renderAgentLine(m.lines[i], contentWidth, i == m.cursor)
		if gutter > 0 {
			row = formatAgentGutter(distance(i, m.cursor), gutter-1, i == m.cursor) + row
		}
		rows = append(rows, row)
	}
	return strings.Join(rows, "\n")
}

func agentsGutterWidth(width, offset, end, cursor int) int {
	if end <= offset {
		return 0
	}
	// Reserve three digits so rows do not shift when a distance grows from
	// one digit to two. Wider distances still expand the gutter.
	const digits = 3
	cols := digits
	limit := 1
	for range digits {
		limit *= 10
	}
	for n := maxAgentDistance(offset, end, cursor); n >= limit; n /= 10 {
		cols++
	}
	if cols+1 >= width {
		return 0
	}
	return cols + 1
}

func maxAgentDistance(offset, end, cursor int) int {
	maxDist := 0
	for i := offset; i < end; i++ {
		if dist := distance(i, cursor); dist > maxDist {
			maxDist = dist
		}
	}
	return maxDist
}

func distance(index, cursor int) int {
	if index < cursor {
		return cursor - index
	}
	return index - cursor
}

func formatAgentGutter(distance, cols int, current bool) string {
	text := fmt.Sprintf("%*d ", cols, distance)
	if current {
		return agentsMenuSelectionStyle.Render(text)
	}
	return dimStyle.Render(text)
}

// agentsSelectionMarker stays a fixed column. The cursor only swaps the arrow
// into that column, so [+] markers and tree text do not shift.
const agentsSelectionMarker = "▸ "

func renderAgentLine(line agentLine, width int, selected bool) string {
	width = max(1, width)
	markerWidth := lipgloss.Width(agentsSelectionMarker)
	if markerWidth >= width {
		if selected {
			return agentsMenuSelectionStyle.Render(agentTruncate(agentsSelectionMarker, width))
		}
		return renderAgentRow(line, width, false)
	}
	text := renderAgentRow(line, width-markerWidth, selected)
	if selected {
		text = agentsMenuSelectionStyle.Render(agentsSelectionMarker) + text
	} else {
		text = strings.Repeat(" ", markerWidth) + text
	}
	if lipgloss.Width(text) <= width {
		return text
	}
	return ansi.Truncate(text, width, "…")
}

func renderAgentRow(line agentLine, width int, selected bool) string {
	width = max(1, width)
	if line.kind == agentDetailLine {
		style := dimStyle
		if selected {
			style = agentsMenuSelectionStyle
		}
		return style.Render(agentTruncate(line.text, width))
	}
	badgeStyle := line.rank.badgeStyle()
	body := line.text
	if line.kind == agentPaneLine {
		body = line.text + line.body
	}
	if line.badge == "" {
		return agentBodyStyle(line, selected).Render(agentTruncate(body, width))
	}
	available := width - lipgloss.Width(line.badge) - 2
	if line.kind == agentPaneLine {
		available -= lipgloss.Width(line.text)
		if available < 0 {
			return badgeStyle.Render(agentTruncate(line.badge, width))
		}
		shown := line.text + agentTruncate(line.body, available)
		return agentBodyStyle(line, selected).Render(shown) + "  " + badgeStyle.Render(line.badge)
	}
	if available < 1 {
		return badgeStyle.Render(agentTruncate(line.badge, width))
	}
	return agentBodyStyle(line, selected).Render(agentTruncate(body, available)) + "  " + badgeStyle.Render(line.badge)
}

func agentBodyStyle(line agentLine, selected bool) lipgloss.Style {
	if selected {
		return agentsMenuSelectionStyle
	}
	if line.kind == agentGroupLine {
		return lipgloss.NewStyle().Bold(true)
	}
	return dimStyle
}

func (rank agentRank) badgeStyle() lipgloss.Style {
	switch rank {
	case agentRankInput:
		return agentsMenuInputStyle
	case agentRankWorking:
		return agentsMenuWorkingStyle
	default:
		return agentsMenuIdleStyle
	}
}

func agentTruncate(value string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(value) <= width {
		return value
	}
	runes := []rune(value)
	for len(runes) > 0 && lipgloss.Width(string(runes)+"…") > width {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

// Match muxplane's agents-menu colors. ANSI foregrounds are explicit because
// automatic 16-color conversion can put bright red on red for waiting.
func agentsMenuColor(light, dark, ansiLight, ansiDark string) lipgloss.CompleteAdaptiveColor {
	return lipgloss.CompleteAdaptiveColor{
		Light: lipgloss.CompleteColor{TrueColor: light, ANSI256: light, ANSI: ansiLight},
		Dark:  lipgloss.CompleteColor{TrueColor: dark, ANSI256: dark, ANSI: ansiDark},
	}
}

func agentsMenuStateStyle(fg lipgloss.TerminalColor, lightBG, darkBG string) lipgloss.Style {
	return lipgloss.NewStyle().Bold(true).
		Foreground(fg).Background(agentsMenuColor(lightBG, darkBG, "", ""))
}

var (
	agentsMenuSelectionStyle = lipgloss.NewStyle().Bold(true).Foreground(agentsMenuColor("#315ad2", "#8caeff", "4", "12"))
	agentsMenuInputStyle     = agentsMenuStateStyle(agentsMenuColor("#a54c05", "#ffc075", "3", "11"), "#fff1da", "#422f1e")
	agentsMenuWorkingStyle   = agentsMenuStateStyle(agentsMenuColor("#087654", "#66dfb0", "2", "10"), "#e0f8ee", "#163930")
	agentsMenuIdleStyle      = agentsMenuStateStyle(agentsMenuColor("#5e6c82", "#a7b4ca", "8", "7"), "#eef1f6", "#283244")
)

func preserveStartingAgents(current, cached []domain.PaneAgentState) []domain.PaneAgentState {
	byPane := make(map[string]domain.PaneAgentState, len(cached))
	for _, agent := range cached {
		byPane[agent.PaneID] = agent
	}
	for index, agent := range current {
		if agent.Activity != domain.AgentActivityStarting {
			continue
		}
		if previous, ok := byPane[agent.PaneID]; ok {
			if previous.ForegroundPID > 0 && agent.ForegroundPID > 0 && previous.ForegroundPID != agent.ForegroundPID {
				continue
			}
			current[index] = previous
		}
	}
	return current
}

// RunAgents starts the agents popup used by the tmux prefix+A binding.
func RunAgents(ctx context.Context, service domain.Service, options Options) error {
	if service == nil {
		return fmt.Errorf("tui: service is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	model := newAgentsModel(ctx, service, options)
	defer model.cancel()
	_, err := tea.NewProgram(model, tea.WithContext(ctx), tea.WithAltScreen()).Run()
	return err
}
