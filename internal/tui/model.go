package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/list"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/moutansos/op/internal/domain"
	gitrepo "github.com/moutansos/op/internal/git"
)

const (
	minimumWidth  = 44
	minimumHeight = 14
	narrowWidth   = 72
	wideWidth     = 110
	// columnsWidth is where the two tree panels stop sharing a column. Each
	// column stays at least as wide as the two-column layout's panels.
	columnsWidth = 160
)

type section int

const (
	projectsSection section = iota
	statsSection
	tmuxSection
	sectionCount
)

type overlay int

const (
	noOverlay overlay = iota
	openersOverlay
	createOverlay
	cloneOverlay
	cloneProgressOverlay
	worktreeOverlay
)

type cloneDialog struct {
	name     string
	updates  <-chan domain.CloneProgress
	progress domain.CloneProgress
	finished *cloneFinishedMsg
}

// Model is the root Bubble Tea dashboard model.
type Model struct {
	ctx     context.Context
	cancel  context.CancelFunc
	service domain.Service
	options Options

	projects list.Model
	openers  []ProjectOpener
	inputs   []textinput.Model

	width             int
	height            int
	section           section
	overlay           overlay
	openerIndex       int
	inputIndex        int
	worktreeProjectID string
	clone             cloneDialog

	operation string
	status    string
	statusErr bool

	projectsRefreshing bool
	tmuxRefreshing     bool
	statsRefreshing    bool
	projectsPending    bool
	tmuxPending        bool
	projectsErr        error
	tmuxErr            error
	statsErr           error

	projectFilterGeneration     uint64
	projectRefiltering          bool
	projectSelectionID          string
	projectSelectionRequired    bool
	projectSelectionUnavailable bool
	// projectFilterSelection is the filter text the current selection was
	// chosen for. Filter results for any other text select the best match.
	projectFilterSelection string

	tmux             domain.TmuxSnapshot
	haveTmux         bool
	tmuxCursorPaneID string
	stats            domain.StatsSnapshot
	haveStats        bool

	parent ParentLink
}

// NewModel builds a dashboard model without performing I/O.
func NewModel(ctx context.Context, service domain.Service, options Options) Model {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	options = options.withDefaults()
	projects := list.New(nil, projectDelegate{}, 40, 12)
	projects.Title = "Projects"
	projects.SetShowTitle(false)
	projects.SetShowHelp(false)
	projects.SetShowPagination(false)
	projects.SetShowStatusBar(false)
	projects.DisableQuitKeybindings()

	model := Model{
		ctx:                ctx,
		cancel:             cancel,
		service:            service,
		options:            options,
		projects:           projects,
		openers:            options.projectOpeners(),
		projectsRefreshing: true,
		tmuxRefreshing:     true,
		statsRefreshing:    true,
		status:             "Loading dashboard snapshots...",
	}
	if options.ParentStatus != nil {
		model.parent = options.ParentStatus()
	}
	return model
}

// Init focuses project filtering and starts the independent refresh loops.
func (m Model) Init() tea.Cmd {
	return tea.Batch(
		func() tea.Msg { return tea.FocusMsg{} },
		m.loadProjectsCmd(), m.loadTmuxCmd(), m.loadStatsCmd(),
		m.projectTickCmd(), m.tmuxTickCmd(), m.statsTickCmd(), m.parentTickCmd(),
	)
}

