package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"

	"github.com/shayuc137/sshq/internal/sshclient"
	"golang.org/x/crypto/ssh"
)

const MaxBufferedBytes = 10 * 1024 * 1024 // 10 MiB per stream

type ExitError struct {
	Code int
	// Passthrough marks --raw mode: the process exit code mirrors the remote
	// exit code verbatim instead of normalizing to the tri-state 1.
	Passthrough bool
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("exit %d", e.Code)
}

func (e *ExitError) ProcessExitCode() int {
	if e.Passthrough {
		return e.Code
	}
	return 1
}

func Run(ctx context.Context, client *sshclient.Client, command string, stdout, stderr io.Writer) (int, error) {
	return runSession(ctx, client, command, nil, stdout, stderr)
}

var errExecRejected = errors.New("SSH server rejected the exec request. The command did not start")

func runSession(ctx context.Context, client *sshclient.Client, command string, script []byte, stdout, stderr io.Writer) (int, error) {
	session, err := client.NewSession()
	if err != nil {
		return -1, fmt.Errorf("create session: %w", err)
	}
	defer session.Close()

	out, diag := &outputStream{dst: stdout}, &outputStream{dst: stderr}
	session.Stdout, session.Stderr = out, diag

	var stdin io.WriteCloser
	if len(script) > 0 {
		stdin, err = session.StdinPipe()
		if err != nil {
			return -1, fmt.Errorf("stdin pipe: %w", err)
		}
	}

	done := make(chan error, 1)
	go func() {
		if err := session.Start(command); err != nil {
			// x/crypto/ssh exposes no typed refusal. Only this exact Start
			// error means a negative reply; a transport error can lose the
			// reply after the server has already accepted the request.
			if err.Error() == "ssh: command "+command+" failed" {
				done <- errExecRejected
			} else {
				done <- fmt.Errorf("SSH exec request: %w", err)
			}
			return
		}
		if stdin != nil {
			// An early exit can close stdin mid-write. Only Wait tells us if
			// the command exited, and it also joins both output copies.
			_, _ = stdin.Write(script)
			_ = stdin.Close()
		}
		done <- session.Wait()
	}()

	select {
	case <-ctx.Done():
		session.Signal(ssh.SIGKILL)
		session.Close()
		return -1, fmt.Errorf("execution cancelled: %w", ctx.Err())
	case err := <-done:
		// Wait prioritizes non-zero status over copy errors.
		if out.failed || diag.failed {
			err = errors.New("remote output write failed")
		}
		if err == nil {
			return 0, nil
		}
		if exitErr, ok := err.(*ssh.ExitError); ok {
			return exitErr.ExitStatus(), nil
		}
		if err == errExecRejected {
			return -1, err
		}
		if _, missing := err.(*ssh.ExitMissingError); missing {
			return -1, fmt.Errorf("no exit status received. The SSH connection dropped or the remote closed the session early. "+
				"The command may have run fully or partly, or may still be running. Outcome unknown (received stdout: %d bytes, stderr: %d bytes)", out.received, diag.received)
		}
		return -1, fmt.Errorf("the command may have run. Outcome unknown (%w). Received stdout: %d bytes, stderr: %d bytes", err, out.received, diag.received)
	}
}

type outputStream struct {
	dst      io.Writer
	received int64
	failed   bool
}

func (s *outputStream) Write(p []byte) (int, error) {
	s.received += int64(len(p))
	if s.dst == nil {
		return len(p), nil
	}
	n, err := s.dst.Write(p)
	s.failed = err != nil || n != len(p)
	return n, err
}

type Result struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

func RunBuffered(ctx context.Context, client *sshclient.Client, command string) (*Result, error) {
	var out bufferedOutput
	return out.result(Run(ctx, client, command, &out.stdout, &out.stderr))
}

type OutputLimitError struct {
	ExitCode int
}

func (e *OutputLimitError) Error() string {
	return fmt.Sprintf("remote command finished with exit code %d; output exceeded the %d MiB per-stream limit and was not returned", e.ExitCode, MaxBufferedBytes>>20)
}

// ErrOutputOverflow marks a deadline that hit after a stream had already passed
// the limit. A longer timeout alone cannot return that output.
var ErrOutputOverflow = fmt.Errorf("output had already exceeded the %d MiB per-stream limit", MaxBufferedBytes>>20)

type bufferedOutput struct {
	stdout, stderr limitedWriter
}

func (o *bufferedOutput) result(code int, err error) (*Result, error) {
	exceeded := o.stdout.exceeded.Load() || o.stderr.exceeded.Load()
	if err != nil {
		if exceeded && errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w; %w", err, ErrOutputOverflow)
		}
		return nil, err
	}
	if exceeded {
		return nil, &OutputLimitError{ExitCode: code}
	}
	return &Result{ExitCode: code, Stdout: o.stdout.buf.String(), Stderr: o.stderr.buf.String()}, nil
}

type limitedWriter struct {
	buf strings.Builder
	// Atomic because a cancelled run returns while ssh may still be copying.
	exceeded atomic.Bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	// A short write stops ssh's copy loop and eventually blocks the
	// remote process on its channel window. Keep draining until exit.
	keep := min(len(p), MaxBufferedBytes-w.buf.Len())
	if keep < len(p) {
		w.exceeded.Store(true)
	}
	w.buf.Write(p[:keep])
	return len(p), nil
}
