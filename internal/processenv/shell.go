package processenv

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os/exec"
)

// RunShell runs a command created by Environment.CommandContext with ctx.
// A cancellation cleanup failure is reported separately from the command result.
func RunShell(ctx context.Context, cmd *exec.Cmd, stdout, stderr io.Writer) (error, error) {
	p := shellProcess{Cmd: cmd, ctx: ctx}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err, nil
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		stdoutPipe.Close()
		cmd.Stdout.(io.Closer).Close() // Start won't run to close the write end.
		return err, nil
	}

	// Capture the configured group kill on Unix or the job cancellation on Windows.
	kill := p.Cancel
	var canceled, cleanupErr error
	cmd.Cancel = func() error {
		canceled = p.ctx.Err()
		cleanupErr = kill()
		if cleanupErr != nil {
			_ = cmd.Process.Kill()
		}
		stdoutPipe.Close()
		stderrPipe.Close()
		return cleanupErr
	}
	if err := p.Start(); err != nil {
		return err, nil
	}

	// Drain before Wait: os/exec must keep watching for cancellation if a
	// descendant holds the pipes open after the shell itself has exited.
	outDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(stdout, stdoutPipe)
		outDone <- err
	}()
	_, stderrErr := io.Copy(stderr, stderrPipe)
	stdoutErr := <-outDone
	err = p.Wait() // Joins cmd.Cancel before we read its result.
	return cmp.Or(canceled, err, errors.Join(stdoutErr, stderrErr)), cleanupErr
}
