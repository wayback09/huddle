// Package bridge gives agents the teamwork tools. Each agent runs "huddle mcp",
// a small MCP server that passes calls to the main program over a private
// Unix socket.
package bridge

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
)

const (
	EnvSocket = "HUDDLE_SOCKET"
	EnvToken  = "HUDDLE_TOKEN"
)

type Request struct {
	Token string            `json:"token"`
	Tool  string            `json:"tool"`
	Args  map[string]string `json:"args"`
}

type Response struct {
	Text  string `json:"text"`
	Error bool   `json:"error"`
}

type Server struct {
	l    net.Listener
	dir  string
	once sync.Once
}

// Listen opens the socket in a new folder that only this user can enter.
func Listen(handle func(Request) Response) (*Server, error) {
	dir, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "huddle-")
	if err != nil {
		if dir, err = os.MkdirTemp("", "huddle-"); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	s := &Server{l: l, dir: dir}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var r Request
				if json.NewDecoder(io.LimitReader(c, 4<<20)).Decode(&r) == nil {
					json.NewEncoder(c).Encode(handle(r))
				}
			}()
		}
	}()
	return s, nil
}

func (s *Server) Path() string { return filepath.Join(s.dir, "s") }
func (s *Server) Close()       { s.once.Do(func() { s.l.Close(); os.RemoveAll(s.dir) }) }

func call(r Request) (Response, error) {
	c, err := net.Dial("unix", os.Getenv(EnvSocket))
	if err != nil {
		return Response{}, fmt.Errorf("Huddle is not running")
	}
	defer c.Close()
	r.Token = os.Getenv(EnvToken)
	if err := json.NewEncoder(c).Encode(r); err != nil {
		return Response{}, err
	}
	var out Response
	err = json.NewDecoder(c).Decode(&out)
	return out, err
}

func tool(name, desc string, props map[string]string, required ...string) map[string]any {
	p := map[string]any{}
	for k, d := range props {
		p[k] = map[string]string{"type": "string", "description": d}
	}
	if required == nil {
		required = []string{}
	}
	return map[string]any{"name": name, "description": desc,
		"inputSchema": map[string]any{"type": "object", "properties": p, "required": required}}
}

var tools = []any{
	tool("list_agents", "List the other AI agents in this Huddle room and whether they are busy.", nil),
	tool("ask_agent", "Ask another agent in the room for help, an opinion or a fact. This returns at once. "+
		"The answer arrives later as a new message, so finish your turn after asking instead of waiting or polling.",
		map[string]string{"name": "The agent to ask, as shown by list_agents", "message": "The question, with all the context they need"},
		"name", "message"),
	tool("hand_over", "Pass your current task to another agent, who becomes responsible for finishing it. "+
		"End your turn after handing over.",
		map[string]string{"name": "The agent who takes over", "task": "What needs to be done", "summary": "What you already did or found out, and any files involved"},
		"name", "task"),
}

// ServeMCP runs the MCP server on stdin and stdout until stdin closes.
func ServeMCP(in io.Reader, out io.Writer) error {
	enc := json.NewEncoder(out)
	r := bufio.NewReaderSize(in, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 {
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					ProtocolVersion string         `json:"protocolVersion"`
					Name            string         `json:"name"`
					Arguments       map[string]any `json:"arguments"`
				} `json:"params"`
			}
			if json.Unmarshal(line, &m) == nil && len(m.ID) > 0 && m.Method != "" {
				reply := map[string]any{"jsonrpc": "2.0", "id": m.ID}
				switch m.Method {
				case "initialize":
					v := m.Params.ProtocolVersion
					if v == "" {
						v = "2025-06-18"
					}
					reply["result"] = map[string]any{"protocolVersion": v,
						"capabilities": map[string]any{"tools": map[string]any{}},
						"serverInfo":   map[string]string{"name": "huddle", "version": "0.1"}}
				case "ping":
					reply["result"] = map[string]any{}
				case "tools/list":
					reply["result"] = map[string]any{"tools": tools}
				case "tools/call":
					args := map[string]string{}
					for k, v := range m.Params.Arguments {
						if s, ok := v.(string); ok {
							args[k] = s
						} else {
							args[k] = fmt.Sprint(v)
						}
					}
					res, err := call(Request{Tool: m.Params.Name, Args: args})
					if err != nil {
						res = Response{Text: err.Error(), Error: true}
					}
					reply["result"] = map[string]any{"isError": res.Error,
						"content": []any{map[string]string{"type": "text", "text": res.Text}}}
				default:
					reply["error"] = map[string]any{"code": -32601, "message": "unknown method"}
				}
				if err := enc.Encode(reply); err != nil {
					return err
				}
			}
		}
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}