// Update transforms dashboard state and schedules all I/O as tea.Cmd values.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resizeChildren()
		return m, nil

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.FocusMsg:
		if m.overlay != noOverlay {
			return m, nil
		}
		m.section = projectsSection
		selectedID := m.selectedProjectID()
		if m.projects.FilterState() == list.Unfiltered {
			m.projects.SetFilterText("")
		}
		m.projects.SetFilterState(list.Filtering)
		m.selectProjectByID(selectedID)
		m.projectFilterSelection = m.projects.FilterValue()
		return m, textinput.Blink

	case projectsLoadedMsg:
		m.projectsRefreshing = false
		if msg.err != nil {
			m.projectsErr = msg.err
			m.setError("Project refresh failed", msg.err)
			return m, m.startPendingProjectsRefresh()
		}
		m.projectsErr = nil
		selectedID, selectionRequired := m.projectSelection()
		if m.projectRefiltering {
			selectedID = m.projectSelectionID
			selectionRequired = m.projectSelectionRequired
		}
		items := make([]list.Item, len(msg.projects))
		for index, project := range msg.projects {
			items[index] = projectItem{project: project}
		}
		cmd := m.projects.SetItems(items)
		if m.projects.FilterState() == list.Unfiltered {
			m.finishProjectSelection(selectedID, selectionRequired)
			m.projectRefiltering = false
		} else {
			m.projectFilterGeneration++
			m.projectRefiltering = true
			m.projectSelectionID = selectedID
			m.projectSelectionRequired = selectionRequired
			cmd = wrapProjectListCmd(cmd, m.projectFilterGeneration)
		}
		if m.status == "Loading dashboard snapshots..." {
			m.setStatus(fmt.Sprintf("Loaded %d projects", len(items)))
		}
		return m, tea.Batch(cmd, m.startPendingProjectsRefresh())

	case projectFilterMatchesMsg:
		if msg.generation != m.projectFilterGeneration {
			return m, nil
		}
		m.projects, _ = m.projects.Update(msg.matches)
		if m.projects.FilterValue() != m.projectFilterSelection {
			m.selectBestProjectMatch()
			return m, nil
		}
		if m.projectRefiltering {
			m.finishProjectSelection(m.projectSelectionID, m.projectSelectionRequired)
			m.projectRefiltering = false
		}
		return m, nil

	case list.FilterMatchesMsg:
		m.projects, _ = m.projects.Update(msg)
		return m, nil

	case tmuxLoadedMsg:
		m.tmuxRefreshing = false
		if msg.err != nil {
			m.tmuxErr = msg.err
			m.setError("Tmux refresh failed", msg.err)
			return m, m.startPendingTmuxRefresh()
		}
		m.tmux, m.haveTmux, m.tmuxErr = msg.snapshot, true, nil
		m.ensureTmuxCursor()
		return m, tea.Batch(m.publishSnapshotCmd(), m.startPendingTmuxRefresh())

	case statsLoadedMsg:
		m.statsRefreshing = false
		if msg.err != nil {
			m.statsErr = msg.err
			m.setError("Statistics refresh failed", msg.err)
			return m, nil
		}
		m.stats, m.haveStats, m.statsErr = msg.snapshot, true, nil
		m.ensureTmuxCursor()
		return m, m.publishSnapshotCmd()

	case snapshotPublishedMsg:
		return m, nil

	case projectTickMsg:
		cmds := []tea.Cmd{m.projectTickCmd()}
		if !m.projectsRefreshing {
			m.projectsRefreshing = true
			cmds = append(cmds, m.loadProjectsCmd())
		}
		return m, tea.Batch(cmds...)

	case tmuxTickMsg:
		cmds := []tea.Cmd{m.tmuxTickCmd()}
		if !m.tmuxRefreshing {
			m.tmuxRefreshing = true
			cmds = append(cmds, m.loadTmuxCmd())
		}
		return m, tea.Batch(cmds...)

	case statsTickMsg:
		cmds := []tea.Cmd{m.statsTickCmd()}
		if !m.statsRefreshing {
			m.statsRefreshing = true
			cmds = append(cmds, m.loadStatsCmd())
		}
		return m, tea.Batch(cmds...)

	case parentTickMsg:
		if m.options.ParentStatus != nil {
			m.parent = m.options.ParentStatus()
		}
		return m, m.parentTickCmd()

	case selectPaneFinishedMsg:
		m.operation = ""
		if msg.err != nil {
			m.setError("Select pane failed", msg.err)
			return m, nil
		}
		label := msg.result.Window.Name
		if label == "" {
			label = msg.result.Pane.ID
		}
		m.setStatus("Selected " + label)
		return m, m.refreshAfterMutation(false)

	case openFinishedMsg:
		m.operation = ""
		if msg.err != nil {
			m.setError("Open failed", msg.err)
			return m, nil
		}
		status := fmt.Sprintf("Opened %s with %s", msg.result.Project.Name, msg.result.Profile)
		if msg.result.Mode != domain.ProjectOpenModeGUI {
			verb := "Opened"
			if msg.result.Reused {
				verb = "Selected"
			}
			status = fmt.Sprintf("%s %s in window %s", verb, msg.result.Project.Name, msg.result.Window.Name)
		}
		if len(msg.result.Warnings) == 0 {
			m.setStatus(status)
		} else {
			warning := strings.Join(strings.Fields(strings.Join(msg.result.Warnings, "; ")), " ")
			m.status, m.statusErr = status+"; warning: "+warning, true
		}
		return m, m.refreshAfterMutation(false)

	case actionFinishedMsg:
		m.operation = ""
		if msg.err != nil {
			m.setError("Action failed", msg.err)
			return m, nil
		}
		m.setStatus(fmt.Sprintf("Started %s for %s", msg.result.Action, msg.result.Project.Name))
		return m, m.refreshAfterMutation(true)

	case createFinishedMsg:
		m.operation = ""
		if msg.err != nil {
			m.setError("Create failed", msg.err)
			return m, nil
		}
		m.setStatus("Created " + msg.result.Project.Name)
		return m, m.refreshAfterMutation(true)

	case cloneProgressMsg:
		if m.clone.updates != msg.updates {
			return m, nil
		}
		m.clone.progress = msg.progress
		return m, m.waitForCloneProgressCmd(msg.updates)

	case cloneFinishedMsg:
		m.operation = ""
		m.clone.updates = nil
		m.clone.finished = &msg
		if msg.err != nil {
			m.setError("Clone failed", msg.err)
			return m, nil
		}
		m.setStatus("Cloned " + msg.result.Project.Name)
		return m, m.refreshAfterMutation(true)

	case worktreeFinishedMsg:
		m.operation = ""
		if msg.err != nil {
			m.setError("Worktree failed", msg.err)
			return m, nil
		}
		m.setStatus("Created worktree " + msg.result.Project.Name)
		return m, m.refreshAfterMutation(true)
	}

	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m.updateProjects(msg)
	}

	if key.String() == "ctrl+c" {
		return m.quit()
	}
	if m.overlay == cloneProgressOverlay {
		return m.updateCloneDialog(key)
	}
	if m.overlay == createOverlay || m.overlay == cloneOverlay || m.overlay == worktreeOverlay {
		return m.updateForm(key)
	}
	if m.overlay == openersOverlay {
		return m.updateOpeners(key)
	}
	if m.overlay == noOverlay && m.section == projectsSection && m.projects.SettingFilter() {
		if handled := m.handleProjectFilterNavigation(key); handled {
			return m, nil
		}
		if key.String() == "enter" {
			selectedID := m.selectedProjectID()
			textChanged := m.projects.FilterValue() != m.projectFilterSelection
			m.projectFilterGeneration++
			m.projects.SetFilterText(m.projects.FilterValue())
			if textChanged {
				m.selectBestProjectMatch()
			} else {
				m.selectProjectByID(selectedID)
			}
			return m.startOpen()
		}
		return m.updateProjects(key)
	}

	switch key.String() {
	case "q":
		return m.quit()
	case "tab":
		m.section = (m.section + 1) % sectionCount
		if m.section == tmuxSection {
			m.focusTmuxCursor()
		}
		return m, nil
	case "shift+tab":
		m.section = (m.section + sectionCount - 1) % sectionCount
		if m.section == tmuxSection {
			m.focusTmuxCursor()
		}
		return m, nil
	case "1":
		m.section = projectsSection
		return m, nil
	case "2":
		m.section = statsSection
		return m, nil
	case "3":
		m.section = tmuxSection
		m.focusTmuxCursor()
		return m, nil
	case "n":
		return m.openForm(createOverlay)
	case "c":
		return m.openForm(cloneOverlay)
	case "a":
		if m.selectedProject() == nil {
			m.setError("Open unavailable", errors.New("select a project first"))
			return m, nil
		}
		m.overlay, m.openerIndex = openersOverlay, 0
		return m, nil
	case "w":
		project := m.selectedProject()
		if project == nil {
			m.setError("Worktree unavailable", errors.New("select a project first"))
			return m, nil
		}
		m.worktreeProjectID = project.ID
		return m.openForm(worktreeOverlay)
	case "enter":
		if m.section == tmuxSection {
			return m.startSelectFocusedPane()
		}
		if m.section != projectsSection {
			return m, nil
		}
		return m.startOpen()
	case "r":
		return m, m.refreshAll()
	}

	if m.section == tmuxSection {
		switch key.String() {
		case "up", "k":
			m.moveTmuxCursor(-1)
			return m, nil
		case "down", "j":
			m.moveTmuxCursor(1)
			return m, nil
		}
		return m, nil
	}
	if m.section == projectsSection {
		return m.updateProjects(key)
	}
	return m, nil
}

