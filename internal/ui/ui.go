// Package ui is the terminal screen: agent list, chat, activity and input.
package ui

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"huddle/internal/config"
	"huddle/internal/room"
)

const sideWidth = 20

// Keys that answer a question are ignored for a moment after it appears, so
// that a question popping up while you type is not answered by accident.
const askGuard = 700 * time.Millisecond

var (
	dim    = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "243", Dark: "245"})
	bold   = lipgloss.NewStyle().Bold(true)
	red    = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "160", Dark: "203"})
	yellow = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "130", Dark: "221"})
	code   = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "24", Dark: "152"})
	line   = lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "250", Dark: "240"})
	youCol = lipgloss.AdaptiveColor{Light: "28", Dark: "114"}
	cols   = []lipgloss.AdaptiveColor{{Light: "166", Dark: "215"}, {Light: "25", Dark: "117"}, {Light: "90", Dark: "177"}, {Light: "30", Dark: "80"}, {Light: "125", Dark: "211"}}
)

type (
	changedMsg struct{ r *room.Room }
	redrawMsg  struct{}
	tickMsg    struct{}
	closedMsg  struct{ then tea.Cmd }
	openedMsg  struct {
		r   *room.Room
		err error
	}
)

type Model struct {
	cfg      config.Config
	r        *room.Room
	v        room.View
	w, h     int
	in       textarea.Model
	vp       viewport.Model
	tab      int // 0 is the chat, then one per agent
	to       []string
	info     string // output of a local command, shown until the next key action
	lines    []string
	cacheW   int
	pending  bool // a redraw is already on its way
	askID    int
	askSince time.Time
	quitAsk  bool
	closing  string
	pick     *picker
	loading  map[string]bool // agents being asked for their models
}

func New(cfg config.Config, r *room.Room) *Model {
	in := textarea.New()
	in.Prompt = "> "
	in.ShowLineNumbers = false
	in.CharLimit = 0
	in.SetHeight(1)
	in.KeyMap.InsertNewline.SetKeys("alt+enter", "ctrl+j")
	in.FocusedStyle.CursorLine = lipgloss.NewStyle()
	in.Focus()
	m := &Model{cfg: cfg, in: in, vp: viewport.New(1, 1), loading: map[string]bool{}}
	m.use(r)
	return m
}

// use switches the screen to a room.
func (m *Model) use(r *room.Room) {
	m.r, m.v = r, r.View()
	m.tab, m.lines, m.info, m.pick = 0, nil, "", nil
	m.loading = map[string]bool{}
	m.to = []string{m.v.Agents[0].ID}
	for i := len(m.v.Log) - 1; i >= 0; i-- {
		if x := m.v.Log[i]; x.From == room.You && m.agent(x.To) >= 0 {
			m.to = []string{x.To}
			break
		}
	}
}

// Room returns the room on screen, which may have changed since New.
func (m *Model) Room() *room.Room { return m.r }

func (m *Model) agent(id string) int {
	for i, a := range m.v.Agents {
		if a.ID == id {
			return i
		}
	}
	return -1
}

func listen(r *room.Room) tea.Cmd {
	return func() tea.Msg { <-r.Changed(); return changedMsg{r} }
}

func tick() tea.Cmd { return tea.Tick(time.Second, func(time.Time) tea.Msg { return tickMsg{} }) }

func (m *Model) Init() tea.Cmd { return tea.Batch(textarea.Blink, listen(m.r), tick()) }

