// Package fakeagent is a pretend agent for tests. It speaks both protocols
// Huddle knows and follows simple rules, so tests use no real quota.
package fakeagent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Rule says what to do when the newest message contains Match.
type Rule struct {
	Match string     `json:"match"`
	Do    [][]string `json:"do"`
}

// Env makes the variables that configure one fake agent.
func Env(proto, state string, rules ...Rule) []string {
	b, _ := json.Marshal(rules)
	return []string{"FAKE_AGENT=" + proto, "FAKE_STATE=" + state, "FAKE_RULES=" + string(b)}
}

// Main runs a fake agent, or returns false if this process isn't one.
func Main() bool {
	proto := os.Getenv("FAKE_AGENT")
	if proto == "" {
		return false
	}
	f := &fake{proto: proto, state: os.Getenv("FAKE_STATE"), waits: map[string]chan json.RawMessage{}, cancel: make(chan struct{}, 1)}
	json.Unmarshal([]byte(os.Getenv("FAKE_RULES")), &f.rules)
	f.run()
	return true
}

type obj = map[string]any

type fake struct {
	proto, state string
	rules        []Rule
	mu           sync.Mutex
	n            int
	waits        map[string]chan json.RawMessage
	session      string
	turns        int
	model        string
	mcp          *mcpClient
	cancel       chan struct{}
	cancelled    bool
}

func (f *fake) send(v any) {
	b, _ := json.Marshal(v)
	f.mu.Lock()
	defer f.mu.Unlock()
	os.Stdout.Write(append(b, '\n'))
}

func (f *fake) file() string { return filepath.Join(f.state, "session-"+f.session) }

func (f *fake) load(id string) bool {
	b, err := os.ReadFile(filepath.Join(f.state, "session-"+id))
	if err != nil {
		return false
	}
	f.session = id
	fmt.Sscan(string(b), &f.turns)
	return true
}