func (m *Model) handleProjectFilterNavigation(key tea.KeyMsg) bool {
	if len(m.projects.VisibleItems()) == 0 {
		return false
	}
	switch key.String() {
	case "up", "ctrl+p":
		m.projects.CursorUp()
	case "down", "ctrl+n":
		m.projects.CursorDown()
	case "pgup":
		m.projects.PrevPage()
	case "pgdown":
		m.projects.NextPage()
	case "home":
		m.projects.GoToStart()
	case "end":
		m.projects.GoToEnd()
	default:
		return false
	}
	m.projectSelectionUnavailable = false
	m.projectFilterSelection = m.projects.FilterValue()
	return true
}

func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.overlay != noOverlay || m.operation != "" {
		return m, nil
	}
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}
	paneID, ok := m.paneAt(msg.X, msg.Y)
	if !ok {
		return m, nil
	}
	m.section = tmuxSection
	return m.startSelectPane(paneID)
}

func (m Model) startSelectFocusedPane() (tea.Model, tea.Cmd) {
	m.ensureTmuxCursor()
	return m.startSelectPane(m.tmuxCursorPaneID)
}

func (m Model) startSelectPane(paneID string) (tea.Model, tea.Cmd) {
	if paneID == "" {
		return m, nil
	}
	if m.operation != "" {
		m.setError("Operation busy", errors.New(m.operation+" is still running"))
		return m, nil
	}
	m.tmuxCursorPaneID = paneID
	m.operation = "select-pane"
	m.setStatus("Selecting pane " + paneID + "...")
	return m, m.selectPaneCmd(paneID)
}