func (m *Model) busy() bool {
	for _, a := range m.v.Agents {
		if a.State == room.Working || a.State == room.Starting {
			return true
		}
	}
	return false
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.refresh()
		return m, nil
	case changedMsg:
		if msg.r != m.r {
			return m, nil
		}
		if m.pending { // draw at most ten times a second
			return m, listen(m.r)
		}
		m.pending = true
		return m, tea.Batch(listen(m.r), tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg { return redrawMsg{} }))
	case redrawMsg:
		m.pending = false
		m.refresh()
		return m, nil
	case tickMsg:
		if m.busy() {
			m.refresh()
		}
		return m, tick()
	case modelsMsg:
		if msg.r == m.r {
			delete(m.loading, msg.id)
			if msg.err != nil && m.pick != nil && m.pick.agent == msg.id {
				m.pick.err = "Could not get the models: " + room.Visible(msg.err.Error()) + ". Press Ctrl+R to try again."
			}
			m.refresh()
		}
		return m, nil
	case tea.MouseMsg:
		if m.closing != "" {
			return m, nil
		}
		return m, m.mouse(msg)
	case closedMsg:
		return m, msg.then
	case openedMsg:
		m.closing = ""
		var cmd tea.Cmd
		if msg.r != nil {
			m.use(msg.r)
			cmd = listen(m.r)
		}
		if msg.err != nil {
			m.info = "Could not open that chat: " + msg.err.Error()
		}
		m.refresh()
		return m, cmd
	case tea.KeyMsg:
		if m.closing != "" {
			return m, nil
		}
		return m.key(msg)
	}
	var cmd tea.Cmd
	m.in, cmd = m.in.Update(msg)
	return m, cmd
}

func (m *Model) key(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	name := k.String()
	if name != "ctrl+c" {
		m.quitAsk = false
	}
	if m.pick != nil && name != "ctrl+c" {
		cmd := m.pickKey(k)
		m.refresh()
		if m.pick == nil {
			m.vp.GotoBottom()
		}
		return m, cmd
	}
	if m.in.Value() == "" && !k.Paste && time.Since(m.askSince) > askGuard {
		if len(m.v.Asks) > 0 {
			a := m.v.Asks[0]
			switch {
			case name == "y":
				m.r.Answer(a.ID, true, false)
				return m, nil
			case name == "a" && a.Rule != "":
				m.r.Answer(a.ID, true, true)
				return m, nil
			case name == "n":
				m.r.Answer(a.ID, false, false)
				return m, nil
			}
		} else if m.v.Paused && (name == "y" || name == "n") {
			m.r.Continue(name == "y")
			return m, nil
		}
	}
	switch name {
	case "ctrl+c":
		if m.busy() && !m.quitAsk {
			m.quitAsk = true
			m.info = "An agent is still working. Press Ctrl+C again to quit anyway."
			m.refresh()
			return m, nil
		}
		return m.quit()
	case "esc":
		if m.info != "" {
			m.info = ""
		} else if !m.r.Stop() {
			m.tab = 0
		}
		m.refresh()
		return m, nil
	case "tab", "shift+tab":
		n := len(m.v.Agents) + 1
		if name == "tab" {
			m.tab = (m.tab + 1) % n
		} else {
			m.tab = (m.tab + n - 1) % n
		}
		m.info = ""
		m.refresh()
		m.vp.GotoBottom()
		return m, nil
	case "ctrl+o":
		cmd := m.openPicker("")
		m.refresh()
		return m, cmd
	case "up", "down":
		if m.in.Height() == 1 { // in a longer message they move the cursor
			if name == "up" {
				m.vp.ScrollUp(2)
			} else {
				m.vp.ScrollDown(2)
			}
			return m, nil
		}
	case "pgup", "pgdown", "ctrl+home", "ctrl+end":
		switch name {
		case "pgup":
			m.vp.HalfPageUp()
		case "pgdown":
			m.vp.HalfPageDown()
		case "ctrl+home":
			m.vp.GotoTop()
		case "ctrl+end":
			m.vp.GotoBottom()
		}
		return m, nil
	case "enter":
		text := strings.TrimSpace(m.in.Value())
		if text == "" {
			return m, nil
		}
		m.info = ""
		cmd, ok := m.submit(text)
		if ok {
			m.in.Reset()
			m.tab = 0
		}
		m.refresh()
		if ok {
			m.vp.GotoBottom()
		}
		return m, cmd
	}
	var cmd tea.Cmd
	m.in, cmd = m.in.Update(k)
	m.refresh()
	return m, cmd
}

