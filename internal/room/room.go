// Package room is the heart of Huddle: it passes messages between the user and
// the agents, decides whose turn it is, and keeps the chat.
package room

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"huddle/internal/agent"
	"huddle/internal/bridge"
	"huddle/internal/config"
)

const You = "you"

// Message kinds.
const (
	KindChat     = "chat"     // you -> agent
	KindReply    = "reply"    // agent -> you
	KindNote     = "note"     // agent talking while its task is still open
	KindAsk      = "ask"      // agent asks agent
	KindAnswer   = "answer"   // agent answers agent
	KindHandover = "handover" // task passed on
	KindSystem   = "system"   // from Huddle
	KindError    = "error"
)

type Message struct {
	ID   int       `json:"id"`
	Time time.Time `json:"time"`
	From string    `json:"from"`
	To   string    `json:"to,omitempty"`
	Kind string    `json:"kind"`
	Text string    `json:"text"`
}

// task is a piece of work that someone is waiting for.
type task struct {
	owner     string
	requester string // You, or the agent that asked
	parent    *task  // the asker's own task
	text      string
	waiting   int // questions asked for this task and not answered yet
	dead      bool
}

// item is a message waiting in an agent's inbox.
type item struct {
	seq  int
	msg  Message
	task *task
}

type Activity struct {
	Kind string // "text", "thought", "tool", "turn", "error"
	ID   string
	Text string
}

type State string

const (
	Off      State = "off"
	Idle     State = "idle"
	Starting State = "starting"
	Working  State = "working"
	Closing  State = "closing"
)

type member struct {
	cfg      config.Agent
	state    State
	a        agent.Agent
	inbox    []item
	current  *task
	since    time.Time
	lastUsed time.Time
	token    string
	activity []Activity
	live     string // what it is doing right now
	stop     context.CancelFunc
	stopped  bool
	denied   bool // the user said no to something this turn
	seenWas  int  // what it had seen before the current turn
	reload   bool // close it after this turn, so a new model applies
}

type Room struct {
	mu      sync.Mutex
	cfg     config.Config
	meta    Meta
	log     []Message
	members []*member
	seq     int
	count   int // agent-to-agent messages since the user last spoke
	paused  bool
	asks    []*Ask
	rules   map[string]bool
	closed  bool
	wg      sync.WaitGroup
	srv     *bridge.Server
	changed chan struct{}
	saveErr bool
	prefs   Prefs
	life    context.Context // ends when the room closes
	end     context.CancelFunc

	// MCPCommand starts the teamwork server; tests replace it.
	MCPCommand []string
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// New makes a room for a project folder. Nothing is saved until it is used.
func New(cfg config.Config, dir string) (*Room, error) {
	models := map[string]string{} // start with the models chosen last time
	for k, v := range loadPrefs(cfg.DataDir).Models {
		models[k] = v
	}
	return open(cfg, Meta{ID: time.Now().Format("20060102-150405-") + newID()[:4], Dir: dir, Limit: cfg.Limit, Models: models}, nil)
}

// Open brings back a saved room.
func Open(cfg config.Config, id string) (*Room, error) {
	m, err := loadMeta(cfg.DataDir, id)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(m.Dir); err != nil {
		return nil, fmt.Errorf("the folder of that chat is gone: %s", m.Dir)
	}
	log, err := loadMessages(cfg.DataDir, id)
	if err != nil {
		return nil, err
	}
	return open(cfg, m, log)
}

func open(cfg config.Config, m Meta, log []Message) (*Room, error) {
	r := &Room{cfg: cfg, meta: m, log: log, rules: map[string]bool{}, changed: make(chan struct{}, 1), prefs: loadPrefs(cfg.DataDir)}
	r.life, r.end = context.WithCancel(context.Background())
	for _, p := range []*map[string]string{&r.meta.Sessions, &r.meta.Models} {
		if *p == nil {
			*p = map[string]string{}
		}
	}
	if r.meta.Seen == nil {
		r.meta.Seen = map[string]int{}
	}
	if r.meta.Limit < 1 {
		r.meta.Limit = cfg.Limit
	}
	for _, a := range cfg.Agents {
		r.members = append(r.members, &member{cfg: a, state: Off, token: newID()})
	}
	if len(r.members) == 0 {
		return nil, errors.New("no agents are switched on in the config")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	r.MCPCommand = []string{exe, "mcp"}
	r.srv, err = bridge.Listen(r.onTool)
	return r, err
}

// Changed receives a value whenever there is something new to show.
func (r *Room) Changed() <-chan struct{} { return r.changed }

func (r *Room) notify() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

func (r *Room) find(name string) *member {
	name = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "@"))
	for _, m := range r.members {
		if name == strings.ToLower(m.cfg.ID) || name == strings.ToLower(m.cfg.Label) {
			return m
		}
	}
	return nil
}

