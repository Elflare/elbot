package processenv

import (
	"cmp"
	"context"
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// ConfigureCommand makes context cancellation terminate the command's process
// tree. It must be called before Start on a command created with a context.
func ConfigureCommand(cmd *exec.Cmd) {
	cmd.Cancel = func() error { return KillProcessTree(cmd) }
}

// KillProcessTree terminates a started command and its descendants. Wait still
// belongs to the caller and joins process exit and stdout/stderr collection.
func KillProcessTree(cmd *exec.Cmd) error {
	return exec.Command("taskkill", "/T", "/F", "/PID", fmt.Sprint(cmd.Process.Pid)).Run()
}

// os/exec closes the initial thread handle. Resume via the process handle
// instead of taking a system-wide thread snapshot for every shell.
var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

type shellProcess struct {
	*exec.Cmd
	ctx   context.Context
	job   windows.Handle // Keeps descendants addressable after the shell exits.
	ready chan struct{}  // Cancellation must wait for job assignment.
}

func (p *shellProcess) Start() error {
	p.ready = make(chan struct{})
	p.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := p.Cmd.Start(); err != nil {
		return err
	}
	err := p.attachAndResume()
	close(p.ready)
	if err != nil {
		_ = p.Process.Kill()
		_ = p.Wait()
	}
	return err
}

func (p *shellProcess) attachAndResume() error {
	if err := ntResumeProcess.Find(); err != nil {
		return err
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create shell job: %w", err)
	}
	p.job = job
	var setupErr error
	err = p.Process.WithHandle(func(handle uintptr) {
		if err := windows.AssignProcessToJobObject(job, windows.Handle(handle)); err != nil {
			setupErr = fmt.Errorf("assign shell to job: %w", err)
			return
		}
		if setupErr = p.ctx.Err(); setupErr != nil {
			return
		}
		if status, _, _ := ntResumeProcess.Call(handle); int32(status) < 0 {
			setupErr = fmt.Errorf("resume shell: NTSTATUS %#x", uint32(status))
		}
	})
	return cmp.Or(err, setupErr)
}

func (p *shellProcess) Cancel() error {
	<-p.ready
	if p.job == 0 {
		return nil // Startup failed; Start reaps the suspended process.
	}
	return windows.TerminateJobObject(p.job, 1)
}

func (p *shellProcess) Wait() error {
	err := p.Cmd.Wait()
	if p.job != 0 {
		windows.CloseHandle(p.job)
	}
	return err
}

// ExitCanceled reports native exit evidence for a termination requested by us.
func ExitCanceled(cmd *exec.Cmd, cancelRequested bool) bool {
	return cancelRequested && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1
}
