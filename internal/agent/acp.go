package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// acpAgent drives any agent that speaks the Agent Client Protocol on stdio.
type acpAgent struct {
	opt  Options
	p    *proc
	mu   sync.Mutex
	next int
	wait map[int]chan rpcMsg

	session   string
	models    []Model
	current   string
	modelOpt  bool // the model is a config option, not session/set_model
	inTurn    bool // false while old messages are replayed
	cancelled bool
	text      segments
	open      map[*Permission]func() // unanswered permission requests
	tools     map[string]*ToolCall
}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type acpContent struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Path    string `json:"path"`
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
	Content *struct {
		Text string `json:"text"`
	} `json:"content"`
}

type acpTool struct {
	ID        string          `json:"toolCallId"`
	Title     string          `json:"title"`
	Kind      string          `json:"kind"`
	Status    string          `json:"status"`
	RawInput  map[string]any  `json:"rawInput"`
	Content   json.RawMessage `json:"content"`
	Locations []struct {
		Path string `json:"path"`
	} `json:"locations"`
}

func (t acpTool) contents() []acpContent {
	var many []acpContent
	if json.Unmarshal(t.Content, &many) == nil {
		return many
	}
	var one acpContent
	if json.Unmarshal(t.Content, &one) == nil {
		return []acpContent{one}
	}
	return nil
}

func (a *acpAgent) SessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session
}

func (a *acpAgent) Models() ([]Model, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.models, a.current
}

func (a *acpAgent) call(ctx context.Context, method string, params, out any) error {
	a.mu.Lock()
	a.next++
	id := a.next
	ch := make(chan rpcMsg, 1)
	a.wait[id] = ch
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.wait, id)
		a.mu.Unlock()
	}()
	err := a.p.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		select {
		case <-a.p.done:
		case <-time.After(3 * time.Second):
		}
		return a.p.exitError()
	}
	var m rpcMsg
	select {
	case m = <-ch:
	case <-ctx.Done():
		return ctx.Err()
	case <-a.p.done:
		select { // the answer may have arrived just before the exit
		case m = <-ch:
		default:
			return a.p.exitError()
		}
	}
	if m.Error != nil {
		msg := m.Error.Message
		var d struct{ Message, Details string }
		if json.Unmarshal(m.Error.Data, &d) == nil {
			if x := d.Message + d.Details; x != "" && !strings.Contains(msg, x) {
				msg += ": " + x
			}
		}
		return errors.New(msg)
	}
	if out != nil {
		return json.Unmarshal(m.Result, out)
	}
	return nil
}

type acpSession struct {
	SessionID string `json:"sessionId"`
	Models    *struct {
		Current   string `json:"currentModelId"`
		Available []struct {
			ID   string `json:"modelId"`
			Name string `json:"name"`
		} `json:"availableModels"`
	} `json:"models"`
	Config []struct {
		ID      string          `json:"id"`
		Current any             `json:"currentValue"`
		Options json.RawMessage `json:"options"`
	} `json:"configOptions"`
}

