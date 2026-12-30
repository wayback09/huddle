package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	c, err := parse(Default(), []byte(`{"limit":0,"max_working":3,"agents":[{"id":"agy","off":true},{"id":"command","model":"m"},{"id":"codex","type":"acp","command":["codex-acp"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, a := range c.Agents {
		ids = append(ids, a.ID+a.Model)
	}
	if got := strings.Join(ids, " "); got != "claude opencode commandm codex" || c.Limit != 1 || c.MaxOpen != 3 {
		t.Fatalf("%s %+v", got, c)
	}
	if _, err := parse(Default(), []byte(`{"agents":[{"id":"x"}]}`)); err == nil {
		t.Fatal("incomplete agent accepted")
	}
}

func TestPrepareAgy(t *testing.T) {
	home, data := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	p := filepath.Join(home, ".gemini", "antigravity-cli")
	os.MkdirAll(p, 0o700)
	mine := `{"model":"m","permissions":{"allow":["command(ls)"]}}`
	os.WriteFile(filepath.Join(p, "settings.json"), []byte(mine), 0o600)
	for range 2 { // twice: rules must not pile up
		cmd, _, err := Prepare(Agent{ID: "agy", Command: []string{"agy", "acp"}}, data)
		if err != nil || cmd[2] != "--gemini-dir" {
			t.Fatal(cmd, err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(data, "agy", "antigravity-cli", "settings.json"))
	var s struct {
		Model       string
		Permissions struct{ Allow, Ask []string }
	}
	json.Unmarshal(b, &s)
	if s.Model != "m" || len(s.Permissions.Allow) != 1 || len(s.Permissions.Ask) != 1 || s.Permissions.Ask[0] != "write_file(*)" {
		t.Fatalf("%s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(p, "settings.json")); string(b) != mine {
		t.Fatal("the user's settings changed")
	}
}