// mouse scrolls with the wheel. A click on an agent opens its models.
func (m *Model) mouse(e tea.MouseMsg) tea.Cmd {
	x0 := m.w - m.mainWidth()
	var cmd tea.Cmd
	switch {
	case e.Button == tea.MouseButtonWheelUp && m.pick != nil:
		m.pick.cur = max(m.pick.cur-1, 0)
	case e.Button == tea.MouseButtonWheelDown && m.pick != nil:
		m.pick.cur = max(min(m.pick.cur+1, len(m.pickRows())-1), 0)
	case e.Button == tea.MouseButtonWheelUp:
		m.vp.ScrollUp(3)
		return nil
	case e.Button == tea.MouseButtonWheelDown:
		m.vp.ScrollDown(3)
		return nil
	case e.Action != tea.MouseActionPress || e.Button != tea.MouseButtonLeft:
		return nil
	case e.X < x0:
		i := e.Y - 1
		if m.sideModels() {
			i /= 2
		}
		if e.Y < 1 || i >= len(m.v.Agents) {
			return nil
		}
		cmd = m.openPicker(m.v.Agents[i].ID)
	case m.pick != nil:
		i := e.Y - 1 - m.pick.head + m.pick.top
		if e.Y-1 < m.pick.head || e.Y-1 >= m.vp.Height || i >= len(m.pickRows()) {
			return nil
		}
		m.pick.cur = i
		cmd = m.choose()
	default:
		return nil
	}
	m.refresh()
	return cmd
}

// sideModels reports whether there is space for model names under the agents.
func (m *Model) sideModels() bool { return m.h >= 2*len(m.v.Agents)+5 }

func (m *Model) quit() (tea.Model, tea.Cmd) {
	m.closing = "Closing the agents…"
	return m, m.closeRoom(tea.Quit)
}

func (m *Model) closeRoom(then tea.Cmd) tea.Cmd {
	r := m.r
	return func() tea.Msg { r.Close(); return closedMsg{then} }
}

// parseTo splits "@claude @agy do this" into names and text.
func parseTo(text string, agents []room.AgentView) (to []string, rest string, err error) {
	rest = text
	for strings.HasPrefix(rest, "@") {
		word, tail, _ := strings.Cut(rest, " ")
		if i := strings.IndexByte(word, '\n'); i >= 0 {
			word, tail = rest[:i], rest[i+1:]
		}
		name := strings.ToLower(strings.TrimRight(word[1:], ",:"))
		found := false
		for _, a := range agents {
			if name == "all" || name == strings.ToLower(a.ID) || name == strings.ToLower(a.Label) {
				found = true
				dup := false
				for _, t := range to {
					dup = dup || t == a.ID
				}
				if !dup {
					to = append(to, a.ID)
				}
			}
		}
		if !found {
			var names []string
			for _, a := range agents {
				names = append(names, "@"+a.ID)
			}
			return nil, "", fmt.Errorf("there is no agent called %s. Try %s or @all", word, strings.Join(names, ", "))
		}
		rest = strings.TrimSpace(tail)
	}
	return to, rest, nil
}

// submit handles a line of input. It returns false to keep the text for fixing.
func (m *Model) submit(text string) (tea.Cmd, bool) {
	if strings.HasPrefix(text, "/") {
		word, arg, _ := strings.Cut(text, " ")
		if !strings.Contains(word[1:], "/") { // "/home/x is wrong" is a message
			return m.command(word, strings.TrimSpace(arg))
		}
	}
	to, rest, err := parseTo(text, m.v.Agents)
	if err != nil {
		m.info = err.Error()
		return nil, false
	}
	if len(to) > 0 {
		m.to = to
	}
	if rest == "" { // only a name: talk to them from now on
		return nil, true
	}
	if err := m.r.Send(m.to, rest); err != nil {
		m.info = err.Error()
		return nil, false
	}
	return nil, true
}

const help = `Write a message and press Enter. Start with @name (or @all) to choose who gets it.

Tab          see what each agent is doing    Esc      stop the working agent
Up/Down      scroll (also the mouse wheel)   Ctrl+C   quit
Ctrl+O       choose models                   Alt+Enter  new line

/new                      start a new chat in this folder
/rooms, /rooms 2          list old chats, or open number 2
/handoff @agy [note]      move the latest task to another agent
/limit 20                 agent-to-agent messages before Huddle checks with you
/model, /model claude     choose a model (or click an agent on the left)
/quit`

