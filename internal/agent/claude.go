package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// claudeAgent drives Claude Code through its streaming JSON mode.
type claudeAgent struct {
	opt     Options
	p       *proc
	mu      sync.Mutex
	next    int
	session string
	text    segments
	partial bool // text already arrived in pieces for this message
	stopped bool
	turn    chan claudeMsg
	acks    map[string]chan error
	open    map[string]func()
	tools   map[string]*ToolCall
	models  []Model
}

type claudeMsg struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	SessionID string          `json:"session_id"`
	Parent    string          `json:"parent_tool_use_id"`
	IsError   bool            `json:"is_error"`
	Result    string          `json:"result"`
	RequestID string          `json:"request_id"`
	Request   json.RawMessage `json:"request"`
	Response  json.RawMessage `json:"response"`
	Errors    []string        `json:"errors"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Event struct {
		Type  string `json:"type"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	} `json:"event"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     map[string]any  `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

func (a *claudeAgent) SessionID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session
}
func (a *claudeAgent) Models() ([]Model, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.models, "default"
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (a *claudeAgent) Start(ctx context.Context) (bool, error) {
	if a.opt.SessionID != "" {
		if err := a.launch(ctx, true); err == nil {
			return true, nil
		} else if ctx.Err() != nil {
			return false, ctx.Err()
		}
		a.p.stop()
	}
	return false, a.launch(ctx, false)
}

func (a *claudeAgent) launch(ctx context.Context, resume bool) error {
	mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{a.opt.MCP.Name: map[string]any{
		"command": a.opt.MCP.Command, "args": a.opt.MCP.Args, "env": a.opt.MCP.Env,
	}}})
	args := append(append([]string{}, a.opt.Command...),
		"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--permission-prompt-tool", "stdio", "--permission-mode", "manual",
		"--mcp-config", string(mcp))
	a.session = a.opt.SessionID
	if resume {
		args = append(args, "--resume", a.session)
	} else {
		a.session = newUUID()
		args = append(args, "--session-id", a.session)
	}
	if a.opt.Model != "" {
		args = append(args, "--model", a.opt.Model)
	}
	a.turn = make(chan claudeMsg, 4)
	a.acks = map[string]chan error{}
	a.open = map[string]func(){}
	a.tools = map[string]*ToolCall{}
	p, err := startProc(args, a.opt.Env, a.opt.Dir, a.onLine)
	if err != nil {
		return err
	}
	a.p = p
	return a.control(ctx, map[string]any{"subtype": "initialize"})
}

// control sends a control request and waits until it is acknowledged.
func (a *claudeAgent) control(ctx context.Context, req map[string]any) error {
	a.mu.Lock()
	a.next++
	id := fmt.Sprintf("huddle-%d", a.next)
	ch := make(chan error, 1)
	a.acks[id] = ch
	a.mu.Unlock()
	if err := a.p.send(map[string]any{"type": "control_request", "request_id": id, "request": req}); err != nil {
		return a.p.exitError()
	}
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-a.p.done:
		return a.p.exitError()
	}
}