func (r *Room) label(id string) string {
	if id == You {
		return "the user"
	}
	if m := r.find(id); m != nil {
		return m.cfg.Label
	}
	return id
}

// post adds a message to the chat and saves it.
func (r *Room) post(from, to, kind, text string) Message {
	id := 1
	if n := len(r.log); n > 0 {
		id = r.log[n-1].ID + 1
	}
	m := Message{ID: id, Time: time.Now(), From: from, To: to, Kind: kind, Text: text}
	r.log = append(r.log, m)
	if r.meta.Title == "" && kind == KindChat {
		r.meta.Title = clip(strings.Join(strings.Fields(text), " "), 60)
	}
	if r.meta.Title != "" { // unused rooms leave nothing behind
		r.save()
		if err := appendMessage(r.cfg.DataDir, r.meta.ID, m); err != nil {
			r.saveFailed(err)
		}
	}
	r.notify()
	return m
}

func (r *Room) save() {
	r.meta.Updated = time.Now()
	if err := saveMeta(r.cfg.DataDir, r.meta); err != nil {
		r.saveFailed(err)
	}
}

func (r *Room) saveFailed(err error) {
	if !r.saveErr {
		r.saveErr = true
		r.log = append(r.log, Message{ID: r.log[len(r.log)-1].ID, Time: time.Now(), From: "huddle", Kind: KindError,
			Text: "This chat could not be saved: " + err.Error()})
	}
}

func (r *Room) enqueue(m *member, msg Message, t *task) {
	r.seq++
	m.inbox = append(m.inbox, item{seq: r.seq, msg: msg, task: t})
}

// Send delivers a message from the user to one or more agents.
func (r *Room) Send(to []string, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ms []*member
	for _, n := range to {
		m := r.find(n)
		if m == nil {
			return fmt.Errorf("there is no agent called %q", n)
		}
		ms = append(ms, m)
	}
	r.count, r.paused = 0, false
	for _, m := range ms {
		r.enqueue(m, r.post(You, m.cfg.ID, KindChat, text), &task{owner: m.cfg.ID, requester: You, text: text})
	}
	r.schedule()
	return nil
}

// HandOff lets the user move the latest task from one agent to another.
func (r *Room) HandOff(to, note string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	dst := r.find(to)
	if dst == nil {
		return fmt.Errorf("there is no agent called %q", to)
	}
	var last *Message
	for i := len(r.log) - 1; i >= 0 && last == nil; i-- {
		if m := r.log[i]; m.From == You && m.To != "" {
			last = &r.log[i]
		}
	}
	if last == nil {
		return errors.New("there is no task to hand over yet")
	}
	if last.To == dst.cfg.ID {
		return fmt.Errorf("%s already has that task", dst.cfg.Label)
	}
	from, text := r.label(last.To), last.Text
	r.stopAll()
	body := "Task: " + text
	if note != "" {
		body += "\nNote: " + note
	}
	r.count, r.paused = 0, false
	msg := r.post(You, dst.cfg.ID, KindHandover, body+"\n(moved from "+from+")")
	r.enqueue(dst, msg, &task{owner: dst.cfg.ID, requester: You, text: text})
	r.schedule()
	return nil
}

// schedule starts turns while there is room for more. Call with the lock held.
func (r *Room) schedule() {
	defer r.notify()
	for !r.closed {
		busy, open, closing := 0, 0, false
		var next, idle *member
		for _, m := range r.members {
			switch m.state {
			case Starting, Working:
				busy++
				open++
			case Closing:
				open++
				closing = true
			case Idle:
				open++
			}
			if m.state != Off && m.state != Idle {
				continue
			}
			if i := r.ready(m); i >= 0 && (next == nil || m.inbox[i].seq < next.inbox[r.ready(next)].seq) {
				next = m
			}
		}
		if next == nil || busy >= r.cfg.MaxWorking {
			return
		}
		if next.state == Off && open >= r.cfg.MaxOpen {
			if closing {
				return
			}
			for _, m := range r.members {
				if m.state == Idle && (idle == nil || m.lastUsed.Before(idle.lastUsed)) {
					idle = m
				}
			}
			if idle != nil {
				r.closeMember(idle)
			}
			return // the close calls schedule again when it is done
		}
		r.begin(next)
	}
}

