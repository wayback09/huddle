package ui

import (
	"context"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"huddle/internal/agent"
	"huddle/internal/room"
)

// picker is the screen for choosing models: first an agent, then its model.
type picker struct {
	agent  string // "" while choosing the agent
	direct bool   // opened for one agent, so Esc closes instead of going back
	filter string
	cur    int
	top    int // first row on screen
	head   int // lines above the rows
	err    string
}

type modelsMsg struct {
	r   *room.Room
	id  string
	err error
}

type pickRow struct{ id, name, note string }

func (m *Model) openPicker(id string) tea.Cmd {
	m.pick = &picker{agent: id, direct: id != ""}
	m.info = ""
	if id == "" {
		return nil
	}
	return m.pickAgent(id)
}

// pickAgent shows an agent's models, asking the agent for them if needed.
func (m *Model) pickAgent(id string) tea.Cmd {
	m.pick.agent, m.pick.filter, m.pick.err, m.pick.cur, m.pick.top = id, "", "", 0, 0
	chosen, list, _ := m.r.Models(id)
	if len(list.All) == 0 {
		return m.loadModels(id)
	}
	for i, r := range m.pickRows() {
		if r.id == chosen {
			m.pick.cur = i
		}
	}
	return nil
}

func (m *Model) loadModels(id string) tea.Cmd {
	if m.loading[id] {
		return nil
	}
	m.loading[id] = true
	r := m.r
	return func() tea.Msg { return modelsMsg{r, id, r.LoadModels(context.Background(), id)} }
}

func (m *Model) pickRows() []pickRow {
	p := m.pick
	var out []pickRow
	if p.agent == "" {
		for _, a := range m.v.Agents {
			note := a.Model
			if note == "" {
				note = "its own default"
			}
			out = append(out, pickRow{a.ID, a.Label, note})
		}
		return out
	}
	chosen, list, _ := m.r.Models(p.agent)
	words := strings.Fields(strings.ToLower(p.filter))
	add := func(x agent.Model, name, note string) {
		text := strings.ToLower(name + " " + x.ID)
		for _, w := range words {
			if !strings.Contains(text, w) {
				return
			}
		}
		if x.ID == chosen {
			note = strings.TrimSpace(note + "  ✓ chosen")
		}
		out = append(out, pickRow{x.ID, room.Visible(name), room.Visible(note)})
	}
	def := ""
	for _, x := range list.All {
		if x.ID == list.Default && x.ID != "default" {
			def = "now " + x.Name
		}
	}
	add(agent.Model{}, "Its own default", def)
	for _, x := range list.All {
		if x.ID == "default" { // the first row already means this
			continue
		}
		if x.Name == "" || x.Name == x.ID {
			add(x, x.ID, "")
		} else {
			add(x, x.Name, x.ID)
		}
	}
	return out
}

func (m *Model) pickKey(k tea.KeyMsg) tea.Cmd {
	p := m.pick
	n := len(m.pickRows())
	switch k.String() {
	case "esc":
		if p.agent == "" || p.direct {
			m.pick = nil
		} else {
			*p = picker{cur: m.agent(p.agent)}
		}
		return nil
	case "ctrl+o":
		m.pick = nil
		return nil
	case "up":
		p.cur--
	case "down":
		p.cur++
	case "pgup":
		p.cur -= 10
	case "pgdown":
		p.cur += 10
	case "home":
		p.cur = 0
	case "end":
		p.cur = n - 1
	case "ctrl+r":
		if p.agent != "" {
			p.err = ""
			return m.loadModels(p.agent)
		}
	case "enter":
		return m.choose()
	case "backspace":
		if r := []rune(p.filter); len(r) > 0 {
			p.filter, p.cur = string(r[:len(r)-1]), 0
		}
	default:
		if p.agent != "" && (k.Type == tea.KeyRunes || k.Type == tea.KeySpace) {
			p.filter += strings.ReplaceAll(string(k.Runes), "\n", " ")
			p.cur = 0
			n = len(m.pickRows())
		}
	}
	p.cur = max(min(p.cur, n-1), 0)
	return nil
}

func (m *Model) choose() tea.Cmd {
	p := m.pick
	rows := m.pickRows()
	if p.cur >= len(rows) {
		return nil
	}
	if p.agent == "" {
		return m.pickAgent(rows[p.cur].id)
	}
	if err := m.r.SetModel(p.agent, rows[p.cur].id); err != nil {
		p.err = err.Error()
		return nil
	}
	m.pick, m.tab = nil, 0
	return nil
}

// pickView draws the picker in exactly h lines or fewer.
func (m *Model) pickView(w, h int) string {
	p := m.pick
	var out []string
	if p.agent == "" {
		out = append(out, "Whose model do you want to change?")
	} else {
		search := p.filter
		if search == "" {
			search = dim.Render("type to search")
		}
		out = append(out, "Model for "+m.name(p.agent)+"   "+bold.Render("Search: ")+search)
	}
	if p.err != "" {
		out = append(out, red.Render(p.err))
	}
	out = append(out, "")
	p.head = len(out)
	rows := m.pickRows()
	_, list, _ := m.r.Models(p.agent)
	if p.agent != "" && len(list.All) == 0 {
		if m.loading[p.agent] {
			out = append(out, dim.Render("Asking the agent for its models. This can take 10 to 20 seconds…"))
		}
		rows = nil
	} else if len(rows) == 0 {
		out = append(out, dim.Render("No model matches that."))
	}
	room := max(h-p.head-1, 1)
	p.top = max(min(p.top, p.cur), p.cur-room+1, 0)
	for i := p.top; i < len(rows) && i < p.top+room; i++ {
		s := "  " + rows[i].name
		if rows[i].note != "" {
			s += "  " + dim.Render(rows[i].note)
		}
		if i == p.cur {
			s = bold.Render("› " + rows[i].name)
			if rows[i].note != "" {
				s += "  " + rows[i].note
			}
		}
		out = append(out, s)
	}
	if len(rows) > room {
		out = append(out, dim.Render(fmt.Sprintf("  %d of %d", p.cur+1, len(rows))))
	}
	for i := range out {
		out[i] = ansi.Truncate(out[i], w, "…")
	}
	return strings.Join(out, "\n")
}

func (m *Model) pickHint() string {
	if m.pick.agent == "" {
		return "↑↓ move · Enter choose · Esc close"
	}
	return "↑↓ move · Enter choose · Ctrl+R refresh list · Esc back"
}
