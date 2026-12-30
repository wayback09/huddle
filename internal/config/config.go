// Package config holds the agent list and the user's settings.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

type Agent struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Type    string   `json:"type"` // "acp" or "claude"
	Command []string `json:"command"`
	Env     []string `json:"env"`
	Model   string   `json:"model"`
	Off     bool     `json:"off"`
}

type Config struct {
	Limit      int     `json:"limit"`       // agent-to-agent messages per message from you
	MaxWorking int     `json:"max_working"` // agents working at the same time
	MaxOpen    int     `json:"max_open"`    // agents kept open in memory
	Agents     []Agent `json:"agents"`

	DataDir string `json:"-"`
}

func Default() Config {
	home, _ := os.UserHomeDir()
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(home, ".local", "share")
	}
	return Config{Limit: 10, MaxWorking: 1, MaxOpen: 2, DataDir: filepath.Join(data, "huddle"), Agents: []Agent{
		{ID: "claude", Label: "Claude", Type: "claude", Command: []string{"claude"}},
		{ID: "opencode", Label: "OpenCode", Type: "acp", Command: []string{"opencode", "acp"}},
		{ID: "command", Label: "Command", Type: "acp", Command: []string{"command-code", "acp"}},
		{ID: "agy", Label: "agy", Type: "acp", Command: []string{"agy", "acp"}},
	}}
}

func Path() string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "huddle", "config.json")
}

// Load reads the config file over the defaults. Agents are matched by id, so
// the file only needs the parts that differ.
func Load() (Config, error) {
	c := Default()
	b, err := os.ReadFile(Path())
	if os.IsNotExist(err) {
		return c, nil
	} else if err != nil {
		return c, err
	}
	return parse(c, b)
}

func parse(c Config, b []byte) (Config, error) {
	base := c.Agents
	c.Agents = nil
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", Path(), err)
	}
	mine := c.Agents
	c.Agents = base
	for _, m := range mine {
		at := -1
		for i := range c.Agents {
			if c.Agents[i].ID == m.ID {
				at = i
			}
		}
		if at < 0 {
			if m.ID == "" || m.Type == "" || len(m.Command) == 0 {
				return c, fmt.Errorf("%s: agent %q needs an id, a type and a command", Path(), m.ID)
			}
			if m.Label == "" {
				m.Label = m.ID
			}
			c.Agents = append(c.Agents, m)
			continue
		}
		a := &c.Agents[at]
		if m.Label != "" {
			a.Label = m.Label
		}
		if m.Type != "" {
			a.Type = m.Type
		}
		if len(m.Command) > 0 {
			a.Command = m.Command
		}
		if m.Model != "" {
			a.Model = m.Model
		}
		a.Env = append(a.Env, m.Env...)
		a.Off = m.Off
	}
	on := c.Agents[:0:0]
	for _, a := range c.Agents {
		if !a.Off {
			on = append(on, a)
		}
	}
	c.Agents = on
	c.Limit = max(c.Limit, 1)
	c.MaxWorking = max(c.MaxWorking, 1)
	c.MaxOpen = max(c.MaxOpen, c.MaxWorking)
	return c, nil
}

// Prepare returns the command and environment to launch an agent with, set up
// so that it asks before it edits. The user's own config files are only read.
func Prepare(a Agent, dataDir string) (cmd, env []string, err error) {
	cmd, env = append([]string{}, a.Command...), append([]string{}, a.Env...)
	switch a.ID {
	case "opencode":
		c := map[string]any{}
		json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &c)
		c["permission"] = map[string]string{"edit": "ask", "bash": "ask"}
		b, _ := json.Marshal(c)
		env = append(env, "OPENCODE_CONFIG_CONTENT="+string(b))
	case "agy":
		// agy allows edits inside the project by default and has no launch
		// option for this in acp mode, so it gets its own data folder with a
		// copy of the user's settings plus an "ask" rule.
		home, _ := os.UserHomeDir()
		mine, dir := filepath.Join(home, ".gemini"), filepath.Join(dataDir, "agy")
		if err = os.MkdirAll(filepath.Join(dir, "antigravity-cli"), 0o700); err != nil {
			return
		}
		link := filepath.Join(dir, "config")
		if _, e := os.Lstat(link); os.IsNotExist(e) {
			os.Symlink(filepath.Join(mine, "config"), link)
		}
		s := map[string]any{}
		if b, e := os.ReadFile(filepath.Join(mine, "antigravity-cli", "settings.json")); e == nil {
			if err = json.Unmarshal(b, &s); err != nil {
				return nil, nil, fmt.Errorf("could not read agy's settings: %w", err)
			}
		}
		p, _ := s["permissions"].(map[string]any)
		if p == nil {
			p = map[string]any{}
		}
		ask, _ := p["ask"].([]any)
		p["ask"] = append(ask, "write_file(*)")
		s["permissions"] = p
		b, _ := json.MarshalIndent(s, "", "  ")
		if err = os.WriteFile(filepath.Join(dir, "antigravity-cli", "settings.json"), b, 0o600); err != nil {
			return
		}
		cmd = append(cmd, "--gemini-dir", dir)
	}
	return cmd, env, nil
}