func (m Model) quit() (tea.Model, tea.Cmd) {
	m.cancel()
	return m, tea.Quit
}

func (m Model) startOpen() (tea.Model, tea.Cmd) {
	project := m.selectedProject()
	if project == nil {
		m.setError("Open unavailable", errors.New("select a project first"))
		return m, nil
	}
	if m.operation != "" {
		m.setError("Operation busy", errors.New(m.operation+" is still running"))
		return m, nil
	}
	projectID := project.ID
	m.projectFilterGeneration++
	m.projects.ResetFilter()
	m.finishProjectSelection(projectID, true)
	m.operation = "open"
	m.setStatus("Opening " + project.Name + "...")
	return m, m.openProjectCmd(domain.OpenProjectRequest{ProjectID: projectID, Profile: m.options.DefaultProfile})
}

func (m Model) updateOpeners(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc":
		m.overlay = noOverlay
	case "q":
		return m.quit()
	case "up", "k":
		m.openerIndex = (m.openerIndex + len(m.openers) - 1) % len(m.openers)
	case "down", "j":
		m.openerIndex = (m.openerIndex + 1) % len(m.openers)
	case "enter":
		project := m.selectedProject()
		if project == nil || len(m.openers) == 0 {
			m.overlay = noOverlay
			m.setError("Open unavailable", errors.New("select a project first"))
			return m, nil
		}
		if m.operation != "" {
			m.setError("Operation busy", errors.New(m.operation+" is still running"))
			return m, nil
		}
		opener := m.openers[m.openerIndex]
		m.overlay = noOverlay
		m.operation = "open"
		m.setStatus("Opening " + project.Name + " with " + opener.Name + "...")
		return m, m.openProjectCmd(domain.OpenProjectRequest{ProjectID: project.ID, Profile: opener.ID})
	}
	return m, nil
}