func (a *claudeAgent) Prompt(ctx context.Context, text string) (Result, error) {
	a.mu.Lock()
	a.text, a.stopped, a.partial = segments{}, false, false
	a.mu.Unlock()
	for len(a.turn) > 0 {
		<-a.turn
	}
	err := a.p.send(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
	if err != nil {
		return Result{}, a.p.exitError()
	}
	var m claudeMsg
	select {
	case m = <-a.turn:
	case <-ctx.Done():
		err = ctx.Err()
	case <-a.p.done:
		select {
		case m = <-a.turn:
		default:
			err = a.p.exitError()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	res := Result{Text: a.text.String(), Cancelled: a.stopped}
	if err != nil || a.stopped {
		return res, err
	}
	if res.Text == "" {
		res.Text = m.Result
	}
	if m.IsError || strings.HasPrefix(m.Subtype, "error") {
		msg := m.Result
		if msg == "" {
			msg = strings.Join(m.Errors, "; ")
		}
		if msg == "" {
			msg = m.Subtype
		}
		return res, errors.New(msg)
	}
	return res, nil
}

func (a *claudeAgent) Cancel() {
	a.mu.Lock()
	a.stopped = true
	var fs []func()
	for _, f := range a.open {
		fs = append(fs, f)
	}
	a.next++
	id := fmt.Sprintf("huddle-%d", a.next)
	a.mu.Unlock()
	a.p.send(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{"subtype": "interrupt"}})
	for _, f := range fs {
		f()
	}
}

func (a *claudeAgent) Alive() bool { return a.p != nil && a.p.alive() }

func (a *claudeAgent) Stop() {
	if a.p != nil {
		a.p.stop()
	}
}

func (a *claudeAgent) onLine(line []byte) {
	var m claudeMsg
	if json.Unmarshal(line, &m) != nil {
		return
	}
	switch m.Type {
	case "control_response":
		var r struct {
			ID       string `json:"request_id"`
			Subtype  string `json:"subtype"`
			Error    string `json:"error"`
			Response struct {
				Models []struct {
					Value string `json:"value"`
					Name  string `json:"displayName"`
				} `json:"models"`
			} `json:"response"`
		}
		json.Unmarshal(m.Response, &r)
		a.mu.Lock()
		ch := a.acks[r.ID]
		delete(a.acks, r.ID)
		for _, x := range r.Response.Models {
			a.models = append(a.models, Model{x.Value, x.Name})
		}
		a.mu.Unlock()
		if ch != nil {
			if r.Subtype == "error" {
				ch <- errors.New(r.Error)
			} else {
				ch <- nil
			}
		}
	case "control_request":
		a.onControl(m)
	case "control_cancel_request":
		a.mu.Lock()
		delete(a.open, m.RequestID)
		a.mu.Unlock()
	case "result":
		select {
		case a.turn <- m:
		default:
		}
	case "stream_event":
		if m.Parent != "" {
			return
		}
		d := m.Event.Delta
		switch d.Type {
		case "text_delta":
			a.mu.Lock()
			a.partial = true
			a.text.add(d.Text)
			a.mu.Unlock()
			a.opt.OnEvent(Event{Kind: EventText, Text: d.Text})
		case "thinking_delta":
			a.opt.OnEvent(Event{Kind: EventThought, Text: d.Thinking})
		}
	case "assistant", "user":
		a.onMessage(m)
	}
}

func (a *claudeAgent) onMessage(m claudeMsg) {
	var blocks []claudeBlock
	if json.Unmarshal(m.Message.Content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		var ev Event
		a.mu.Lock()
		switch {
		case b.Type == "text" && m.Type == "assistant" && m.Parent == "":
			if a.partial { // already shown while streaming
				a.partial = false
				a.mu.Unlock()
				continue
			}
			a.text.add(b.Text)
			ev = Event{Kind: EventText, Text: b.Text}
		case b.Type == "tool_use":
			if m.Parent == "" {
				a.text.split()
			}
			t := &ToolCall{ID: b.ID, Title: toolTitle(b.Name, b.Input), Status: "in_progress"}
			a.tools[b.ID] = t
			cp := *t
			ev = Event{Kind: EventTool, Tool: &cp}
		case b.Type == "tool_result" && a.tools[b.ToolUseID] != nil:
			t := a.tools[b.ToolUseID]
			t.Status, t.Detail = "completed", blockText(b.Content)
			if b.IsError {
				t.Status = "failed"
			}
			cp := *t
			ev = Event{Kind: EventTool, Tool: &cp}
		default:
			a.mu.Unlock()
			continue
		}
		a.mu.Unlock()
		a.opt.OnEvent(ev)
	}
}

func blockText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var bs []claudeBlock
	json.Unmarshal(raw, &bs)
	var out []string
	for _, b := range bs {
		if b.Text != "" {
			out = append(out, b.Text)
		}
	}
	return strings.Join(out, "\n")
}

func toolTitle(name string, in map[string]any) string {
	if name == "Bash" {
		return "$ " + str(in, "command")
	}
	if x := str(in, "file_path", "notebook_path", "path", "pattern", "url", "query", "description", "name"); x != "" {
		return name + " " + x
	}
	return name
}

func (a *claudeAgent) onControl(m claudeMsg) {
	var r struct {
		Subtype string         `json:"subtype"`
		Tool    string         `json:"tool_name"`
		Input   map[string]any `json:"input"`
	}
	json.Unmarshal(m.Request, &r)
	if r.Subtype != "can_use_tool" {
		a.p.send(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "error", "request_id": m.RequestID, "error": "not supported by Huddle"}})
		return
	}
	if r.Input == nil {
		r.Input = map[string]any{}
	}
	var once sync.Once
	reply := func(allow bool, why string) {
		once.Do(func() {
			a.mu.Lock()
			delete(a.open, m.RequestID)
			a.mu.Unlock()
			resp := map[string]any{"behavior": "deny", "message": why}
			if allow {
				resp = map[string]any{"behavior": "allow", "updatedInput": r.Input}
			}
			a.p.send(map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": m.RequestID, "response": resp}})
		})
	}
	perm := &Permission{Title: toolTitle(r.Tool, r.Input), Teamwork: isTeamwork(a.opt.MCP.Name, r.Tool)}
	switch r.Tool {
	case "Bash":
		perm.Command = str(r.Input, "command")
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		perm.Edit = true
		if p := str(r.Input, "file_path", "notebook_path"); p != "" {
			perm.Paths = []string{p}
		}
		perm.Detail = editPreview(str(r.Input, "old_string"), str(r.Input, "new_string", "content", "new_source"))
	}
	if perm.Detail == "" && perm.Command == "" {
		perm.Detail = pretty(r.Input)
	}
	perm.Reply = func(allow bool) {
		reply(allow, "The user said no to this in Huddle. Do not retry it or work around it.")
	}
	a.mu.Lock()
	stopped := a.stopped
	if !stopped {
		a.open[m.RequestID] = func() { reply(false, "The user stopped this turn.") }
	}
	a.mu.Unlock()
	if stopped {
		reply(false, "The user stopped this turn.")
		return
	}
	a.opt.OnEvent(Event{Kind: EventPermission, Permission: perm})
}