func (m *Model) command(word, arg string) (tea.Cmd, bool) {
	fail := func(s string) (tea.Cmd, bool) { m.info = s; return nil, false }
	switch word {
	case "/help":
		m.info = help
	case "/quit", "/exit":
		_, c := m.quit()
		return c, true
	case "/new":
		return m.swap(func() (*room.Room, error) { return room.New(m.cfg, m.v.Dir) }), true
	case "/rooms":
		all := room.List(m.cfg.DataDir)
		if arg == "" {
			if len(all) == 0 {
				m.info = "There are no saved chats yet."
				return nil, true
			}
			var b strings.Builder
			b.WriteString("Saved chats. Open one with /rooms and its number.\n")
			for i, x := range all {
				if i == 20 {
					fmt.Fprintf(&b, "\n… and %d older", len(all)-20)
					break
				}
				here := ""
				if x.ID == m.v.ID {
					here = "  (this one)"
				}
				fmt.Fprintf(&b, "\n%2d  %s  %s  %s%s", i+1, x.Updated.Format("2 Jan 15:04"), x.Title, room.View{Dir: x.Dir}.Name(), here)
			}
			m.info = b.String()
			return nil, true
		}
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 || n > len(all) {
			return fail("Pick a number from the /rooms list.")
		}
		if all[n-1].ID == m.v.ID {
			return fail("That chat is already open.")
		}
		return m.swap(func() (*room.Room, error) { return room.Open(m.cfg, all[n-1].ID) }), true
	case "/limit":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 {
			return fail("Give a number, for example: /limit 20")
		}
		m.r.SetLimit(n)
	case "/handoff":
		name, note, _ := strings.Cut(arg, " ")
		if name == "" {
			return fail("Say who should take over, for example: /handoff @agy")
		}
		if err := m.r.HandOff(name, strings.TrimSpace(note)); err != nil {
			return fail(err.Error())
		}
		if to, _, err := parseTo("@"+strings.TrimPrefix(name, "@"), m.v.Agents); err == nil {
			m.to = to
		}
	case "/model", "/models":
		name, model, _ := strings.Cut(arg, " ")
		if name == "" {
			return m.openPicker(""), true
		}
		to, _, err := parseTo("@"+strings.TrimPrefix(name, "@"), m.v.Agents)
		if err != nil || len(to) != 1 {
			return fail("There is no agent called " + name + ".")
		}
		if model = strings.TrimSpace(model); model == "" {
			return m.openPicker(to[0]), true
		}
		_, list, _ := m.r.Models(to[0])
		id, known := model, len(list.All) == 0
		for _, x := range list.All {
			if strings.EqualFold(model, x.ID) || strings.EqualFold(model, x.Name) {
				id, known = x.ID, true
			}
		}
		if model == "default" {
			id, known = "", true
		}
		if !known {
			return fail("There is no model called " + model + ". Type /model " + name + " to pick from the list.")
		}
		if err := m.r.SetModel(to[0], id); err != nil {
			return fail(err.Error())
		}
	default:
		return fail("There is no command " + word + ". Type /help to see them all.")
	}
	return nil, true
}

func (m *Model) swap(open func() (*room.Room, error)) tea.Cmd {
	m.closing = "Closing the agents…"
	old, cfg, dir := m.r, m.cfg, m.v.Dir
	return func() tea.Msg {
		old.Close()
		r, err := open()
		if err != nil { // the old room is closed, so give a fresh one
			fresh, e2 := room.New(cfg, dir)
			if e2 != nil {
				return openedMsg{err: err}
			}
			return openedMsg{r: fresh, err: err}
		}
		return openedMsg{r: r}
	}
}

func (m *Model) name(id string) string {
	if id == room.You {
		return lipgloss.NewStyle().Bold(true).Foreground(youCol).Render("You")
	}
	if i := m.agent(id); i >= 0 {
		return lipgloss.NewStyle().Bold(true).Foreground(cols[i%len(cols)]).Render(m.v.Agents[i].Label)
	}
	return bold.Render(id)
}

