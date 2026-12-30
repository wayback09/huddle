package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// proc is a child process that speaks one JSON message per line.
type proc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	wmu    sync.Mutex
	done   chan struct{} // closed once the process is gone and output is read
	emu    sync.Mutex
	stderr []byte
	once   sync.Once
}

type tailWriter struct{ p *proc }

func (t tailWriter) Write(b []byte) (int, error) {
	t.p.emu.Lock()
	defer t.p.emu.Unlock()
	t.p.stderr = append(t.p.stderr, b...)
	if n := len(t.p.stderr); n > 4096 {
		t.p.stderr = append([]byte(nil), t.p.stderr[n-4096:]...)
	}
	return len(b), nil
}

// startProc launches the command and calls onLine for every line of output.
func startProc(args, env []string, dir string, onLine func([]byte)) (*proc, error) {
	path, err := exec.LookPath(args[0])
	if err != nil {
		return nil, fmt.Errorf("%s is not installed or not on your PATH", args[0])
	}
	p := &proc{done: make(chan struct{})}
	p.cmd = exec.Command(path, args[1:]...)
	p.cmd.Dir = dir
	for _, kv := range os.Environ() {
		// Huddle may itself be started from inside Claude Code; its session
		// variables must not leak into the agents.
		if strings.HasPrefix(kv, "CLAUDECODE=") || strings.HasPrefix(kv, "CLAUDE_CODE_") {
			continue
		}
		p.cmd.Env = append(p.cmd.Env, kv)
	}
	p.cmd.Env = append(p.cmd.Env, env...)
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p.cmd.Stderr = tailWriter{p}
	p.cmd.WaitDelay = 2 * time.Second
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	// Our own pipe, so that Wait does not close it before we have read it all.
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p.cmd.Stdout = pw
	if err := p.cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return nil, err
	}
	pw.Close()
	read := make(chan struct{})
	go func() {
		defer close(read)
		r := bufio.NewReaderSize(pr, 64<<10)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 1 {
				onLine(line)
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		p.cmd.Wait()
		// A grandchild can hold the pipe open; don't wait on it for ever.
		select {
		case <-read:
		case <-time.After(2 * time.Second):
			pr.Close()
			<-read
		}
		pr.Close()
		close(p.done)
	}()
	return p, nil
}

func (p *proc) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.wmu.Lock()
	defer p.wmu.Unlock()
	_, err = p.stdin.Write(append(b, '\n'))
	return err
}

// exitError explains why the process went away, using its last error output.
func (p *proc) exitError() error {
	p.emu.Lock()
	defer p.emu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(p.stderr)), "\n")
	if len(lines) > 4 {
		lines = lines[len(lines)-4:]
	}
	if t := strings.TrimSpace(strings.Join(lines, "\n")); t != "" {
		return errors.New("the agent closed unexpectedly: " + t)
	}
	return errors.New("the agent closed unexpectedly")
}

// stop closes stdin, then gets firmer. The whole process group is signalled,
// so helpers started by the agent go too.
func (p *proc) stop() {
	p.once.Do(func() {
		p.stdin.Close()
		pg := -p.cmd.Process.Pid
		for _, s := range []struct {
			sig  syscall.Signal
			wait time.Duration
		}{{0, 4 * time.Second}, {syscall.SIGTERM, 3 * time.Second}, {syscall.SIGKILL, 3 * time.Second}} {
			if s.sig != 0 {
				syscall.Kill(pg, s.sig)
			}
			select {
			case <-p.done:
				syscall.Kill(pg, syscall.SIGTERM) // any helper left behind
				return
			case <-time.After(s.wait):
			}
		}
	})
}

func (p *proc) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}