// ready returns the first inbox item that may run now, or -1.
func (r *Room) ready(m *member) int {
	for i, it := range m.inbox {
		if !r.paused || it.msg.From == You {
			return i
		}
	}
	return -1
}

func (r *Room) closeMember(m *member) {
	a := m.a
	m.state, m.a = Closing, nil
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		a.Stop()
		r.mu.Lock()
		defer r.mu.Unlock()
		m.state = Off
		r.schedule()
	}()
}

// begin takes the next work item for m and runs a turn in the background.
func (r *Room) begin(m *member) {
	i := r.ready(m)
	batch := []item{m.inbox[i]}
	rest := append([]item{}, m.inbox[:i]...)
	for _, it := range m.inbox[i+1:] { // answers for the same task go together
		if it.task == batch[0].task && (!r.paused || it.msg.From == You) {
			batch = append(batch, it)
		} else {
			rest = append(rest, it)
		}
	}
	m.inbox = rest
	m.current = batch[0].task
	m.stopped, m.denied = false, false
	m.since = time.Now()
	m.live = ""
	m.state = Working
	if m.a == nil {
		m.state = Starting
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.stop = cancel
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer cancel()
		r.turn(ctx, m, batch)
	}()
}

func (r *Room) turn(ctx context.Context, m *member, batch []item) {
	t := batch[0].task
	fresh := false
	r.mu.Lock()
	m.seenWas = r.meta.Seen[m.cfg.ID]
	a := m.a
	r.mu.Unlock()
	if a != nil && !a.Alive() { // it went away while idle
		a.Stop()
		a = nil
	}
	if a == nil {
		var err error
		if a, fresh, err = r.start(ctx, m); err != nil {
			r.finish(m, t, agent.Result{Cancelled: ctx.Err() != nil}, fmt.Errorf("could not start: %w", err), true)
			return
		}
	}
	r.mu.Lock()
	if m.stopped {
		r.mu.Unlock()
		r.finish(m, t, agent.Result{Cancelled: true}, nil, false)
		return
	}
	m.state = Working
	prompt := r.compose(m, batch, fresh)
	r.addActivity(m, Activity{Kind: "turn", Text: "From " + r.label(batch[0].msg.From) + ": " + batch[0].msg.Text})
	r.notify()
	r.mu.Unlock()
	res, err := a.Prompt(ctx, prompt)
	r.finish(m, t, res, err, err != nil)
}

// newAgent sets up the connection to an agent without starting it.
func (r *Room) newAgent(m *member, model, session string, onEvent func(agent.Event)) (agent.Agent, error) {
	cmd, env, err := config.Prepare(m.cfg, r.cfg.DataDir)
	if err != nil {
		return nil, err
	}
	return agent.New(agent.Options{
		Type: m.cfg.Type, Command: cmd, Env: env, Dir: r.meta.Dir, Model: model, SessionID: session,
		MCP: agent.MCPServer{Name: "huddle", Command: r.MCPCommand[0], Args: r.MCPCommand[1:],
			Env: map[string]string{bridge.EnvSocket: r.srv.Path(), bridge.EnvToken: m.token}},
		OnEvent: onEvent,
	})
}

func (r *Room) start(ctx context.Context, m *member) (agent.Agent, bool, error) {
	r.mu.Lock()
	a, err := r.newAgent(m, r.modelOf(m), r.meta.Sessions[m.cfg.ID], func(e agent.Event) { r.onEvent(m, e) })
	r.mu.Unlock()
	if err != nil {
		return nil, false, err
	}
	sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resumed, err := a.Start(sctx)
	if err != nil {
		a.Stop()
		if errors.Is(err, context.DeadlineExceeded) {
			err = errors.New("it took longer than 2 minutes")
		}
		return nil, false, err
	}
	r.mu.Lock()
	m.a = a
	r.keepModels(m, a)
	r.mu.Unlock()
	return a, !resumed, nil
}