func (m Model) openForm(kind overlay) (tea.Model, tea.Cmd) {
	if m.operation != "" {
		m.setError("Operation busy", errors.New(m.operation+" is still running"))
		return m, nil
	}
	m.overlay, m.inputIndex = kind, 0
	first := textinput.New()
	first.CharLimit = 512
	first.Width = max(20, m.width-16)
	if kind == createOverlay {
		first.Prompt = "Name: "
		first.Placeholder = "new-project"
		m.inputs = []textinput.Model{first}
	} else if kind == cloneOverlay {
		first.Prompt = "URL: "
		first.Placeholder = "https://host/owner/repository.git"
		directory := textinput.New()
		directory.Prompt = "Directory: "
		directory.Placeholder = "optional destination name"
		directory.CharLimit = 255
		directory.Width = max(20, m.width-16)
		m.inputs = []textinput.Model{first, directory}
	} else {
		first.Prompt = "Branch: "
		first.Placeholder = "feature/my-change"
		directory := textinput.New()
		directory.Prompt = "Directory: "
		directory.Placeholder = "optional sibling directory"
		directory.CharLimit = 255
		directory.Width = max(20, m.width-16)
		m.inputs = []textinput.Model{first, directory}
	}
	cmd := m.inputs[0].Focus()
	return m, cmd
}

func (m Model) updateForm(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc":
		m.closeForm()
		return m, nil
	case "tab", "shift+tab", "up", "down":
		m.inputs[m.inputIndex].Blur()
		if key.String() == "shift+tab" || key.String() == "up" {
			m.inputIndex = (m.inputIndex + len(m.inputs) - 1) % len(m.inputs)
		} else {
			m.inputIndex = (m.inputIndex + 1) % len(m.inputs)
		}
		return m, m.inputs[m.inputIndex].Focus()
	case "enter":
		value := strings.TrimSpace(m.inputs[0].Value())
		if value == "" {
			m.setError("Invalid form", errors.New("the first field is required"))
			return m, nil
		}
		kind := m.overlay
		projectID := m.worktreeProjectID
		directory := ""
		if len(m.inputs) > 1 {
			directory = strings.TrimSpace(m.inputs[1].Value())
		}
		m.closeForm()
		if kind == createOverlay {
			m.operation = "create"
			m.setStatus("Creating " + value + "...")
			return m, m.createProjectCmd(value)
		}
		if kind == worktreeOverlay {
			m.operation = "worktree"
			m.setStatus("Creating worktree for " + value + "...")
			return m, m.createWorktreeCmd(projectID, value, directory)
		}
		return m.startClone(value, directory)
	}

	var cmd tea.Cmd
	m.inputs[m.inputIndex], cmd = m.inputs[m.inputIndex].Update(key)
	return m, cmd
}

func (m Model) startClone(url, directory string) (tea.Model, tea.Cmd) {
	name := directory
	if name == "" {
		name, _ = gitrepo.CloneDirectoryName(url)
	}
	updates := make(chan domain.CloneProgress)
	m.clone = cloneDialog{name: name, updates: updates}
	m.overlay = cloneProgressOverlay
	m.operation = "clone"
	return m, tea.Batch(m.cloneProjectCmd(url, directory, updates), m.waitForCloneProgressCmd(updates))
}