var (
	boldRe = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	fileRe = regexp.MustCompile(`\[([^\]\n]+)\]\(file://[^)\n]*\)`)
	codeRe = regexp.MustCompile("`([^`\n]+)`")
)

// markdown styles the few marks agents use most.
func markdown(s string) string {
	out := strings.Split(s, "\n")
	fence := false
	for i, l := range out {
		switch {
		case strings.HasPrefix(strings.TrimSpace(l), "```"):
			fence = !fence
			out[i] = dim.Render(l)
		case fence:
			out[i] = code.Render(l)
		case strings.HasPrefix(l, "#"):
			out[i] = bold.Render(strings.TrimSpace(strings.TrimLeft(l, "#")))
		default:
			l = fileRe.ReplaceAllString(l, "$1") // agy links every file it names
			l = codeRe.ReplaceAllStringFunc(l, func(x string) string { return code.Render(strings.Trim(x, "`")) })
			out[i] = boldRe.ReplaceAllStringFunc(l, func(x string) string { return bold.Render(strings.Trim(x, "*")) })
		}
	}
	return strings.Join(out, "\n")
}

func wrap(s string, w int) string { return ansi.Wrap(s, max(w, 1), "") }

func indent(s string, n int) string {
	p := strings.Repeat(" ", n)
	return p + strings.ReplaceAll(s, "\n", "\n"+p)
}

func (m *Model) message(x room.Message, w int) string {
	at := dim.Render("  " + x.Time.Format("15:04"))
	body := indent(wrap(markdown(x.Text), w-2), 2)
	switch x.Kind {
	case room.KindSystem:
		return dim.Render(wrap("· "+x.Text, w))
	case room.KindError:
		who := ""
		if x.From != "huddle" {
			who = m.name(x.From) + " "
		}
		return who + red.Render(wrap("✗ "+x.Text, w-ansi.StringWidth(who)))
	case room.KindNote:
		return m.name(x.From) + at + "\n" + body
	case room.KindAsk:
		return m.name(x.From) + " → " + m.name(x.To) + dim.Render(" asks") + at + "\n" + body
	case room.KindAnswer:
		return m.name(x.From) + " → " + m.name(x.To) + dim.Render(" answers") + at + "\n" + body
	case room.KindHandover:
		return m.name(x.From) + " ⇒ " + m.name(x.To) + dim.Render(" hands over") + at + "\n" + body
	}
	return m.name(x.From) + " → " + m.name(x.To) + at + "\n" + body
}

func (m *Model) activity(i, w int) string {
	a := m.v.Agents[i]
	acts := m.r.ActivityOf(a.ID)
	if len(acts) == 0 {
		return dim.Render(wrap(a.Label+" has not done anything yet since Huddle was opened.", w))
	}
	var out []string
	for _, x := range acts {
		switch x.Kind {
		case "turn":
			out = append(out, line.Render(strings.Repeat("─", w)), bold.Render(wrap(x.Text, w)))
		case "thought":
			out = append(out, dim.Italic(true).Render(wrap(strings.TrimSpace(x.Text), w)))
		case "tool":
			head, rest, _ := strings.Cut(x.Text, "\n")
			s := yellow.Render(wrap("▸ "+head, w))
			if rest != "" {
				ls := strings.Split(rest, "\n")
				if len(ls) > 15 {
					ls = append(ls[:15:15], fmt.Sprintf("… %d more lines", len(ls)-15))
				}
				s += "\n" + dim.Render(indent(wrap(strings.Join(ls, "\n"), w-2), 2))
			}
			out = append(out, s)
		case "error":
			out = append(out, red.Render(wrap("✗ "+x.Text, w)))
		default:
			out = append(out, wrap(markdown(strings.TrimSpace(x.Text)), w))
		}
	}
	return strings.Join(out, "\n\n")
}

