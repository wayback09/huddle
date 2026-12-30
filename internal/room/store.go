package room

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"huddle/internal/agent"
)

// Meta is the saved state of a room, apart from its messages.
type Meta struct {
	ID       string            `json:"id"`
	Dir      string            `json:"dir"`
	Title    string            `json:"title"`
	Updated  time.Time         `json:"updated"`
	Limit    int               `json:"limit"`
	Sessions map[string]string `json:"sessions"` // agent id -> its own session id
	Seen     map[string]int    `json:"seen"`     // agent id -> last message it was told about
	Models   map[string]string `json:"models"`
}

// ModelList is what an agent offered when it was last started.
type ModelList struct {
	All     []agent.Model `json:"all"`
	Default string        `json:"default"`
}

// Prefs is remembered across chats.
type Prefs struct {
	Models map[string]string    `json:"models"` // agent id -> chosen model
	Lists  map[string]ModelList `json:"lists"`
}

func loadPrefs(data string) Prefs {
	var p Prefs
	if b, err := os.ReadFile(filepath.Join(data, "prefs.json")); err == nil {
		json.Unmarshal(b, &p)
	}
	if p.Models == nil {
		p.Models = map[string]string{}
	}
	if p.Lists == nil {
		p.Lists = map[string]ModelList{}
	}
	return p
}

func savePrefs(data string, p Prefs) error {
	b, _ := json.Marshal(p)
	return replaceFile(data, "prefs.json", b)
}

// replaceFile writes a file in one step, so that a crash can't leave half of it.
func replaceFile(dir, name string, b []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, name+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}

func roomDir(data, id string) string { return filepath.Join(data, "rooms", id) }

func saveMeta(data string, m Meta) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	return replaceFile(roomDir(data, m.ID), "meta.json", b)
}

func appendMessage(data, id string, m Message) error {
	f, err := os.OpenFile(filepath.Join(roomDir(data, id), "chat.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(m)
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}

func loadMeta(data, id string) (Meta, error) {
	var m Meta
	b, err := os.ReadFile(filepath.Join(roomDir(data, id), "meta.json"))
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err
}

func loadMessages(data, id string) ([]Message, error) {
	f, err := os.Open(filepath.Join(roomDir(data, id), "chat.jsonl"))
	if os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Message
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		var m Message
		if json.Unmarshal(line, &m) == nil && m.ID > 0 {
			out = append(out, m)
		}
		if err != nil {
			return out, nil
		}
	}
}

// List returns the saved rooms, newest first.
func List(data string) []Meta {
	es, _ := os.ReadDir(filepath.Join(data, "rooms"))
	var out []Meta
	for _, e := range es {
		if m, err := loadMeta(data, e.Name()); err == nil && m.ID == e.Name() {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out
}
