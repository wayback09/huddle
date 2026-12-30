package bridge

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestMCP(t *testing.T) {
	var got Request
	s, err := Listen(func(r Request) Response { got = r; return Response{Text: "sent", Error: r.Tool == "bad"} })
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvSocket, s.Path())
	t.Setenv(EnvToken, "me")
	if st, _ := os.Stat(s.dir); st.Mode().Perm() != 0o700 {
		t.Errorf("socket folder is open to others: %v", st.Mode())
	}
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`, `not json`,
		`{"jsonrpc":"2.0","id":"x","method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_agent","arguments":{"name":"agy","message":"hi"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"bad"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"nope"}`,
	}, "\n") + "\n"
	run := func() []string {
		var out bytes.Buffer
		if err := ServeMCP(strings.NewReader(in), &out); err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(out.String()), "\n")
	}
	ls := run()
	if len(ls) != 5 {
		t.Fatalf("%d answers: %v", len(ls), ls)
	}
	for i, want := range []string{`"protocolVersion":"2025-03-26"`, `"name":"hand_over"`, `"text":"sent"`, `"isError":true`, `-32601`} {
		if !strings.Contains(ls[i], want) || !json.Valid([]byte(ls[i])) {
			t.Errorf("answer %d lacks %s: %s", i, want, ls[i])
		}
	}
	if got.Token != "me" {
		t.Errorf("token %q", got.Token)
	}
	s.Close()
	if ls = run(); !strings.Contains(ls[2], "not running") {
		t.Errorf("after closing: %s", ls[2])
	}
}
