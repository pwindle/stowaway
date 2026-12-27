//go:build unix

package pluginstore

import (
	"os"
	"os/exec"
	"syscall"
)

// tree is the plugin's process group.
type tree struct{ proc *os.Process }

func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func newTree(p *os.Process) *tree { return &tree{p} }

// kill is called once per process.
func (t *tree) kill() {
	syscall.Kill(-t.proc.Pid, syscall.SIGKILL)
	t.proc.Kill()
}
