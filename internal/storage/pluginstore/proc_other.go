//go:build !unix && !windows

package pluginstore

import (
	"os"
	"os/exec"
)

type tree struct{ proc *os.Process }

func prepare(*exec.Cmd) {}

func newTree(p *os.Process) *tree { return &tree{p} }

func (t *tree) kill() { t.proc.Kill() }