func (a *acpAgent) Start(ctx context.Context) (bool, error) {
	a.wait = map[int]chan rpcMsg{}
	a.open = map[*Permission]func(){}
	a.tools = map[string]*ToolCall{}
	var err error
	if a.p, err = startProc(a.opt.Command, a.opt.Env, a.opt.Dir, a.onLine); err != nil {
		return false, err
	}
	err = a.call(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": "huddle", "version": "0.1"},
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	}, nil)
	if err != nil {
		return false, err
	}
	env := []map[string]string{}
	for k, v := range a.opt.MCP.Env {
		env = append(env, map[string]string{"name": k, "value": v})
	}
	params := map[string]any{
		"cwd": a.opt.Dir,
		"mcpServers": []any{map[string]any{
			"name": a.opt.MCP.Name, "command": a.opt.MCP.Command, "args": a.opt.MCP.Args, "env": env,
		}},
	}
	var s acpSession
	resumed := false
	if a.opt.SessionID != "" {
		params["sessionId"] = a.opt.SessionID
		if err := a.call(ctx, "session/load", params, &s); err == nil {
			resumed = true
			s.SessionID = a.opt.SessionID
		} else if ctx.Err() != nil {
			return false, ctx.Err()
		}
		delete(params, "sessionId")
	}
	if !resumed {
		if err := a.call(ctx, "session/new", params, &s); err != nil {
			return false, err
		}
	}
	a.mu.Lock()
	a.session = s.SessionID
	// Agents list models in one of two places. The first is more detailed
	// where both exist: agy includes the thinking level only there.
	if s.Models != nil {
		a.current = s.Models.Current
		for _, m := range s.Models.Available {
			a.models = append(a.models, Model{m.ID, m.Name})
		}
	}
	for _, c := range s.Config {
		if c.ID == "model" && len(a.models) == 0 {
			a.modelOpt, a.models = true, optionValues(c.Options)
			a.current, _ = c.Current.(string)
		}
	}
	opt := a.modelOpt
	a.mu.Unlock()
	if a.opt.Model != "" {
		if opt {
			err = a.call(ctx, "session/set_config_option", map[string]any{"sessionId": s.SessionID, "configId": "model", "value": a.opt.Model}, nil)
		} else {
			err = a.call(ctx, "session/set_model", map[string]any{"sessionId": s.SessionID, "modelId": a.opt.Model}, nil)
		}
		if err != nil {
			return resumed, fmt.Errorf("could not use model %q: %w", a.opt.Model, err)
		}
	}
	return resumed, nil
}

// optionValues reads select options, which may be flat or in groups.
func optionValues(raw json.RawMessage) []Model {
	type opt struct {
		Value   string `json:"value"`
		Name    string `json:"name"`
		Options []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	}
	var list []opt
	json.Unmarshal(raw, &list)
	var out []Model
	for _, o := range list {
		if o.Value != "" {
			out = append(out, Model{o.Value, o.Name})
		}
		for _, g := range o.Options {
			out = append(out, Model{g.Value, g.Name})
		}
	}
	return out
}

func (a *acpAgent) Prompt(ctx context.Context, text string) (Result, error) {
	a.mu.Lock()
	a.inTurn, a.cancelled, a.text = true, false, segments{}
	sid := a.session
	a.mu.Unlock()
	var r struct {
		StopReason string `json:"stopReason"`
	}
	err := a.call(ctx, "session/prompt", map[string]any{
		"sessionId": sid,
		"prompt":    []any{map[string]string{"type": "text", "text": text}},
	}, &r)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inTurn = false
	res := Result{Text: a.text.String(), Cancelled: a.cancelled || r.StopReason == "cancelled"}
	if err != nil {
		return res, err
	}
	switch r.StopReason {
	case "refusal":
		return res, errors.New("the agent refused this request")
	case "max_tokens", "max_turn_requests":
		res.Text += "\n\n(Stopped early: the agent reached its own limit.)"
	}
	return res, nil
}

func (a *acpAgent) Cancel() {
	a.mu.Lock()
	a.cancelled = true
	sid := a.session
	var fs []func()
	for _, f := range a.open {
		fs = append(fs, f)
	}
	a.mu.Unlock()
	if sid != "" {
		a.p.send(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sid}})
	}
	for _, f := range fs {
		f()
	}
}

func (a *acpAgent) Alive() bool { return a.p != nil && a.p.alive() }

func (a *acpAgent) Stop() {
	if a.p != nil {
		a.p.stop()
	}
}

func (a *acpAgent) onLine(line []byte) {
	var m rpcMsg
	if json.Unmarshal(line, &m) != nil {
		return
	}
	switch {
	case m.Method == "":
		var id int
		if json.Unmarshal(m.ID, &id) != nil {
			return
		}
		a.mu.Lock()
		ch := a.wait[id]
		a.mu.Unlock()
		if ch != nil {
			select {
			case ch <- m:
			default:
			}
		}
	case m.Method == "session/update":
		a.onUpdate(m.Params)
	case m.Method == "session/request_permission":
		a.onPermission(m)
	case len(m.ID) > 0:
		a.p.send(rpcMsg{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{Code: -32601, Message: "not supported by Huddle"}})
	}
}