func flag(name string) string {
	for i, a := range os.Args {
		if a == name && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

func (f *fake) run() {
	if f.proto == "claude" {
		if id := flag("--resume"); id != "" && !f.load(id) {
			fmt.Fprintln(os.Stderr, "No conversation found")
			os.Exit(1)
		} else if id == "" {
			f.session = flag("--session-id")
		}
		var c struct {
			S map[string]struct {
				Command string            `json:"command"`
				Args    []string          `json:"args"`
				Env     map[string]string `json:"env"`
			} `json:"mcpServers"`
		}
		json.Unmarshal([]byte(flag("--mcp-config")), &c)
		h := c.S["huddle"]
		f.mcp = startMCP(h.Command, h.Args, h.Env)
	}
	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var m struct {
			ID        json.RawMessage `json:"id"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
			Result    json.RawMessage `json:"result"`
			Type      string          `json:"type"`
			RequestID string          `json:"request_id"`
			Request   struct{ Subtype string }
			Response  struct {
				ID       string          `json:"request_id"`
				Response json.RawMessage `json:"response"`
			}
			Message struct{ Content string }
		}
		json.Unmarshal(line, &m)
		if f.proto == "claude" {
			switch m.Type {
			case "control_request":
				if m.Request.Subtype == "interrupt" {
					f.stop()
				}
				f.send(obj{"type": "control_response", "response": obj{"subtype": "success", "request_id": m.RequestID, "response": obj{}}})
			case "control_response":
				f.resolve(m.Response.ID, m.Response.Response)
			case "user":
				go func() {
					f.turn(m.Message.Content)
					f.send(obj{"type": "result", "subtype": "success", "session_id": f.session, "result": ""})
				}()
			}
			continue
		}
		f.acp(m.ID, m.Method, m.Params, m.Result)
	}
}

func (f *fake) acp(id json.RawMessage, method string, params, result json.RawMessage) {
	reply := func(v any) { f.send(obj{"jsonrpc": "2.0", "id": id, "result": v}) }
	switch method {
	case "":
		f.resolve(strings.Trim(string(id), `"`), result)
	case "initialize":
		reply(obj{"protocolVersion": 1})
	case "session/new", "session/load":
		var p struct {
			SessionID string `json:"sessionId"`
			Servers   []struct {
				Command string
				Args    []string
				Env     []struct{ Name, Value string }
			} `json:"mcpServers"`
		}
		json.Unmarshal(params, &p)
		if method == "session/load" {
			if !f.load(p.SessionID) {
				f.send(obj{"jsonrpc": "2.0", "id": id, "error": obj{"code": -32000, "message": "no such session"}})
				return
			}
			f.say("replayed old text") // must not show up in the chat
		} else {
			f.session = fmt.Sprintf("s%d", time.Now().UnixNano())
		}
		env := map[string]string{}
		for _, e := range p.Servers[0].Env {
			env[e.Name] = e.Value
		}
		f.mcp = startMCP(p.Servers[0].Command, p.Servers[0].Args, env)
		reply(obj{"sessionId": f.session, "configOptions": []any{obj{"id": "model", "currentValue": "small", "options": []any{obj{"value": "small", "name": "Small one"}, obj{"value": "big", "name": "Big one"}}}}})
	case "session/prompt":
		var p struct{ Prompt []struct{ Text string } }
		json.Unmarshal(params, &p)
		go func() {
			f.turn(p.Prompt[0].Text)
			why := "end_turn"
			if f.cancelled {
				why = "cancelled"
			}
			reply(obj{"stopReason": why})
		}()
	case "session/cancel":
		f.stop()
	case "session/set_config_option":
		var p struct{ Value string }
		json.Unmarshal(params, &p)
		if p.Value == "broken" {
			f.send(obj{"jsonrpc": "2.0", "id": id, "error": obj{"code": -32000, "message": "no such model"}})
			return
		}
		f.model = p.Value
		reply(obj{})
	default:
		reply(obj{})
	}
}

func (f *fake) stop() {
	select {
	case f.cancel <- struct{}{}:
	default:
	}
}

func (f *fake) resolve(id string, v json.RawMessage) {
	f.mu.Lock()
	ch := f.waits[id]
	f.mu.Unlock()
	if ch != nil {
		ch <- v
	}
}

func (f *fake) say(t string) {
	if f.proto == "claude" {
		f.send(obj{"type": "stream_event", "event": obj{"type": "content_block_delta", "delta": obj{"type": "text_delta", "text": t}}})
		f.send(obj{"type": "assistant", "message": obj{"content": []any{obj{"type": "text", "text": t}}}})
		return
	}
	f.update(obj{"sessionUpdate": "agent_message_chunk", "content": obj{"type": "text", "text": t}})
}

func (f *fake) update(u obj) {
	f.send(obj{"jsonrpc": "2.0", "method": "session/update", "params": obj{"sessionId": f.session, "update": u}})
}

// allowed asks for permission and waits for the answer.
func (f *fake) allowed(tool, kind string, in obj) bool {
	f.mu.Lock()
	f.n++
	id := fmt.Sprintf("p%d", f.n)
	ch := make(chan json.RawMessage, 1)
	f.waits[id] = ch
	f.mu.Unlock()
	if f.proto == "claude" {
		f.send(obj{"type": "control_request", "request_id": id, "request": obj{"subtype": "can_use_tool", "tool_name": tool, "input": in}})
	} else {
		title := tool
		if c, ok := in["command"].(string); ok {
			title = c
		}
		f.send(obj{"jsonrpc": "2.0", "id": id, "method": "session/request_permission", "params": obj{"sessionId": f.session,
			"toolCall": obj{"toolCallId": id, "title": title, "kind": kind, "rawInput": in},
			"options":  []any{obj{"optionId": "always", "kind": "allow_always"}, obj{"optionId": "yes", "kind": "allow_once"}, obj{"optionId": "no", "kind": "reject_once"}}}})
	}
	raw := string(<-ch)
	if strings.Contains(raw, "always") {
		panic("Huddle must never answer always")
	}
	return strings.Contains(raw, `"allow"`) || strings.Contains(raw, `"yes"`)
}

func (f *fake) turn(prompt string) {
	select {
	case <-f.cancel:
	default:
	}
	f.cancelled = false
	f.turns++
	if fh, err := os.OpenFile(filepath.Join(f.state, "prompts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintf(fh, "%s\n=====\n", prompt)
		fh.Close()
	}
	defer func() { os.WriteFile(f.file(), []byte(fmt.Sprint(f.turns)), 0o600) }()
	last := prompt[strings.Index(prompt, "## New message"):]
	for _, r := range f.rules {
		if !strings.Contains(last, r.Match) {
			continue
		}
		for _, d := range r.Do {
			arg := func(i int) string {
				if i < len(d) {
					return d[i]
				}
				return ""
			}
			switch d[0] {
			case "say":
				f.say(strings.NewReplacer("$turn", fmt.Sprint(f.turns), "$model", f.model).Replace(arg(1)))
			case "ask":
				f.report(f.tool("ask_agent", obj{"name": arg(1), "message": arg(2)}))
			case "hand":
				f.report(f.tool("hand_over", obj{"name": arg(1), "task": arg(2), "summary": arg(3)}))
			case "list":
				f.say(f.tool("list_agents", obj{}))
			case "write":
				if f.allowed("Write", "edit", obj{"file_path": arg(1), "content": arg(2)}) {
					os.WriteFile(arg(1), []byte(arg(2)), 0o600)
					f.say("wrote it")
				} else {
					f.say("not allowed")
				}
			case "run":
				if f.allowed("Bash", "execute", obj{"command": arg(1)}) {
					exec.Command("sh", "-c", arg(1)).Run()
					f.say("ran it")
				} else {
					f.say("not allowed")
				}
			case "hang":
				f.say("working")
				select {
				case <-f.cancel:
					f.cancelled = true
				case <-time.After(20 * time.Second):
				}
			case "pause":
				time.Sleep(150 * time.Millisecond)
			case "crash":
				fmt.Fprintln(os.Stderr, "boom")
				os.Exit(3)
			}
		}
		return
	}
	f.say("no rule")
}

// report puts tool failures in the reply, where tests can see them.
func (f *fake) report(s string) {
	if strings.HasPrefix(s, "ERROR ") {
		f.say(s)
	}
}

func (f *fake) tool(name string, args obj) string {
	if !f.allowed("mcp__huddle__"+name, "other", obj{}) {
		return "ERROR refused"
	}
	return f.mcp.call(name, args)
}

type mcpClient struct {
	in  io.Writer
	out *bufio.Reader
}

func startMCP(cmd string, args []string, env map[string]string) *mcpClient {
	c := exec.Command(cmd, args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "FAKE_") {
			c.Env = append(c.Env, kv)
		}
	}
	for k, v := range env {
		c.Env = append(c.Env, k+"="+v)
	}
	in, _ := c.StdinPipe()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		panic(err)
	}
	m := &mcpClient{in, bufio.NewReader(out)}
	m.rpc("initialize", obj{})
	return m
}

func (m *mcpClient) rpc(method string, params obj) string {
	b, _ := json.Marshal(obj{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	m.in.Write(append(b, '\n'))
	line, _ := m.out.ReadString('\n')
	return line
}

func (m *mcpClient) call(name string, args obj) string {
	var r struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	json.Unmarshal([]byte(m.rpc("tools/call", obj{"name": name, "arguments": args})), &r)
	if len(r.Result.Content) == 0 {
		return "ERROR no answer"
	}
	if r.Result.IsError {
		return "ERROR " + r.Result.Content[0].Text
	}
	return r.Result.Content[0].Text
}
