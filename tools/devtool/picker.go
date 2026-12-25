package main

import (
	"fmt"
	"maps"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

var (
	titleStyle    = lipgloss.NewStyle().Bold(true)
	mutedStyle    = lipgloss.NewStyle().Faint(true)
	warnStyle     = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
	selectedStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Green)
)

type pickerRow struct {
	service  Service
	sources  []Source
	selected int
	saved    int // -1 when the saved checkout no longer exists
}

type picker struct {
	rows   []pickerRow
	cursor int
	apply  bool
}

// pick shows the interactive picker. It returns nil when the user cancels.
func (w *Workspace) pick() (map[string]Choice, error) {
	choices, err := w.readState()
	if err != nil {
		return nil, err
	}
	var model picker
	for _, s := range w.Services {
		sources, err := w.sources(s, choices[s.Name])
		if err != nil {
			return nil, err
		}
		row := pickerRow{service: s, sources: sources, saved: -1}
		for i, src := range sources {
			if src.Choice == choices[s.Name] {
				row.selected, row.saved = i, i
			}
		}
		model.rows = append(model.rows, row)
	}

	final, err := tea.NewProgram(model).Run()
	if err != nil {
		return nil, err
	}
	result := final.(picker)
	if !result.apply {
		return nil, nil
	}
	picked := maps.Clone(choices)
	for _, row := range result.rows {
		picked[row.service.Name] = row.sources[row.selected].Choice
	}
	return picked, nil
}

func (p picker) Init() tea.Cmd { return nil }

func (p picker) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return p, nil
	}
	switch key.String() {
	case "ctrl+c", "esc", "q":
		return p, tea.Quit
	case "enter":
		p.apply = true
		return p, tea.Quit
	case "up", "k":
		p.cursor = max(p.cursor-1, 0)
	case "down", "j":
		p.cursor = min(p.cursor+1, len(p.rows)-1)
	case "left", "h":
		p.move(-1)
	case "right", "l", "space":
		p.move(1)
	}
	return p, nil
}

func (p *picker) move(step int) {
	row := &p.rows[p.cursor]
	row.selected = (row.selected + step + len(row.sources)) % len(row.sources)
}

func (p picker) View() tea.View {
	width := 0
	for _, row := range p.rows {
		width = max(width, len(row.service.Name))
	}

	var b strings.Builder
	b.WriteString(titleStyle.Render("Run each service from") + "\n\n")
	for i, row := range p.rows {
		marker := "  "
		if i == p.cursor {
			marker = "> "
		}
		fmt.Fprintf(&b, "%s%-*s  ", marker, width, row.service.Name)
		for j, src := range row.sources {
			if j == row.selected {
				b.WriteString(selectedStyle.Render("[" + src.Name + "]"))
			} else {
				b.WriteString(mutedStyle.Render(" " + src.Name + " "))
			}
			b.WriteString(" ")
		}
		if row.selected != row.saved {
			b.WriteString(warnStyle.Render("changed"))
		}
		b.WriteString("\n")
	}

	current := p.rows[p.cursor]
	src := current.sources[current.selected]
	detail := src.Detail
	if src.Branch != "" {
		detail += " on " + src.Branch
	}
	fmt.Fprintf(&b, "\n%s\n", detail)
	b.WriteString(mutedStyle.Render("up/down service   left/right source   enter apply   q cancel") + "\n")
	return tea.NewView(b.String())
}