func (a *acpAgent) onUpdate(raw json.RawMessage) {
	var u struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind string `json:"sessionUpdate"`
			acpTool
		} `json:"update"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	a.mu.Lock()
	if !a.inTurn || (u.SessionID != "" && u.SessionID != a.session) {
		a.mu.Unlock()
		return
	}
	var ev Event
	switch u.Update.Kind {
	case "agent_message_chunk", "agent_thought_chunk":
		for _, c := range u.Update.contents() {
			ev.Text += c.Text
		}
		if u.Update.Kind == "agent_thought_chunk" {
			ev.Kind = EventThought
		} else {
			a.text.add(ev.Text)
		}
	case "tool_call", "tool_call_update":
		a.text.split()
		t := a.tools[u.Update.ID]
		if t == nil {
			t = &ToolCall{ID: u.Update.ID}
			a.tools[u.Update.ID] = t
		}
		if u.Update.Title != "" {
			t.Title = u.Update.Title
		}
		if u.Update.Status != "" {
			t.Status = u.Update.Status
		}
		if c := str(u.Update.RawInput, "command", "CommandLine", "cmd"); c != "" {
			t.Title = "$ " + c
		}
		var d []string
		for _, c := range u.Update.contents() {
			if c.Type == "diff" {
				d = append(d, c.Path+"\n"+editPreview(c.OldText, c.NewText))
			} else if c.Content != nil && c.Content.Text != "" {
				d = append(d, c.Content.Text)
			}
		}
		if len(d) > 0 {
			t.Detail = strings.Join(d, "\n")
		}
		cp := *t
		ev = Event{Kind: EventTool, Tool: &cp}
	default:
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	a.opt.OnEvent(ev)
}

func (a *acpAgent) onPermission(m rpcMsg) {
	var p struct {
		ToolCall acpTool `json:"toolCall"`
		Options  []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	json.Unmarshal(m.Params, &p)
	t := p.ToolCall
	perm := &Permission{Title: t.Title, Edit: t.Kind == "edit"}
	perm.Command = str(t.RawInput, "command", "CommandLine", "cmd")
	perm.Teamwork = isTeamwork(a.opt.MCP.Name, t.Title) && perm.Command == "" ||
		str(t.RawInput, "ServerName") == a.opt.MCP.Name && isTeamwork(a.opt.MCP.Name, a.opt.MCP.Name+"_"+str(t.RawInput, "ToolName"))
	seen := map[string]bool{}
	addPath := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			perm.Paths = append(perm.Paths, s)
		}
	}
	var detail []string
	for _, c := range t.contents() {
		if c.Type == "diff" {
			addPath(c.Path)
			detail = append(detail, editPreview(c.OldText, c.NewText))
		} else if c.Content != nil && c.Content.Text != "" {
			detail = append(detail, c.Content.Text)
		}
	}
	for _, l := range t.Locations {
		addPath(l.Path)
	}
	addPath(str(t.RawInput, "file_path", "filePath", "filepath", "Path", "path", "TargetFile"))
	if len(detail) == 0 && perm.Command == "" {
		if n := str(t.RawInput, "Content", "content", "new_string", "newString"); n != "" {
			detail = append(detail, editPreview(str(t.RawInput, "old_string", "oldString"), n))
		} else if d := str(t.RawInput, "diff", "patch"); d != "" {
			detail = append(detail, d)
		} else {
			detail = append(detail, pretty(t.RawInput))
		}
	}
	perm.Detail = strings.TrimSpace(strings.Join(detail, "\n"))

	var once sync.Once
	answer := func(outcome map[string]any) {
		once.Do(func() {
			a.mu.Lock()
			delete(a.open, perm)
			a.mu.Unlock()
			a.p.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"outcome": outcome}})
		})
	}
	cancel := func() { answer(map[string]any{"outcome": "cancelled"}) }
	perm.Reply = func(allow bool) {
		want := "reject_once"
		if allow {
			want = "allow_once" // never "always": Huddle keeps its own rules
		}
		for _, o := range p.Options {
			if o.Kind == want {
				answer(map[string]any{"outcome": "selected", "optionId": o.ID})
				return
			}
		}
		cancel()
	}
	a.mu.Lock()
	stopped := a.cancelled || !a.inTurn
	if !stopped {
		a.open[perm] = cancel
	}
	a.mu.Unlock()
	if stopped {
		cancel()
		return
	}
	a.opt.OnEvent(Event{Kind: EventPermission, Permission: perm})
}
