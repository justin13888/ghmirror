package gitx

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
)

// killOnCancel puts the child in its own process group and arranges for the
// whole group to be stopped when the command's context ends: SIGTERM first,
// so git removes its lock files and temporary files on the way out. If the
// child is still there after WaitDelay, os/exec kills it with SIGKILL. The
// returned function must run after Wait: it SIGKILLs whatever is left of a
// cancelled command's group (helpers such as git-remote-https that ignored
// SIGTERM or outlived their parent).
func (r *Runner) killOnCancel(cmd *exec.Cmd) (stop func()) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = r.waitDelay
	var cancelled atomic.Bool
	cmd.Cancel = func() error {
		cancelled.Store(true)
		// Negative PID: the whole process group.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return func() {
		if cancelled.Load() && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
}

// startAndWait runs cmd with stdin fed from an OS pipe we own. os/exec would
// otherwise wait for its own copy from stdin to finish, and a reader that
// never returns (a stalled HTTP body, say) would keep Wait blocked long
// after the child was killed. Here the child's exit closes the pipe; the
// copying goroutine ends as soon as the caller's reader lets go.
func startAndWait(cmd *exec.Cmd, stdin io.Reader) error {
	if stdin == nil {
		return cmd.Run()
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create stdin pipe: %w", err)
	}
	cmd.Stdin = pr
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return err
	}
	_ = pr.Close() // the child holds its own copy
	go func() {
		_, _ = io.Copy(pw, stdin) // ends with EPIPE or ErrClosed once the child is gone
		_ = pw.Close()
	}()
	err = cmd.Wait()
	_ = pw.Close()
	return err
}
