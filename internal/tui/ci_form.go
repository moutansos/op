package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
)

type ciField struct {
	pullrequest.CIParameter
	input  textinput.Model
	edited bool
}

type ciRunForm struct {
	fields    []ciField // the first field is always the ref
	loadedRef string
	focus     int
	choosing  bool
	choice    int
	marked    []string // uncommitted Azure stringList selections
}

func newCIField(param pullrequest.CIParameter) ciField {
	input := textinput.New()
	input.Cursor.SetMode(cursor.CursorStatic)
	input.Prompt = ""
	input.Placeholder = param.Type
	if strings.ContainsAny(param.Default, "\n\t") {
		// Preserve multi-line defaults at the forge instead of silently
		// replacing their newlines with spaces in a single-line editor.
		input.Placeholder = "(use workflow default)"
	} else {
		input.SetValue(param.Default)
	}
	input.CursorEnd()
	return ciField{CIParameter: param, input: input}
}

func (m *ciModel) startForm(index int) tea.Cmd {
	m.fromPicker = m.screen == ciWorkflows
	m.workflow, m.screen, m.err = index, ciForm, nil
	w := m.snapshot.Workspace
	ref := w.UpstreamBranch
	if ref == "" {
		ref = w.Branch
	}
	field := newCIField(pullrequest.CIParameter{Name: "Ref", Type: "branch or tag", Required: true, Default: ref})
	m.form = ciRunForm{fields: []ciField{field}}
	m.form.resize(m.width)
	m.form.selectField(0)
	if ref == "" {
		return nil
	}
	return m.load()
}

func (f *ciRunForm) ref() string { return strings.TrimSpace(f.fields[0].input.Value()) }

func (f *ciRunForm) setParameters(params []pullrequest.CIParameter, width int) {
	f.loadedRef = f.ref()
	f.fields = f.fields[:1]
	for _, param := range params {
		f.fields = append(f.fields, newCIField(param))
	}
	f.resize(width)
}

func (f *ciRunForm) selectField(i int) {
	f.fields[f.focus].input.Blur()
	f.focus = (i + len(f.fields)) % len(f.fields)
	field := &f.fields[f.focus]
	if len(field.Options) == 0 {
		field.input.Focus()
	}
}

func (f *ciRunForm) resize(width int) {
	for i := range f.fields {
		input := &f.fields[i].input
		input.Width = max(1, width-f.labelWidth(width)-5)
		input.SetCursor(input.Position())
	}
}

func (f *ciRunForm) labelWidth(width int) int {
	return min(30, max(6, width/3))
}

func (m *ciModel) updateForm(msg tea.Msg) tea.Cmd {
	f := &m.form
	field := &f.fields[f.focus]
	if key, ok := msg.(tea.KeyMsg); ok {
		if f.choosing {
			m.err = nil
			f.choiceKey(key.String(), m.bodyHeight())
			return nil
		}
		switch key.Type {
		case tea.KeyTab, tea.KeyShiftTab, tea.KeyDown, tea.KeyUp, tea.KeyEnter, tea.KeyCtrlS:
			if m.cancelRead != nil {
				return nil
			}
			if f.ref() == "" {
				m.err = errors.New("Enter a branch or tag.")
				return nil
			}
			// Never submit fields from a different ref, even when the user
			// presses Ctrl+S immediately after changing branches.
			if f.loadedRef != f.ref() {
				return m.load()
			}
			if key.Type == tea.KeyCtrlS {
				return m.submit()
			}
			m.err = nil
			if key.Type == tea.KeyEnter && len(field.Options) > 0 {
				f.openChoices()
			} else if key.Type == tea.KeyShiftTab || key.Type == tea.KeyUp {
				f.selectField(f.focus - 1)
			} else {
				f.selectField(f.focus + 1)
			}
			return nil
		}
		if len(field.Options) > 0 {
			m.err = nil
			switch key.String() {
			case " ", "right":
				f.openChoices()
			case "backspace":
				field.input.SetValue(field.Default)
			}
			return nil
		}
	}
	before := field.input.Value()
	var cmd tea.Cmd
	field.input, cmd = field.input.Update(msg)
	if field.input.Value() != before {
		field.edited = true
		m.err = nil
		if f.focus == 0 && m.cancelRead != nil {
			m.cancelRead()
			m.cancelRead = nil
		}
	}
	return cmd
}

func (f *ciRunForm) openChoices() {
	field := f.fields[f.focus]
	f.choosing = true
	f.choice = max(0, slices.Index(field.Options, field.input.Value()))
	f.marked = nil
	if field.Type == "stringList" {
		_ = json.Unmarshal([]byte(field.input.Value()), &f.marked)
	}
}