// question draws whatever is waiting for the user, or "".
func (m *Model) question(w, maxLines int) string {
	if len(m.v.Asks) == 0 {
		if m.v.Paused {
			return yellow.Render(wrap(fmt.Sprintf("⏸ The agents reached the limit of %d messages to each other.", m.v.Limit), w)) +
				"\n" + bold.Render("[y] let them continue  [n] stop here")
		}
		return ""
	}
	a := m.v.Asks[0]
	var head, detail string
	switch {
	case a.P.Command != "":
		head, detail = " wants to run this command:", room.Visible(a.P.Command)
	case a.P.Edit:
		head = " wants to edit " + room.Visible(strings.Join(a.P.Paths, ", "))
		detail = a.P.Detail
	default:
		head, detail = " wants to use "+room.Visible(a.P.Title), a.P.Detail
	}
	top := yellow.Render("⚠ ") + m.name(a.Agent) + head
	if n := len(m.v.Asks); n > 1 {
		top += dim.Render(fmt.Sprintf("  (1 of %d)", n))
	}
	s := wrap(top, w)
	keys := "[y] allow  [n] deny"
	if a.Rule != "" {
		keys = "[y] allow  [a] always allow " + a.Rule + "  [n] deny"
	}
	keys = bold.Render(wrap(keys, w))
	if detail != "" {
		ls := strings.Split(wrap(detail, w-2), "\n")
		room := max(maxLines-lipgloss.Height(s)-lipgloss.Height(keys)-1, 1)
		if len(ls) > room { // never let a long request look like a short one
			more := len(ls) - room
			ls = append(ls[:room:room], red.Render(fmt.Sprintf("… %d more lines not shown (make the window taller to see them)", more)))
		}
		s += "\n" + indent(code.Render(strings.Join(ls, "\n")), 2)
	}
	return s + "\n" + keys
}

func (m *Model) status(w int) string {
	for _, a := range m.v.Agents {
		if a.State != room.Working && a.State != room.Starting {
			continue
		}
		s := a.Live
		if a.State == room.Starting {
			s = "starting"
		} else if s == "" {
			s = "waiting for the model"
		}
		return ansi.Truncate(m.name(a.ID)+dim.Render(fmt.Sprintf(" %s  %s", time.Since(a.Since).Truncate(time.Second), s)), w, "…")
	}
	return dim.Render(ansi.Truncate("Tab: activity · Ctrl+O: models · Esc: stop · /help", w, "…"))
}

func (m *Model) mainWidth() int {
	if m.w < 60 {
		return m.w
	}
	return m.w - sideWidth - 2
}

// bottom is everything under the chat: question, status and input.
func (m *Model) bottom() string {
	w := m.mainWidth()
	rule := line.Render(strings.Repeat("─", max(w, 1)))
	if m.pick != nil {
		hint := dim.Render(ansi.Truncate(m.pickHint(), w, "…"))
		if len(m.v.Asks) > 0 {
			hint = yellow.Render(ansi.Truncate("⚠ An agent is waiting for your answer. Press Esc to go back.", w, "…")) + "\n" + hint
		}
		return rule + "\n" + hint
	}
	parts := []string{}
	if q := m.question(w, m.h/2); q != "" {
		parts = append(parts, rule, q)
	}
	return strings.Join(append(parts, rule, m.status(w), m.in.View()), "\n")
}

