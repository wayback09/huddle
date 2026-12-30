package room

import (
	"os"
	"path/filepath"
	"strings"

	"huddle/internal/agent"
)

// Ask is a permission request waiting for the user.
type Ask struct {
	ID    int
	Agent string
	P     *agent.Permission
	Rule  string // what "always" would allow, in words; "" when not offered
	keys  []string
}

// ruleFor works out what "always this session" may cover: the exact same
// command, or edits inside the project folder. Anything else must be asked
// about every time.
func ruleFor(id, dir string, p *agent.Permission) (words string, keys []string) {
	switch {
	case p.Command != "":
		return "this exact command", []string{id + "\x00cmd\x00" + p.Command}
	case p.Edit && len(p.Paths) > 0:
		for _, f := range p.Paths {
			if !inside(dir, f) {
				return "", nil
			}
		}
		return "edits in this folder", []string{id + "\x00edit"}
	}
	return "", nil
}

// inside reports whether file is in dir once links are followed. Git's own
// folder does not count, since files there can run as programs.
func inside(dir, file string) bool {
	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	rd, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	// The file may not exist yet, so resolve the closest parent that does.
	// A link that points nowhere is refused, as its target can't be checked.
	p, rest := filepath.Clean(file), ""
	for {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = filepath.Join(r, rest)
			break
		}
		if _, err := os.Lstat(p); err == nil {
			return false
		}
		up := filepath.Dir(p)
		if up == p {
			return false
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = up
	}
	rel, err := filepath.Rel(rd, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".git" {
			return false
		}
	}
	return true
}