func (f *ciRunForm) choiceKey(key string, height int) {
	field := &f.fields[f.focus]
	option := field.Options[f.choice]
	switch key {
	case "esc":
		f.choosing = false
	case " ":
		if field.Type == "stringList" {
			if i := slices.Index(f.marked, option); i >= 0 {
				f.marked = slices.Delete(f.marked, i, i+1)
			} else {
				f.marked = append(f.marked, option)
			}
			return
		}
		fallthrough
	case "enter":
		if field.Type == "stringList" {
			data, _ := json.Marshal(append([]string{}, f.marked...))
			option = string(data)
		}
		field.input.SetValue(option)
		field.edited = true
		f.choosing = false
	default:
		f.choice = max(0, min(len(field.Options)-1, scrollPosition(key, f.choice, height)))
	}
}

func (m *ciModel) submit() tea.Cmd {
	f := &m.form
	ctx, service, w, id := m.ctx, m.service, m.snapshot.Workspace, m.workflows[m.workflow].ID
	d := pullrequest.Dispatch{Ref: f.ref(), Inputs: make(map[string]any)}
	for i, field := range f.fields[1:] {
		value := field.input.Value()
		if value == "" && field.edited && !field.Required && field.Type == "string" && len(field.Options) == 0 {
			// An explicit empty string overrides a non-empty default.
			d.Inputs[field.Name] = ""
			continue
		}
		if value == "" && (!field.Required || (field.HasDefault && strings.ContainsAny(field.Default, "\n\t"))) {
			continue
		}
		v, err := field.value(value, w.Forge == pullrequest.ForgeAzureDevOps)
		if err != nil {
			m.err = fmt.Errorf("%s: %w", field.Name, err)
			f.selectField(i + 1)
			return nil
		}
		d.Inputs[field.Name] = v
	}
	m.err, m.posting = nil, true
	return func() tea.Msg { return ciDispatched{service.Dispatch(ctx, w, id, d)} }
}

func (field ciField) value(text string, azure bool) (any, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("a value is required")
	}
	if len(field.Options) > 0 && field.Type != "stringList" && !slices.Contains(field.Options, text) {
		return nil, errors.New("select a listed value")
	}
	switch field.Type {
	case "number":
		var n json.Number
		if err := json.Unmarshal([]byte(text), &n); err != nil || n == "" || n.String() != text {
			return nil, errors.New("enter a number")
		}
		if azure {
			return n, nil
		}
	case "boolean":
		if azure {
			return text == "true", nil
		}
	case "stringList", "object", "step", "stepList", "job", "jobList", "deployment", "deploymentList", "stage", "stageList":
		if azure {
			if !json.Valid([]byte(text)) {
				return nil, errors.New("enter valid JSON")
			}
			return json.RawMessage(text), nil
		}
	}
	return text, nil
}

func (f *ciRunForm) view(width, height int) (body []string, status, help string) {
	current := f.fields[f.focus]
	if f.choosing {
		body = ciRows(len(current.Options), f.choice, width, height, true, func(i int) string {
			option := current.Options[i]
			if current.Type == "stringList" {
				if slices.Contains(f.marked, option) {
					return "[x] " + option
				}
				return "[ ] " + option
			}
			if option == current.input.Value() {
				return "● " + option
			}
			return "  " + option
		})
		status = fmt.Sprintf("%s · %d/%d · %s", current.Name, f.choice+1, len(current.Options), current.Options[f.choice])
		help = keyHints(width, "enter", "select", "esc", "cancel", "↑↓", "move")
		if current.Type == "stringList" {
			help = keyHints(width, "space", "toggle", "enter", "apply", "esc", "cancel")
		}
		return
	}
	count := len(f.fields)
	if f.loadedRef != f.ref() {
		count = 1
	}
	body = ciRows(count, f.focus, width, height, false, func(i int) string {
		field := f.fields[i]
		label := field.Name
		if field.Label != "" {
			label = field.Label
		}
		if field.Required {
			label += " *"
		}
		prefix := "  "
		if i == f.focus {
			prefix, label = prHeadingStyle.Render("› "), prHeadingStyle.Render(label)
		}
		value := field.input.View()
		if len(field.Options) > 0 {
			value = field.input.Value()
			if value == "" {
				value = "Select…"
			}
			value = prHeadingStyle.Render("▾ ") + value
		}
		return prefix + pad(label, f.labelWidth(width)) + "  " + value
	})
	help = keyHints(width, "tab", "field", "ctrl+s", "run", "esc", "cancel", "↑↓", "move")
	if f.loadedRef == "" || f.loadedRef != f.ref() {
		status = "Enter a ref, then press enter to load parameters."
		help = keyHints(width, "enter", "load parameters", "esc", "cancel")
	} else if f.focus == 0 {
		status = fmt.Sprintf("%d parameters · * required · edit ref and press enter to reload", len(f.fields)-1)
	} else {
		status = current.Name + " · " + current.Type
		if current.Required {
			status += " · required"
		}
		if current.Description != "" {
			status += " · " + current.Description
		}
		if len(current.Options) > 0 {
			help = keyHints(width, "enter", "options", "tab", "field", "ctrl+s", "run", "esc", "cancel")
		}
	}
	return body, ansi.Truncate(status, width, "…"), help
}