func (m Model) updateCloneDialog(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	finished := m.clone.finished
	if finished == nil {
		return m, nil
	}
	switch key.String() {
	case "esc":
		m.overlay = noOverlay
		m.clone = cloneDialog{}
	case "enter":
		if finished.err != nil {
			return m, nil
		}
		project := finished.result.Project
		m.overlay = noOverlay
		m.clone = cloneDialog{}
		m.operation = "open"
		m.setStatus("Opening " + project.Name + "...")
		return m, m.openProjectCmd(domain.OpenProjectRequest{
			ProjectID: project.ID, Profile: m.options.DefaultProfile, SkipRepositoryUpdate: true,
		})
	}
	return m, nil
}

func (m *Model) closeForm() {
	for index := range m.inputs {
		m.inputs[index].Blur()
	}
	m.inputs = nil
	m.inputIndex = 0
	m.overlay = noOverlay
	m.worktreeProjectID = ""
}

func (m *Model) resizeChildren() {
	width := max(20, m.width-4)
	statusHeight := m.statusPanelHeight(m.width)
	height := max(4, m.height-4-statusHeight)
	switch {
	case m.width >= columnsWidth:
		width = max(20, columnWidths(m.width)[0]-4)
		height = max(4, m.height-4-m.statusPanelHeight(columnWidths(m.width)[0]))
	case m.width >= wideWidth:
		leftWidth := (m.width - 1) / 2
		width = max(20, leftWidth-4)
		height = max(4, m.height-4-m.statusPanelHeight(leftWidth))
	case m.width >= narrowWidth:
		height = max(4, m.height/2-5)
	}
	m.projects.SetSize(width, height)
	for index := range m.inputs {
		m.inputs[index].Width = max(20, m.width-16)
	}
}

func (m *Model) setStatus(status string) {
	m.status, m.statusErr = status, false
}

func (m *Model) setError(prefix string, err error) {
	m.status, m.statusErr = prefix+": "+err.Error(), true
}

func (m Model) selectedProject() *domain.Project {
	if m.projectRefiltering || m.projectSelectionUnavailable {
		return nil
	}
	item, ok := m.projects.SelectedItem().(projectItem)
	if !ok {
		return nil
	}
	project := item.project
	return &project
}

func (m Model) selectedProjectID() string {
	project := m.selectedProject()
	if project == nil {
		return ""
	}
	return project.ID
}

func (m Model) projectSelection() (string, bool) {
	if m.projectSelectionUnavailable {
		return "", true
	}
	project := m.selectedProject()
	if project == nil {
		return "", false
	}
	return project.ID, true
}

func (m *Model) selectBestProjectMatch() {
	m.projectFilterSelection = m.projects.FilterValue()
	m.projectRefiltering = false
	m.projectSelectionID = ""
	m.projectSelectionRequired = false
	m.projectSelectionUnavailable = false
	m.projects.ResetSelected()
}

func (m *Model) finishProjectSelection(projectID string, required bool) {
	m.projectFilterSelection = m.projects.FilterValue()
	m.projectSelectionID = ""
	m.projectSelectionRequired = false
	if !required {
		m.projectSelectionUnavailable = false
		m.projects.ResetSelected()
		return
	}
	if m.selectProjectByID(projectID) {
		m.projectSelectionUnavailable = false
		return
	}
	m.projects.ResetSelected()
	m.projectSelectionUnavailable = true
}

func (m *Model) selectProjectByID(projectID string) bool {
	if projectID == "" {
		return false
	}
	for index, item := range m.projects.VisibleItems() {
		project, ok := item.(projectItem)
		if ok && project.project.ID == projectID {
			m.projects.Select(index)
			return true
		}
	}
	return false
}