func (m *Model) refresh() {
	if m.w == 0 {
		return
	}
	m.v = m.r.View()
	id := 0
	if len(m.v.Asks) > 0 {
		id = m.v.Asks[0].ID
	} else if m.v.Paused {
		id = -1
	}
	if id != m.askID {
		m.askID, m.askSince = id, time.Now()
	}
	w := m.mainWidth()
	names := []string{}
	for _, t := range m.to {
		if i := m.agent(t); i >= 0 {
			names = append(names, m.v.Agents[i].Label)
		}
	}
	m.in.Placeholder = "Message " + strings.Join(names, ", ") + " (or @name …)"
	m.in.SetWidth(w)
	m.in.SetHeight(min(max(lipgloss.Height(wrap(m.in.Value(), w-4)), 1), 6))

	stick := m.vp.AtBottom()
	var body string
	if m.tab == 0 {
		if m.cacheW != w {
			m.lines, m.cacheW = nil, w
		}
		if len(m.lines) > len(m.v.Log) {
			m.lines = nil
		}
		for _, x := range m.v.Log[len(m.lines):] {
			m.lines = append(m.lines, m.message(x, w))
		}
		body = strings.Join(m.lines, "\n\n")
		if len(m.lines) == 0 && m.info == "" {
			body = dim.Render(wrap("Write a message below to begin. Agents work in this folder and ask you before they edit files or run commands.\n\nType /help for keys and commands.", w))
			if l := logo(w, m.h); l != "" {
				body = "\n" + l + "\n\n" + body
			}
		}
		if m.info != "" {
			body = strings.TrimLeft(body+"\n\n"+wrap(m.info, w), "\n")
			stick = true
		}
	} else {
		body = m.activity(m.tab-1, w)
		if m.info != "" {
			body, stick = body+"\n\n"+wrap(m.info, w), true
		}
	}
	m.vp.Width = w
	m.vp.Height = max(m.h-1-lipgloss.Height(m.bottom()), 1)
	if m.pick != nil {
		m.vp.SetContent(m.pickView(w, m.vp.Height))
		m.vp.GotoTop()
		return
	}
	m.vp.SetContent(body)
	if stick || m.vp.PastBottom() {
		m.vp.GotoBottom()
	}
}

// shortModel drops the provider, which the narrow list has no space for.
func shortModel(s string) string {
	if i := strings.LastIndex(s, " / "); i >= 0 {
		s = s[i+3:]
	}
	return strings.TrimSuffix(s, " (recommended)")
}

func (m *Model) side() string {
	var out []string
	for i, a := range m.v.Agents {
		dot, word := "○", string(a.State)
		switch a.State {
		case room.Working, room.Starting:
			dot = "●"
		case room.Off:
			word = ""
		}
		if a.Waiting > 0 {
			word = strings.TrimSpace(fmt.Sprintf("%s +%d", word, a.Waiting))
		}
		name := lipgloss.NewStyle().Foreground(cols[i%len(cols)]).Render(dot + " " + a.Label)
		if m.tab == i+1 {
			name = lipgloss.NewStyle().Reverse(true).Render(dot + " " + a.Label)
		}
		out = append(out, ansi.Truncate(name+" "+dim.Render(word), sideWidth, "…"))
		if m.sideModels() {
			out = append(out, dim.Render(ansi.Truncate("  "+shortModel(a.Model), sideWidth-1, "…")))
		}
	}
	out = append(out, "", dim.Render(fmt.Sprintf("Messages %d/%d", min(m.v.Count, m.v.Limit), m.v.Limit)))
	return strings.Join(out, "\n")
}

func (m *Model) View() string {
	if m.w == 0 {
		return ""
	}
	if m.closing != "" {
		return m.closing
	}
	w := m.mainWidth()
	what := "Chat"
	if m.pick != nil {
		what = "Models"
	} else if m.tab > 0 {
		what = m.v.Agents[m.tab-1].Label + "'s activity"
	}
	title := bold.Render(what) + dim.Render(" · "+m.v.Name())
	if m.pick == nil && !m.vp.AtBottom() {
		title += yellow.Render("  ↓ more below")
	}
	main := ansi.Truncate(title, w, "…") + "\n" + m.vp.View() + "\n" + m.bottom()
	if m.w >= 60 {
		h := max(m.h, 1)
		bar := strings.TrimRight(strings.Repeat(line.Render("│")+"\n", h), "\n")
		main = lipgloss.JoinHorizontal(lipgloss.Top,
			lipgloss.NewStyle().Width(sideWidth).Height(h).Render(bold.Render("Huddle")+"\n"+m.side()), bar, " ", main)
	}
	ls := strings.Split(main, "\n")
	if len(ls) > m.h { // tiny windows: keep the input in view
		ls = ls[len(ls)-m.h:]
	}
	for i := range ls {
		ls[i] = ansi.Truncate(ls[i], m.w, "")
	}
	return strings.Join(ls, "\n")
}

// Run shows the screen until the user quits.
func Run(cfg config.Config, r *room.Room) error {
	m := New(cfg, r)
	defer func() { m.r.Close() }()
	_, err := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithOutput(os.Stdout)).Run()
	return err
}
