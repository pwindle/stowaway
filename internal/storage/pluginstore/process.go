package pluginstore

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	stderrKeep  = 8 << 10
	stderrQuote = 1 << 10
)

// ring keeps the last stderrKeep bytes written to it.
type ring struct {
	mu  sync.Mutex
	buf []byte
}

func (r *ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > stderrKeep {
		r.buf = append(r.buf[:0], r.buf[len(r.buf)-stderrKeep:]...)
	}
	return len(p), nil
}

func (r *ring) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}

// proc is one running plugin process. It serves one request at a time.
type proc struct {
	cmd    *exec.Cmd
	in     *os.File // our end of the plugin's stdin
	out    *os.File // our end of the plugin's stdout
	r      *bufio.Reader
	stderr ring
	tree   *tree
	done   chan struct{} // closed once the process has been reaped
	exit   error         // result of Wait, valid after done
	once   sync.Once
}

func startProc(path string, args []string) (*proc, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	p := &proc{in: inW, out: outR, r: bufio.NewReaderSize(outR, 64<<10), done: make(chan struct{})}
	p.cmd = exec.Command(path, args...)
	p.cmd.Stdin, p.cmd.Stdout, p.cmd.Stderr = inR, outW, io.Writer(&p.stderr)
	// A grandchild holding stderr open must not stop us from reaping.
	p.cmd.WaitDelay = 2 * time.Second
	prepare(p.cmd)
	err = p.cmd.Start()
	inR.Close()
	outW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, fmt.Errorf("starting plugin: %w", err)
	}
	p.tree = newTree(p.cmd.Process)
	go func() {
		p.exit = p.cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *proc) alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// kill terminates the plugin and its children and releases its pipes. It is
// safe to call from any goroutine, any number of times.
func (p *proc) kill() {
	p.once.Do(func() {
		p.tree.kill()
		p.in.Close()
		p.out.Close()
	})
}

// reap kills the process and waits for it, so that no zombie is left.
func (p *proc) reap() {
	p.kill()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
	}
}

// diagnostics describes a dead process. secrets are removed from stderr before
// it is cut down to size, so that a cut cannot expose part of one.
func (p *proc) diagnostics(redact func(string) string) string {
	var b strings.Builder
	select {
	case <-p.done:
		if p.cmd.ProcessState != nil {
			fmt.Fprintf(&b, " [%s]", p.cmd.ProcessState)
		}
	default:
	}
	b.WriteString(p.tail(redact))
	return b.String()
}

func (p *proc) tail(redact func(string) string) string {
	s := strings.TrimSpace(redact(p.stderr.String()))
	if s == "" {
		return ""
	}
	if len(s) > stderrQuote {
		s = "..." + s[len(s)-stderrQuote:]
	}
	return fmt.Sprintf("; plugin stderr: %q", s)
}