func (m Model) updateProjects(msg tea.Msg) (tea.Model, tea.Cmd) {
	filterValue := m.projects.FilterValue()
	filterState := m.projects.FilterState()
	var cmd tea.Cmd
	m.projects, cmd = m.projects.Update(msg)
	if m.projects.FilterValue() != filterValue {
		m.projectFilterGeneration++
	}
	if m.projectRefiltering && filterState != list.Unfiltered && m.projects.FilterState() == list.Unfiltered {
		m.projectFilterGeneration++
		m.finishProjectSelection(m.projectSelectionID, m.projectSelectionRequired)
		m.projectRefiltering = false
	}
	if m.projects.FilterState() == list.Unfiltered {
		m.projectFilterSelection = ""
	}
	if key, ok := msg.(tea.KeyMsg); ok && filterState != list.Filtering && m.projectNavigationKey(key) && len(m.projects.VisibleItems()) > 0 {
		m.projectSelectionUnavailable = false
		m.projectFilterSelection = m.projects.FilterValue()
	}
	return m, wrapProjectListCmd(cmd, m.projectFilterGeneration)
}

func (m Model) projectNavigationKey(msg tea.KeyMsg) bool {
	value := msg.String()
	if value == "ctrl+p" || value == "ctrl+n" {
		return true
	}
	for _, binding := range [][]string{
		m.projects.KeyMap.CursorUp.Keys(),
		m.projects.KeyMap.CursorDown.Keys(),
		m.projects.KeyMap.NextPage.Keys(),
		m.projects.KeyMap.PrevPage.Keys(),
		m.projects.KeyMap.GoToStart.Keys(),
		m.projects.KeyMap.GoToEnd.Keys(),
	} {
		for _, candidate := range binding {
			if candidate == value {
				return true
			}
		}
	}
	return false
}

func wrapProjectListCmd(cmd tea.Cmd, generation uint64) tea.Cmd {
	if cmd == nil {
		return nil
	}
	return func() tea.Msg {
		msg := cmd()
		switch msg := msg.(type) {
		case list.FilterMatchesMsg:
			return projectFilterMatchesMsg{generation: generation, matches: msg}
		case tea.BatchMsg:
			commands := make(tea.BatchMsg, len(msg))
			for index, command := range msg {
				commands[index] = wrapProjectListCmd(command, generation)
			}
			return commands
		default:
			return msg
		}
	}
}

func (m *Model) refreshAll() tea.Cmd {
	var commands []tea.Cmd
	if !m.projectsRefreshing {
		m.projectsRefreshing = true
		commands = append(commands, m.loadProjectsCmd())
	}
	if !m.tmuxRefreshing {
		m.tmuxRefreshing = true
		commands = append(commands, m.loadTmuxCmd())
	}
	if !m.statsRefreshing {
		m.statsRefreshing = true
		commands = append(commands, m.loadStatsCmd())
	}
	return tea.Batch(commands...)
}

func (m *Model) refreshAfterMutation(projects bool) tea.Cmd {
	var commands []tea.Cmd
	if projects {
		if m.projectsRefreshing {
			m.projectsPending = true
		} else {
			m.projectsRefreshing = true
			commands = append(commands, m.loadProjectsCmd())
		}
	}
	if m.tmuxRefreshing {
		m.tmuxPending = true
	} else {
		m.tmuxRefreshing = true
		commands = append(commands, m.loadTmuxCmd())
	}
	return tea.Batch(commands...)
}

func (m *Model) startPendingProjectsRefresh() tea.Cmd {
	if !m.projectsPending {
		return nil
	}
	m.projectsPending = false
	m.projectsRefreshing = true
	return m.loadProjectsCmd()
}

func (m *Model) startPendingTmuxRefresh() tea.Cmd {
	if !m.tmuxPending {
		return nil
	}
	m.tmuxPending = false
	m.tmuxRefreshing = true
	return m.loadTmuxCmd()
}
