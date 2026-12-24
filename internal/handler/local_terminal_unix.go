//go:build !windows

package handler

import (
	"os"
	"os/exec"

	creackpty "github.com/creack/pty"
)

type realPTY struct {
	file *os.File
}

type pty struct {
	f   *realPTY
	pid int
}

func openPTY(cmd *exec.Cmd, cols, rows uint16) (*pty, error) {
	f, err := creackpty.StartWithSize(cmd, &creackpty.Winsize{
		Cols: cols,
		Rows: rows,
	})
	if err != nil {
		return nil, err
	}
	return &pty{f: &realPTY{file: f}, pid: cmd.Process.Pid}, nil
}

func (p *pty) Pid() int                      { return p.pid }
func (p *pty) Read(buf []byte) (int, error)  { return p.f.file.Read(buf) }
func (p *pty) Write(buf []byte) (int, error) { return p.f.file.Write(buf) }
func (p *pty) close()                        { p.f.file.Close() }
func (p *pty) resize(cols, rows uint16) {
	creackpty.Setsize(p.f.file, &creackpty.Winsize{Cols: cols, Rows: rows})
}