// finish records the end of a turn and passes the result on.
func (r *Room) finish(m *member, t *task, res agent.Result, err error, broken bool) {
	var dead agent.Agent
	r.mu.Lock()
	if broken { // start again from a clean process next time
		dead, m.a = m.a, nil
	}
	r.mu.Unlock()
	if dead != nil {
		dead.Stop()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil { // it may not have taken anything in
		r.meta.Seen[m.cfg.ID] = m.seenWas
	}
	if m.a != nil && err == nil {
		r.meta.Sessions[m.cfg.ID] = m.a.SessionID()
		if r.meta.Title != "" {
			r.save()
		}
	}
	m.state, m.current, m.live, m.lastUsed = Idle, nil, "", time.Now()
	if m.a == nil {
		m.state = Off
	}
	r.dropAsks(m.cfg.ID)
	id, text := m.cfg.ID, clean(strings.TrimSpace(res.Text))
	switch {
	case m.stopped || t.dead:
		if text != "" {
			r.post(id, "", KindNote, text+"\n(stopped)")
		}
	case res.Cancelled && t.owner == id:
		r.settle(t, strings.TrimSpace(text+"\n"+m.why("(stopped before finishing)")), true)
	case err != nil:
		if text != "" {
			r.post(id, "", KindNote, text)
		}
		r.addActivity(m, Activity{Kind: "error", Text: err.Error()})
		r.post(id, "", KindError, clean(err.Error()))
		if t.owner == id {
			r.settle(t, "I could not finish this because of an error: "+clean(err.Error()), false)
		}
	case t.owner != id || t.waiting > 0 || m.hasMail(t):
		if text != "" { // handed over, or waiting for answers
			r.post(id, "", KindNote, text)
		}
	default:
		if text == "" {
			text = m.why("(finished without a message)")
		}
		r.settle(t, text, true)
	}
	if m.reload && m.a != nil {
		r.closeMember(m)
	}
	m.reload = false
	r.schedule()
}

// why explains a turn that ended without a proper reply. OpenCode and agy both
// end their turn when a request is refused.
func (m *member) why(other string) string {
	if m.denied {
		return "(stopped here, because the user said no to a request)"
	}
	return other
}

// hasMail reports whether something for this task is still in the inbox, such
// as an answer that arrived while the turn was running.
func (m *member) hasMail(t *task) bool {
	for _, it := range m.inbox {
		if it.task == t {
			return true
		}
	}
	return false
}

// settle gives the outcome of a task to whoever asked for it.
func (r *Room) settle(t *task, text string, show bool) {
	if t.dead {
		return
	}
	t.dead = true
	if t.requester == You {
		if show {
			r.post(t.owner, You, KindReply, text)
		}
		return
	}
	p := t.parent
	msg := r.post(t.owner, p.owner, KindAnswer, text)
	p.waiting--
	if p.dead {
		return
	}
	if o := r.find(p.owner); o != nil {
		r.agentMessage()
		r.enqueue(o, msg, p)
	}
}

// agentMessage counts a message between agents and pauses at the limit.
func (r *Room) agentMessage() {
	r.count++
	if r.count > r.meta.Limit {
		r.paused = true
	}
}

// onTool answers the teamwork tools.
func (r *Room) onTool(q bridge.Request) bridge.Response {
	r.mu.Lock()
	defer r.mu.Unlock()
	fail := func(f string, a ...any) bridge.Response {
		return bridge.Response{Text: fmt.Sprintf(f, a...), Error: true}
	}
	var me *member
	for _, m := range r.members {
		if m.token == q.Token {
			me = m
		}
	}
	if me == nil {
		return fail("unknown agent")
	}
	if q.Tool == "list_agents" {
		var b strings.Builder
		for _, m := range r.members {
			if m == me {
				continue
			}
			s := "free"
			if m.state == Working || m.state == Starting || len(m.inbox) > 0 {
				s = "busy, will answer when free"
			}
			fmt.Fprintf(&b, "%s (%s)\n", m.cfg.ID, s)
		}
		return bridge.Response{Text: strings.TrimSpace(b.String())}
	}
	t := me.current
	if t == nil || t.dead || me.stopped {
		return fail("You are not working on a task right now.")
	}
	if t.owner != me.cfg.ID {
		return fail("You already handed this task over. End your turn now.")
	}
	to := r.find(q.Args["name"])
	if to == nil {
		return fail("There is no agent called %q. Use list_agents to see the names.", q.Args["name"])
	}
	if to == me {
		return fail("That is you. Pick another agent.")
	}
	if t.requester == to.cfg.ID {
		return fail("%s asked you for this. Reply to them instead: just write your answer, or a question if you need to know more, and end your turn. It is passed on automatically.", to.cfg.Label)
	}
	switch q.Tool {
	case "ask_agent":
		text := clean(strings.TrimSpace(q.Args["message"]))
		if text == "" {
			return fail("The message is empty.")
		}
		msg := r.post(me.cfg.ID, to.cfg.ID, KindAsk, text)
		t.waiting++
		r.agentMessage()
		r.enqueue(to, msg, &task{owner: to.cfg.ID, requester: me.cfg.ID, parent: t, text: text})
		r.schedule()
		return bridge.Response{Text: "Sent to " + to.cfg.Label + ". The answer will arrive as a new message. End your turn now unless you have other work that does not depend on it."}
	case "hand_over":
		text := clean(strings.TrimSpace(q.Args["task"]))
		if text == "" {
			return fail("The task is empty.")
		}
		body := "Task: " + text
		if s := clean(strings.TrimSpace(q.Args["summary"])); s != "" {
			body += "\nSo far: " + s
		}
		msg := r.post(me.cfg.ID, to.cfg.ID, KindHandover, body)
		t.owner = to.cfg.ID
		r.agentMessage()
		r.enqueue(to, msg, t)
		r.schedule()
		return bridge.Response{Text: to.cfg.Label + " now owns this task. End your turn now."}
	}
	return fail("unknown tool %q", q.Tool)
}

func (r *Room) onEvent(m *member, e agent.Event) {
	if e.Kind == agent.EventPermission {
		r.onPermission(m, e.Permission)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch e.Kind {
	case agent.EventText:
		r.addActivity(m, Activity{Kind: "text", Text: clean(e.Text)})
		m.live = "writing"
	case agent.EventThought:
		r.addActivity(m, Activity{Kind: "thought", Text: clean(e.Text)})
		m.live = "thinking"
	case agent.EventTool:
		s := clean(e.Tool.Title)
		m.live = clip(strings.Join(strings.Fields(s), " "), 200)
		if e.Tool.Status == "failed" {
			s += "  (failed)"
		}
		if e.Tool.Detail != "" {
			s += "\n" + clip(clean(e.Tool.Detail), 3000)
		}
		r.addActivity(m, Activity{Kind: "tool", ID: e.Tool.ID, Text: s})
	}
	r.notify()
}

func (r *Room) addActivity(m *member, a Activity) {
	if n := len(m.activity); n > 0 && a.Kind == m.activity[n-1].Kind && (a.Kind == "text" || a.Kind == "thought") {
		m.activity[n-1].Text += a.Text
		return
	}
	if a.Kind == "tool" { // later news about the same call replaces it
		for i := len(m.activity) - 1; i >= 0 && m.activity[i].Kind != "turn"; i-- {
			if m.activity[i].Kind == "tool" && m.activity[i].ID == a.ID {
				m.activity[i] = a
				return
			}
		}
	}
	if len(m.activity) >= 400 {
		m.activity = append([]Activity{}, m.activity[100:]...)
	}
	m.activity = append(m.activity, a)
}

func (r *Room) onPermission(m *member, p *agent.Permission) {
	r.mu.Lock()
	words, keys := ruleFor(m.cfg.ID, r.meta.Dir, p)
	allow := p.Teamwork
	for _, k := range keys {
		allow = allow || r.rules[k]
	}
	refuse := !allow && (m.stopped || r.closed)
	if !allow && !refuse {
		r.seq++
		p.Title, p.Detail = clean(p.Title), clean(p.Detail)
		r.asks = append(r.asks, &Ask{ID: r.seq, Agent: m.cfg.ID, P: p, Rule: words, keys: keys})
		r.notify()
	}
	r.mu.Unlock()
	if allow || refuse {
		p.Reply(allow)
	}
}

// Answer settles a permission request. always also remembers it for as long as
// this room stays open.
func (r *Room) Answer(id int, allow, always bool) {
	r.mu.Lock()
	var yes []*Ask
	var keep []*Ask
	for _, a := range r.asks {
		if a.ID != id {
			keep = append(keep, a)
			continue
		}
		yes = append(yes, a)
		if m := r.find(a.Agent); m != nil && !allow {
			m.denied = true
		}
		if allow && always {
			for _, k := range a.keys {
				r.rules[k] = true
			}
		}
		what := a.P.Title
		if a.P.Command != "" {
			what = "run: " + Visible(a.P.Command)
		}
		verb := "You said no to "
		if allow && always && len(a.keys) > 0 {
			verb = "You allowed " + a.Rule + " for this session, for "
		} else if allow {
			verb = "You allowed "
		}
		r.post("huddle", "", KindSystem, verb+r.label(a.Agent)+": "+clip(what, 300))
	}
	r.asks = keep
	r.mu.Unlock()
	for _, a := range yes {
		a.P.Reply(allow)
	}
}

func (r *Room) dropAsks(id string) {
	var keep []*Ask
	for _, a := range r.asks {
		if a.Agent != id {
			keep = append(keep, a)
		}
	}
	r.asks = keep
}

// Continue answers the "limit reached" question.
func (r *Room) Continue(yes bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.paused {
		return
	}
	r.count, r.paused = 0, false
	if !yes {
		n := r.dropAgentItems()
		r.post("huddle", "", KindSystem, fmt.Sprintf("Stopped here. %d waiting agent message(s) dropped.", n))
	}
	r.schedule()
}

// dropAgentItems empties the inboxes of everything that agents sent.
func (r *Room) dropAgentItems() int {
	n := 0
	for _, m := range r.members {
		var keep []item
		for _, it := range m.inbox {
			if it.msg.From == You {
				keep = append(keep, it)
				continue
			}
			n++
			for t := it.task; t != nil; t = t.parent {
				t.dead = true
			}
		}
		m.inbox = keep
	}
	return n
}

// Stop ends the current turns and drops waiting messages between agents.
// Messages from the user that have not started yet stay in line.
func (r *Room) Stop() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := r.stopAll()
	if len(names) == 0 {
		return false
	}
	r.post("huddle", "", KindSystem, "You stopped "+strings.Join(names, " and ")+".")
	return true
}

func (r *Room) stopAll() []string {
	var names []string
	for _, m := range r.members {
		if (m.state != Working && m.state != Starting) || m.stopped {
			continue
		}
		names = append(names, m.cfg.Label)
		m.stopped = true
		for t := m.current; t != nil; t = t.parent {
			t.dead = true
		}
		stop, a, since := m.stop, m.a, m.since
		if m.state == Starting || a == nil {
			stop()
			continue
		}
		go a.Cancel()
		time.AfterFunc(10*time.Second, func() { // it did not listen
			r.mu.Lock()
			same := m.since.Equal(since) && m.state == Working
			r.mu.Unlock()
			if same {
				stop()
			}
		})
	}
	r.dropAgentItems()
	r.count, r.paused = 0, false
	return names
}

// SetLimit changes how many agent-to-agent messages may follow one of yours.
func (r *Room) SetLimit(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.meta.Limit = max(n, 1)
	r.post("huddle", "", KindSystem, fmt.Sprintf("Agents may now send each other %d messages before Huddle checks with you.", r.meta.Limit))
}

// SetModel picks the model for one agent, here and in new chats. "" goes back
// to the agent's own choice. It applies from the agent's next turn.
func (r *Room) SetModel(name, model string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.find(name)
	if m == nil {
		return fmt.Errorf("there is no agent called %q", name)
	}
	if r.modelOf(m) == model {
		return nil
	}
	r.meta.Models[m.cfg.ID] = model
	r.prefs.Models[m.cfg.ID] = model
	r.savePrefs()
	what := "its own default model"
	if model != "" {
		what = clean(r.modelName(m, model))
	}
	r.post("huddle", "", KindSystem, m.cfg.Label+" will use "+what+" from its next turn.")
	switch m.state {
	case Idle:
		r.closeMember(m) // the model is set when it starts
	case Starting, Working:
		m.reload = true
	}
	return nil
}

// modelOf returns the model chosen for m, or "" for its own default.
func (r *Room) modelOf(m *member) string {
	if x, ok := r.meta.Models[m.cfg.ID]; ok {
		return x
	}
	return m.cfg.Model
}

func (r *Room) modelName(m *member, id string) string {
	for _, x := range r.prefs.Lists[m.cfg.ID].All {
		if x.ID == id && x.Name != "" {
			return x.Name
		}
	}
	return id
}

// Models returns the last known models of an agent and the chosen one. all is
// empty when the agent was never asked; see LoadModels.
func (r *Room) Models(name string) (chosen string, list ModelList, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.find(name)
	if m == nil {
		return "", ModelList{}, fmt.Errorf("there is no agent called %q", name)
	}
	return r.modelOf(m), r.prefs.Lists[m.cfg.ID], nil
}

// LoadModels starts the agent for a moment, only to ask which models it has.
// It sends no message, so it uses no quota.
func (r *Room) LoadModels(ctx context.Context, name string) error {
	r.mu.Lock()
	m := r.find(name)
	if m == nil || r.closed {
		r.mu.Unlock()
		return fmt.Errorf("there is no agent called %q", name)
	}
	r.wg.Add(1)
	defer r.wg.Done()
	a, err := r.newAgent(m, "", "", func(agent.Event) {})
	r.mu.Unlock()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	stop := context.AfterFunc(r.life, cancel) // don't hold up quitting
	defer stop()
	_, err = a.Start(ctx)
	r.mu.Lock()
	r.keepModels(m, a)
	n := len(r.prefs.Lists[m.cfg.ID].All)
	r.mu.Unlock()
	a.Stop()
	if err == nil && n == 0 {
		err = errors.New("it did not list any models")
	}
	return err
}

// keepModels remembers what a started agent offers.
func (r *Room) keepModels(m *member, a agent.Agent) {
	all, current := a.Models()
	if len(all) == 0 {
		return
	}
	r.prefs.Lists[m.cfg.ID] = ModelList{All: all, Default: current}
	r.savePrefs()
}

func (r *Room) savePrefs() {
	if err := savePrefs(r.cfg.DataDir, r.prefs); err != nil && len(r.log) > 0 {
		r.saveFailed(err)
	}
}

// Close stops every agent and waits until they are gone.
func (r *Room) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.end()
	var as []agent.Agent
	for _, m := range r.members {
		m.stopped = true
		if m.stop != nil {
			m.stop()
		}
		if m.a != nil {
			as = append(as, m.a)
		}
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, a := range as {
		wg.Add(1)
		go func() { defer wg.Done(); a.Stop() }()
	}
	wg.Wait()
	r.wg.Wait()
	r.srv.Close()
}

// AgentView is what the screen shows about one agent.
type AgentView struct {
	ID, Label string
	State     State
	Waiting   int
	Live      string
	Since     time.Time
	Model     string // name of the model in use, "" when not known yet
}

// View is a snapshot of the room for drawing.
type View struct {
	ID, Dir string
	Log     []Message // shared and append-only: do not change
	Agents  []AgentView
	Asks    []*Ask
	Count   int
	Limit   int
	Paused  bool
}

func (r *Room) View() View {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := View{ID: r.meta.ID, Dir: r.meta.Dir, Log: r.log[:len(r.log):len(r.log)], Count: r.count, Limit: r.meta.Limit,
		Asks: append([]*Ask{}, r.asks...)}
	waiting := false
	for _, m := range r.members {
		v.Agents = append(v.Agents, AgentView{m.cfg.ID, m.cfg.Label, m.state, len(m.inbox), m.live, m.since, r.shownModel(m)})
		waiting = waiting || len(m.inbox) > 0
	}
	v.Paused = r.paused && waiting
	return v
}

func (r *Room) shownModel(m *member) string {
	id := r.modelOf(m)
	if id == "" {
		id = r.prefs.Lists[m.cfg.ID].Default
	}
	return clean(r.modelName(m, id))
}

// ActivityOf returns a copy of an agent's recent activity.
func (r *Room) ActivityOf(id string) []Activity {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.find(id); m != nil {
		return append([]Activity{}, m.activity...)
	}
	return nil
}

// Name returns the short folder name, for titles.
func (v View) Name() string {
	home, _ := os.UserHomeDir()
	if rel, err := filepath.Rel(home, v.Dir); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.Join("~", rel)
	}
	return v.Dir
}
