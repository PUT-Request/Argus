//go:build darwin || linux

package tools

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

type capture struct {
	mu        sync.Mutex
	b         strings.Builder
	limit     int
	truncated bool
	output    func(string)
}

func (w *capture) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	remaining := w.limit - w.b.Len()
	if remaining > 0 {
		q := p[:min(n, remaining)]
		w.b.Write(q)
		if w.output != nil {
			w.output(string(q))
		}
	}
	if n > remaining {
		w.truncated = true
	}
	return n, nil
}
func runShell(ctx context.Context, cwd, command string, timeout time.Duration, limit int, output func(string)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = cwd
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	w := &capture{limit: limit, output: output}
	cmd.Stdout = w
	cmd.Stderr = w
	err := cmd.Run()
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.b.String()
	if w.truncated {
		out += "\n[output limited; narrow the command or redirect to a workspace file and read it in pages]"
	}
	if ctx.Err() != nil {
		return out, fmt.Errorf("shell cancelled or timed out; effects may already exist: %w", ctx.Err())
	}
	if err != nil {
		return out, err
	}
	return out, nil
}
