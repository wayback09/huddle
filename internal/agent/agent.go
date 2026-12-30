// Package agent connects Huddle to coding agents that run as child processes.
//
// Every kind of agent implements the small Agent interface. Adding another
// kind (Codex, for example) means writing one more file like acp.go and one
// more case in New.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// MCPServer describes the stdio MCP server that gives an agent the teamwork tools.
type MCPServer struct {
	Name    string
	Command string
	Args    []string
	Env     map[string]string
}

// Options is everything needed to start one agent.
type Options struct {
	Type      string   // "acp" or "claude"
	Command   []string // program and arguments
	Env       []string // extra environment, KEY=value
	Dir       string   // project folder
	SessionID string   // session to resume, or "" for a new one
	Model     string   // model override, or ""
	MCP       MCPServer
	OnEvent   func(Event) // called from the agent's reader goroutine
}

type EventKind int

const (
	EventText EventKind = iota
	EventThought
	EventTool
	EventPermission
)

// Event is something the agent did during a turn.
type Event struct {
	Kind       EventKind
	Text       string
	Tool       *ToolCall
	Permission *Permission
}

type ToolCall struct {
	ID     string
	Title  string
	Status string // "", "pending", "in_progress", "completed" or "failed"
	Detail string
}

// Permission is a question the agent is waiting on. Reply must be called once.
type Permission struct {
	Title    string
	Command  string   // exact shell command, when it is one
	Paths    []string // files to be edited, when it is an edit
	Edit     bool
	Teamwork bool // one of Huddle's own tools
	Detail   string
	Reply    func(allow bool)
}

// Model is one choice for SetModel. ID is what the agent understands.
type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Result is what came out of one turn.
type Result struct {
	Text      string
	Cancelled bool
}

// Agent is one running agent process.
type Agent interface {
	// Start launches the process and opens the session. resumed is false when
	// the agent had to begin a new session.
	Start(ctx context.Context) (resumed bool, err error)
	// Prompt runs one turn and blocks until it ends.
	Prompt(ctx context.Context, text string) (Result, error)
	// Cancel asks the agent to stop the current turn.
	Cancel()
	// Stop closes the process and everything it started.
	Stop()
	SessionID() string
	Alive() bool
	// Models lists what the agent offers, and which one it uses by itself.
	Models() (all []Model, current string)
}

// New returns an agent of the type named in the options.
func New(o Options) (Agent, error) {
	if len(o.Command) == 0 {
		return nil, fmt.Errorf("no command set")
	}
	switch o.Type {
	case "acp":
		return &acpAgent{opt: o}, nil
	case "claude":
		return &claudeAgent{opt: o}, nil
	}
	return nil, fmt.Errorf("unknown agent type %q", o.Type)
}

// TeamworkTools are the tools served by Huddle itself.
var TeamworkTools = []string{"list_agents", "ask_agent", "hand_over"}

// isTeamwork reports whether name is exactly one of our tools under one of the
// prefixes agents use. It must stay strict, since these run without asking.
func isTeamwork(server, name string) bool {
	for _, t := range TeamworkTools {
		if name == "mcp__"+server+"__"+t || name == server+"_"+t {
			return true
		}
	}
	return false
}

// segments collects reply text, starting a new paragraph after each tool call.
type segments struct {
	b   strings.Builder
	brk bool
}

func (s *segments) add(t string) {
	if t == "" {
		return
	}
	if s.brk && s.b.Len() > 0 {
		s.b.WriteString("\n\n")
	}
	s.brk = false
	s.b.WriteString(t)
}
func (s *segments) split()         { s.brk = true }
func (s *segments) String() string { return strings.TrimSpace(s.b.String()) }

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func pretty(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return string(b)
}

// editPreview shows what an edit would change, in a simple -/+ form.
func editPreview(oldText, newText string) string {
	var b strings.Builder
	mark := func(p, t string) {
		if t == "" {
			return
		}
		for _, l := range strings.Split(strings.TrimRight(t, "\n"), "\n") {
			b.WriteString(p + l + "\n")
		}
	}
	mark("- ", oldText)
	mark("+ ", newText)
	return strings.TrimRight(b.String(), "\n")
}
