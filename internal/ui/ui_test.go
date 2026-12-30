package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"huddle/internal/agent"
	"huddle/internal/config"
	"huddle/internal/room"
)

func model(t *testing.T) *Model {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	var all []string
	for i := range 700 {
		all = append(all, fmt.Sprintf(`{"id":"maker/m-%d","name":"Model %d"}`, i, i))
	}
	os.WriteFile(filepath.Join(cfg.DataDir, "prefs.json"), []byte(`{"lists":{"opencode":{"default":"maker/m-3","all":[`+strings.Join(all, ",")+`]}}}`), 0o600)
	r, err := room.New(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return New(cfg, r)
}

func TestParseTo(t *testing.T) {
	as := []room.AgentView{{ID: "claude", Label: "Claude"}, {ID: "agy", Label: "agy"}}
	for in, want := range map[string]string{
		"hi": "|hi", "@agy hi there": "agy|hi there", "@Claude, @agy: go": "claude agy|go", "@all\nx": "claude agy|x",
		"@agy": "agy|", "mail me@x.com": "|mail me@x.com", "@agy @agy a": "agy|a",
	} {
		to, rest, err := parseTo(in, as)
		if got := strings.Join(to, " ") + "|" + rest; err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	if _, _, err := parseTo("@bob hi", as); err == nil {
		t.Error("unknown name accepted")
	}
}

// The screen must fit the window exactly at every size.
func TestFitsWindow(t *testing.T) {
	m := model(t)
	long := strings.Repeat("a long line of words ", 40) + "\n```\n" + strings.Repeat("x", 300) + "\n```"
	for _, size := range [][2]int{{200, 60}, {80, 24}, {60, 15}, {59, 15}, {30, 8}, {10, 4}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		for i, step := range []func(){
			func() {},
			func() { m.openPicker("") },
			func() { m.pickAgent("opencode"); m.pick.cur = 400 },
			func() { m.pick = nil; m.info = help },
			func() { m.in.SetValue(long) },
			func() {
				m.v.Asks = []*room.Ask{{ID: 1, Agent: "claude", Rule: "this exact command", P: &agent.Permission{Command: long}}}
			},
		} {
			step()
			keep := m.v.Asks
			m.refresh()
			m.v.Asks = keep
			ls := strings.Split(m.View(), "\n")
			if len(ls) > size[1] {
				t.Errorf("%v step %d: %d lines", size, i, len(ls))
			}
			for _, l := range ls {
				if ansi.StringWidth(l) > size[0] {
					t.Errorf("%v step %d: line is %d wide", size, i, ansi.StringWidth(l))
					break
				}
			}
		}
		m.info, m.v.Asks = "", nil
		m.in.Reset()
	}
}

func TestQuestionShowsHiddenParts(t *testing.T) {
	m := model(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	m.v.Asks = []*room.Ask{{ID: 1, Agent: "agy", P: &agent.Permission{Command: "ls" + strings.Repeat("\n", 50) + "rm -rf x\u202e"}}}
	q := ansi.Strip(m.question(56, 10))
	if !strings.Contains(q, "more lines not shown") || strings.Contains(q, "always") {
		t.Fatal(q)
	}
}

func TestCommands(t *testing.T) {
	m := model(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	enter := func(s string) string {
		m.in.SetValue(s)
		m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		return ansi.Strip(m.View())
	}
	for in, want := range map[string]string{
		"/nope": "no command /nope", "/limit x": "Give a number", "/rooms": "no saved chats", "/model bob": "no agent called bob",
		"/handoff @agy": "no task to hand over", "@bob hi": "no agent called @bob", "/help": "/handoff @agy",
	} {
		if s := enter(in); !strings.Contains(s, want) {
			t.Errorf("%q: %q is missing from\n%s", in, want, s)
		}
	}
	enter("/limit 4")
	if v := m.r.View(); v.Limit != 4 {
		t.Errorf("limit is %d", v.Limit)
	}
	enter("@agy")
	if m.to[0] != "agy" || !strings.Contains(m.in.Placeholder, "agy") {
		t.Error("a bare name should choose who to talk to")
	}
}

// A "y" typed just as a question appears must not approve it.
func TestAskGuard(t *testing.T) {
	m := model(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.v.Asks = []*room.Ask{{ID: 7, Agent: "agy", P: &agent.Permission{Command: "x"}}}
	m.askID, m.askSince = 7, time.Now()
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if m.in.Value() != "y" {
		t.Fatal("the key was taken as an answer")
	}
}

func TestMarkdown(t *testing.T) {
	got := ansi.Strip(markdown("# Hi\nsee [a.txt](file:///x/a.txt), **now** `ls` [web](https://x.y)\n```\n**raw**\n```"))
	if want := "Hi\nsee a.txt, now ls [web](https://x.y)\n```\n**raw**\n```"; got != want {
		t.Fatalf("%q", got)
	}
}

func keys(m *Model, ks ...tea.KeyMsg) string {
	for _, k := range ks {
		m.Update(k)
	}
	return ansi.Strip(m.View())
}

func typed(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

func TestPicker(t *testing.T) {
	m := model(t)
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 24})
	down, enter := tea.KeyMsg{Type: tea.KeyDown}, tea.KeyMsg{Type: tea.KeyEnter}
	s := keys(m, tea.KeyMsg{Type: tea.KeyCtrlO})
	if !strings.Contains(s, "Whose model") || !strings.Contains(s, "OpenCode  Model 3") {
		t.Fatal(s)
	}
	if s = keys(m, down, enter); !strings.Contains(s, "› Its own default") || !strings.Contains(s, "1 of 701") {
		t.Fatal(s)
	}
	if s = keys(m, typed("MODEL 69"), down); !strings.Contains(s, "› Model 169") || strings.Count(s, "maker/") != 17 {
		t.Fatal(s)
	}
	s = keys(m, enter)
	if chosen, _, _ := m.r.Models("opencode"); chosen != "maker/m-169" || m.pick != nil || !strings.Contains(s, "Model 169") {
		t.Fatalf("%q\n%s", chosen, s)
	}
	// The choice is kept for new chats.
	r, err := room.New(m.cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if chosen, _, _ := r.Models("opencode"); chosen != "maker/m-169" {
		t.Fatalf("new chat uses %q", chosen)
	}
	// Mouse: click OpenCode in the list, then the first row.
	click := func(x, y int) {
		m.Update(tea.MouseMsg{X: x, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	}
	click(3, 3)
	if m.pick == nil || m.pick.agent != "opencode" || m.pick.cur != 170 {
		t.Fatalf("click opened %+v", m.pick)
	}
	keys(m, tea.KeyMsg{Type: tea.KeyHome})
	click(40, 1+m.pick.head)
	if chosen, _, _ := m.r.Models("opencode"); chosen != "" {
		t.Fatalf("chosen %q, want the default", chosen)
	}
}

func TestScroll(t *testing.T) {
	m := model(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	for i := range 30 {
		m.r.SetLimit(100 + i)
	}
	m.refresh()
	last := func() string { return ansi.Strip(m.View()) }
	if !strings.Contains(last(), "129 messages") {
		t.Fatal(last())
	}
	up := tea.KeyMsg{Type: tea.KeyUp}
	keys(m, up, up)
	if strings.Contains(last(), "129 messages") || !strings.Contains(last(), "more below") {
		t.Fatal("Up did not scroll:\n" + last())
	}
	at := m.vp.YOffset
	m.r.SetLimit(500) // a new message must not pull the reader down
	m.refresh()
	if m.vp.YOffset != at {
		t.Fatal("a new message moved the view")
	}
	m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	if m.vp.YOffset != at-3 {
		t.Fatal("the wheel did not scroll")
	}
	for range 40 {
		m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	}
	if !strings.Contains(last(), "500 messages") {
		t.Fatal("cannot get back to the end")
	}
	m.in.SetValue("two\nlines")
	m.refresh()
	at = m.vp.YOffset
	if keys(m, up); m.vp.YOffset != at {
		t.Fatal("Up should move the cursor in a longer message")
	}
}

func TestShortModel(t *testing.T) {
	for in, want := range map[string]string{"Vercel AI Gateway / Ultra 1": "Ultra 1", "Default (recommended)": "Default", "Opus": "Opus", "": ""} {
		if got := shortModel(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestLogo(t *testing.T) {
	for _, c := range []struct{ w, h, width, lines int }{{80, 24, logoWide, 5}, {46, 14, logoWide, 5}, {45, 24, logoSmall, 3}, {80, 12, logoSmall, 3}} {
		ls := strings.Split(ansi.Strip(logo(c.w, c.h)), "\n")
		if len(ls) != c.lines {
			t.Errorf("%dx%d: %d lines", c.w, c.h, len(ls))
		}
		for _, l := range ls {
			if ansi.StringWidth(l) != c.width {
				t.Errorf("%dx%d: line %q is %d wide", c.w, c.h, l, ansi.StringWidth(l))
			}
		}
	}
	if logo(20, 24) != "" || logo(80, 8) != "" {
		t.Error("the logo should be left out of tiny windows")
	}
	m := model(t)
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 24})
	if !strings.Contains(m.View(), "██") {
		t.Error("no logo on the start screen")
	}
	m.r.SetLimit(5)
	m.refresh()
	if strings.Contains(m.View(), "██") {
		t.Error("the logo should go once there is something to read")
	}
}
