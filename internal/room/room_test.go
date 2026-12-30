package room

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"huddle/internal/agent"
	"huddle/internal/bridge"
	"huddle/internal/config"
	"huddle/internal/fakeagent"
)

func TestMain(m *testing.M) {
	if fakeagent.Main() {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		bridge.ServeMCP(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

type R = fakeagent.Rule

func do(s ...string) []string { return s }

type rig struct {
	*Room
	t   *testing.T
	cfg config.Config
	dir string
}

// newRig makes a room where "a" speaks Claude's protocol and the rest ACP.
func newRig(t *testing.T, rules map[string][]R, change ...func(*config.Config)) *rig {
	t.Helper()
	exe, _ := os.Executable()
	cfg := config.Config{Limit: 10, MaxWorking: 1, MaxOpen: 2, DataDir: t.TempDir()}
	for _, id := range []string{"a", "b", "c"} {
		typ := "acp"
		if id == "a" {
			typ = "claude"
		}
		st := filepath.Join(cfg.DataDir, "fake-"+id)
		os.Mkdir(st, 0o700)
		cfg.Agents = append(cfg.Agents, config.Agent{ID: id, Label: strings.ToUpper(id), Type: typ, Command: []string{exe},
			Env: fakeagent.Env(typ, st, rules[id]...)})
	}
	for _, f := range change {
		f(&cfg)
	}
	g := &rig{t: t, cfg: cfg, dir: t.TempDir()}
	r, err := New(cfg, g.dir)
	if err != nil {
		t.Fatal(err)
	}
	g.Room = r
	t.Cleanup(func() { g.Room.Close() })
	return g
}

func (g *rig) until(what string, ok func(View) bool) View {
	g.t.Helper()
	end := time.Now().Add(15 * time.Second)
	for time.Now().Before(end) {
		if v := g.View(); ok(v) {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	g.t.Fatalf("timed out waiting for %s; chat:\n%s", what, g.chat())
	return View{}
}

func quiet(v View) bool {
	for _, a := range v.Agents {
		if a.Waiting > 0 || (a.State != Idle && a.State != Off) {
			return false
		}
	}
	return true
}

func (g *rig) chat() string {
	var b strings.Builder
	for _, m := range g.View().Log {
		fmt.Fprintf(&b, "%s>%s %s: %s\n", m.From, m.To, m.Kind, strings.ReplaceAll(m.Text, "\n", " / "))
	}
	return b.String()
}

func (g *rig) want(lines ...string) {
	g.t.Helper()
	if got, want := g.chat(), strings.Join(lines, "\n")+"\n"; got != want {
		g.t.Fatalf("chat is\n%s\nwant\n%s", got, want)
	}
}

func (g *rig) prompts(id string) []string {
	b, _ := os.ReadFile(filepath.Join(g.cfg.DataDir, "fake-"+id, "prompts"))
	p := strings.Split(string(b), "\n=====\n")
	return p[:len(p)-1]
}

func (g *rig) send(to, text string) {
	g.t.Helper()
	if err := g.Send(strings.Fields(to), text); err != nil {
		g.t.Fatal(err)
	}
}

func TestAskAndAnswer(t *testing.T) {
	t.Parallel()
	g := newRig(t, map[string][]R{
		"a": {{Match: "answered you", Do: [][]string{do("say", "B says 42")}}, {Match: "start", Do: [][]string{do("ask", "b", "what number?"), do("say", "asked B")}}},
		"b": {{Match: "what number?", Do: [][]string{do("say", "42")}}},
	})
	g.send("a", "start")
	g.until("quiet", quiet)
	g.want("you>a chat: start", "a>b ask: what number?", "a> note: asked B", "b>a answer: 42", "a>you reply: B says 42")
	if p := g.prompts("a")[1]; strings.Contains(p, "# Huddle\n") || !strings.Contains(p, "your own task for the user: start") {
		t.Fatalf("second prompt is wrong:\n%s", p)
	}
	if p := g.prompts("b")[0]; !strings.Contains(p, "the user to A: start") || !strings.Contains(p, `You are "b"`) {
		t.Fatalf("B was not told what happened:\n%s", p)
	}
}

func TestHandOver(t *testing.T) {
	t.Parallel()
	g := newRig(t, map[string][]R{
		"a": {{Match: "start", Do: [][]string{do("hand", "b", "finish it", "half done"), do("ask", "c", "too late"), do("say", "passed on")}}},
		"b": {{Match: "finish it", Do: [][]string{do("say", "finished")}}},
	})
	g.send("a", "start")
	g.until("quiet", quiet)
	g.want("you>a chat: start", "a>b handover: Task: finish it / So far: half done",
		"a> note: ERROR You already handed this task over. End your turn now.passed on", "b>you reply: finished")
}

// An asked agent may pass the question on; the answer still reaches the asker.
func TestHandOverOfAQuestion(t *testing.T) {
	t.Parallel()
	g := newRig(t, map[string][]R{
		"a": {{Match: "answered you", Do: [][]string{do("say", "done")}}, {Match: "start", Do: [][]string{do("ask", "b", "q1")}}},
		"b": {{Match: "q1", Do: [][]string{do("hand", "a", "back"), do("ask", "a", "here it is"), do("hand", "c", "q1 for c")}}},
		"c": {{Match: "q1 for c", Do: [][]string{do("say", "c knows")}}},
	})
	g.send("a", "start")
	g.until("quiet", quiet)
	c := g.chat()
	if strings.Count(c, "Reply to them instead") != 2 || !strings.Contains(c, "c>a answer: c knows\na>you reply: done\n") {
		t.Fatal(c)
	}
}

// Two agents asking each other must not lock up.
func TestAskEachOther(t *testing.T) {
	t.Parallel()
	g := newRig(t, map[string][]R{
		"a": {{Match: "answered you", Do: [][]string{do("say", "A done")}}, {Match: "from b", Do: [][]string{do("say", "A helps")}}, {Match: "go", Do: [][]string{do("ask", "b", "from a")}}},
		"b": {{Match: "answered you", Do: [][]string{do("say", "B done")}}, {Match: "from a", Do: [][]string{do("say", "B helps")}}, {Match: "go", Do: [][]string{do("ask", "a", "from b")}}},
	}, func(c *config.Config) { c.MaxWorking = 2 })
	g.send("a b", "go")
	g.until("quiet", quiet)
	c := g.chat()
	for _, w := range []string{"b>a answer: B helps", "a>b answer: A helps", "a>you reply: A done", "b>you reply: B done"} {
		if strings.Count(c, w) != 1 {
			t.Fatalf("missing %q in\n%s", w, c)
		}
	}
}

func TestLimitPausesALoop(t *testing.T) {
	t.Parallel()
	loop := map[string][]R{
		"a": {{Match: "", Do: [][]string{do("ask", "b", "ping")}}},
		"b": {{Match: "", Do: [][]string{do("say", "pong")}}},
	}
	g := newRig(t, loop, func(c *config.Config) { c.Limit = 3 })
	g.send("a", "go")
	paused := func(v View) bool {
		return v.Paused && v.Agents[0].State != Working && v.Agents[1].State != Working
	}
	g.until("pause", paused)
	time.Sleep(100 * time.Millisecond)
	between := func() int { return strings.Count(g.chat(), " ask: ") + strings.Count(g.chat(), " answer: ") }
	if n := between(); n != 4 { // the fourth is waiting
		t.Fatalf("%d messages before the pause:\n%s", n, g.chat())
	}
	g.Continue(true)
	g.until("second pause", func(v View) bool { return paused(v) && between() > 4 })
	g.Continue(false)
	v := g.until("quiet", quiet)
	if v.Paused || !strings.Contains(g.chat(), "Stopped here") {
		t.Fatal(g.chat())
	}
}

func TestPermissions(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"a", "b"} { // both protocols
		t.Run(id, func(t *testing.T) {
			var dir string
			g := newRig(t, nil)
			dir = g.dir
			in, out := filepath.Join(dir, "in.txt"), filepath.Join(t.TempDir(), "out.txt")
			ran := filepath.Join(dir, "ran")
			for i := range g.members {
				m := g.members[i]
				m.cfg.Env = fakeagent.Env(m.cfg.Type, filepath.Join(g.cfg.DataDir, "fake-"+m.cfg.ID),
					R{Match: "edit in", Do: [][]string{do("write", in, "x")}}, R{Match: "edit out", Do: [][]string{do("write", out, "x")}},
					R{Match: "run it", Do: [][]string{do("run", "echo x >> "+ran)}}, R{Match: "run other", Do: [][]string{do("run", "echo y >> "+ran)}})
			}
			ask := func(text string, allow, always bool, rule string) {
				t.Helper()
				g.send(id, text)
				v := g.until("a question", func(v View) bool { return len(v.Asks) == 1 })
				if v.Asks[0].Rule != rule {
					t.Fatalf("%s: rule %q, want %q", text, v.Asks[0].Rule, rule)
				}
				g.Answer(v.Asks[0].ID, allow, always)
				g.until("quiet", quiet)
			}
			free := func(text string) {
				t.Helper()
				g.send(id, text)
				g.until("quiet", func(v View) bool {
					if len(v.Asks) > 0 {
						t.Fatalf("%s asked again", text)
					}
					return quiet(v)
				})
			}
			exists := func(f string) bool { _, err := os.Stat(f); return err == nil }
			ask("edit in", false, true, "edits in this folder")
			if exists(in) {
				t.Fatal("denied edit happened")
			}
			ask("edit in", true, false, "edits in this folder")
			if !exists(in) {
				t.Fatal("allowed edit did not happen")
			}
			ask("edit in", true, true, "edits in this folder")
			free("edit in")
			ask("edit out", false, false, "") // outside: always asked, no "always"
			ask("run it", false, false, "this exact command")
			if exists(ran) {
				t.Fatal("denied command ran")
			}
			ask("run it", true, true, "this exact command")
			free("run it")
			ask("run other", false, false, "this exact command")
			if b, _ := os.ReadFile(ran); string(b) != "x\nx\n" {
				t.Fatalf("ran = %q", b)
			}
		})
	}
}

func TestCrashThenRecover(t *testing.T) {
	t.Parallel()
	g := newRig(t, map[string][]R{
		"a": {{Match: "answered you", Do: [][]string{do("say", "ok")}}, {Match: "start", Do: [][]string{do("ask", "b", "die")}}},
		"b": {{Match: "hello", Do: [][]string{do("say", "turn $turn")}}, {Match: "die", Do: [][]string{do("say", "uh"), do("crash")}}},
	})
	g.send("b", "hello")
	g.until("quiet", quiet)
	g.send("a", "start")
	g.until("quiet", quiet)
	c := g.chat()
	for _, w := range []string{"b> error: the agent closed unexpectedly: boom", "b>a answer: I could not finish this", "a>you reply: ok"} {
		if !strings.Contains(c, w) {
			t.Fatalf("missing %q in\n%s", w, c)
		}
	}
	g.send("b", "hello") // same session, new process
	g.until("quiet", quiet)
	if c := g.chat(); !strings.HasSuffix(c, "b>you reply: turn 2\n") {
		t.Fatal(c)
	}
}

func TestStop(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"a", "b"} {
		t.Run(id, func(t *testing.T) {
			rules := []R{{Match: "hang", Do: [][]string{do("ask", "c", "later"), do("hang")}}, {Match: "again", Do: [][]string{do("say", "back")}}, {Match: "perm", Do: [][]string{do("run", "true"), do("hang")}}}
			g := newRig(t, map[string][]R{"a": rules, "b": rules})
			g.send(id, "hang")
			g.until("work", func(v View) bool { return v.Agents[strings.Index("abc", id)].Live == "writing" })
			start := time.Now()
			if !g.Stop() {
				t.Fatal("nothing to stop")
			}
			g.until("quiet", quiet)
			if time.Since(start) > 5*time.Second {
				t.Fatal("stopping took too long")
			}
			if strings.Contains(g.chat(), "c>") {
				t.Fatal("the waiting question still ran:\n" + g.chat())
			}
			g.send(id, "perm") // stopping while a question is open
			g.until("a question", func(v View) bool { return len(v.Asks) == 1 })
			g.Stop()
			g.until("quiet", func(v View) bool { return quiet(v) && len(v.Asks) == 0 })
			g.send(id, "again")
			g.until("quiet", quiet)
			if !strings.HasSuffix(g.chat(), id+">you reply: back\n") {
				t.Fatal(g.chat())
			}
		})
	}
}

func TestMaxOpenAndReopen(t *testing.T) {
	t.Parallel()
	hello := []R{{Match: "hello", Do: [][]string{do("say", "turn $turn")}}}
	g := newRig(t, map[string][]R{"a": hello, "b": hello, "c": hello})
	most := 0
	for _, id := range []string{"a", "b", "c", "a"} {
		g.send(id, "hello")
		g.until("quiet", func(v View) bool {
			n := 0
			for _, a := range v.Agents {
				if a.State != Off {
					n++
				}
			}
			most = max(most, n)
			return quiet(v)
		})
	}
	if most > 2 {
		t.Fatalf("%d agents open at once", most)
	}
	if !strings.HasSuffix(g.chat(), "a>you reply: turn 2\n") {
		t.Fatal("A did not resume its session:\n" + g.chat())
	}
	g.Room.Close()
	before := g.chat()
	saved := List(g.cfg.DataDir)
	if len(saved) != 1 || saved[0].Title != "hello" {
		t.Fatalf("saved rooms: %+v", saved)
	}
	r, err := Open(g.cfg, saved[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	g.Room = r
	if g.chat() != before {
		t.Fatalf("chat changed:\n%s\nwas\n%s", g.chat(), before)
	}
	g.send("b", "hello")
	g.until("quiet", quiet)
	if !strings.HasSuffix(g.chat(), "b>you reply: turn 2\n") {
		t.Fatal("B did not resume after reopening:\n" + g.chat())
	}
	os.Remove(filepath.Join(g.cfg.DataDir, "fake-a", "session-"+r.meta.Sessions["a"]))
	g.send("a", "hello") // its session is lost: start fresh, with the story so far
	g.until("quiet", quiet)
	ps := g.prompts("a")
	if p := ps[len(ps)-1]; !strings.Contains(p, `You are "a"`) || !strings.Contains(p, "B to the user: turn 2") {
		t.Fatalf("fresh prompt lacks the history:\n%s", p)
	}
}

func TestUserHandOffAndModels(t *testing.T) {
	t.Parallel()
	g := newRig(t, map[string][]R{
		"b": {{Match: "big job", Do: [][]string{do("hang")}}},
		"c": {{Match: "big job", Do: [][]string{do("say", "mine now")}}},
	})
	g.send("b", "big job")
	g.until("work", func(v View) bool { return v.Agents[1].Live == "writing" })
	if err := g.HandOff("c", "be quick"); err != nil {
		t.Fatal(err)
	}
	g.until("quiet", quiet)
	if c := g.chat(); !strings.HasSuffix(c, "c>you reply: mine now\n") || !strings.Contains(c, "Note: be quick") {
		t.Fatal(c)
	}
	if err := g.Send([]string{"nobody"}, "x"); err == nil {
		t.Fatal("unknown agent accepted")
	}
}

func TestRuleFor(t *testing.T) {
	t.Parallel()
	dir, other := t.TempDir(), t.TempDir()
	os.Symlink(other, filepath.Join(dir, "link"))
	os.Symlink(filepath.Join(other, "nothing"), filepath.Join(dir, "dangling"))
	for f, ok := range map[string]bool{
		"x.txt": true, "new/deep/x.txt": true, filepath.Join(dir, "x"): true,
		"../x": false, "new/../../x": false, "/etc/passwd": false, "link/x": false, "link": false,
		"dangling": false, ".git/hooks/pre-commit": false, "sub/.git/config": false, ".": false,
	} {
		if inside(dir, f) != ok {
			t.Errorf("inside(%q) = %v", f, !ok)
		}
	}
	if _, k := ruleFor("a", dir, &agent.Permission{Edit: true, Paths: []string{"ok", "/etc/x"}}); k != nil {
		t.Error("one path outside must block the rule")
	}
	if _, k := ruleFor("a", dir, &agent.Permission{Title: "odd"}); k != nil {
		t.Error("unknown actions must always be asked about")
	}
	if s := clean("a\x1b[2Kb\u202ec\nd"); s != "a[2Kbc\nd" {
		t.Errorf("clean: %q", s)
	}
	if s := Visible("ls\u202e\x1b #"); s != "ls<U+202E><U+001B> #" {
		t.Errorf("Visible: %q", s)
	}
}

func TestModels(t *testing.T) {
	t.Parallel()
	tell := []R{{Match: "which", Do: [][]string{do("say", "$model")}}, {Match: "slow", Do: [][]string{do("pause"), do("say", "$model")}}}
	g := newRig(t, map[string][]R{"b": tell})
	if err := g.LoadModels(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	if _, l, _ := g.Models("b"); len(l.All) != 2 || l.All[1] != (agent.Model{ID: "big", Name: "Big one"}) || l.Default != "small" {
		t.Fatalf("models: %+v", l)
	}
	if v := g.View(); v.Agents[1].Model != "Small one" || v.Agents[1].State != Off || len(v.Log) != 0 {
		t.Fatalf("%+v", v)
	}
	ask := func(text, want string) {
		t.Helper()
		g.send("b", text)
		g.until("quiet", quiet)
		if !strings.HasSuffix(g.chat(), "b>you reply: "+want+"\n") {
			t.Fatal(g.chat())
		}
	}
	g.SetModel("b", "big")
	ask("which", "big")
	g.SetModel("b", "small") // while it is idle
	ask("which", "small")
	g.send("b", "slow") // while it works: this turn keeps the old model
	g.until("work", func(v View) bool { return v.Agents[1].State == Working })
	g.SetModel("b", "big")
	g.until("quiet", quiet)
	if !strings.Contains(g.chat(), "b>you reply: small\n") {
		t.Fatal(g.chat())
	}
	ask("which", "big")
	g.SetModel("b", "broken")
	g.send("b", "which")
	g.until("quiet", quiet)
	if !strings.Contains(g.chat(), `could not use model "broken": no such model`) {
		t.Fatal(g.chat())
	}
	g.SetModel("b", "")
	ask("which", "(finished without a message)")
}
