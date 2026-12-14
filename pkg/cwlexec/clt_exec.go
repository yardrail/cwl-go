package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Spawning and waiting for tool processes.

// RunProcess spawns the process, waits for it, and returns its exit code.
// A non-zero exit is not an error; only spawn/wait/kill failures are.
func RunProcess(ctx context.Context, spec *ProcessSpec) (int, error) {
	argv := spec.argv()
	if len(argv) == 0 {
		return 0, ErrEmptyCommand
	}

	streams, err := openStreams(spec)
	if err != nil {
		return 0, err
	}

	code, runErr := runArgv(ctx, spec, argv, streams)

	return code, errors.Join(runErr, streams.close())
}

// runArgv spawns and waits for a process with opened streams.
func runArgv(ctx context.Context, spec *ProcessSpec, argv []string, streams *processStreams) (int, error) {
	runCtx, cancel := spec.deadline(ctx)
	defer cancel()

	program, arguments := argv[0], argv[1:]

	cmd := exec.CommandContext(runCtx, program, arguments...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	streams.attach(cmd)

	runErr := cmd.Run()
	if runErr == nil {
		return 0, nil
	}

	killed := killedBy(ctx, runCtx, spec.Timeout)
	if killed != nil {
		return 0, killed
	}

	var exited *exec.ExitError
	if !errors.As(runErr, &exited) {
		return 0, fmt.Errorf("running %q: %w", program, runErr)
	}

	return exited.ExitCode(), nil
}

// deadline derives the process context, applying the tool's time limit if set.
func (s *ProcessSpec) deadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.Timeout <= 0 {
		return context.WithCancel(ctx)
	}

	return context.WithTimeout(ctx, s.Timeout)
}

// killedBy reports why a process was killed, or nil if it exited normally.
func killedBy(ctx, runCtx context.Context, timeout time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w of %s", ErrToolTimeLimit, timeout)
	}

	return nil
}

// processStreams holds opened files for stdin/stdout/stderr. Nil means not redirected.
type processStreams struct {
	in  *os.File
	out *os.File
	err *os.File
}

// openStreams opens the files named by the spec's redirections.
func openStreams(spec *ProcessSpec) (*processStreams, error) {
	streams := &processStreams{in: nil, out: nil, err: nil}

	if spec.Stdin != "" {
		file, err := os.Open(filepath.Clean(spec.Stdin))
		if err != nil {
			return nil, fmt.Errorf("opening stdin: %w", err)
		}

		streams.in = file
	}

	err := streams.capture(spec.Stdout, spec.Stderr)
	if err != nil {
		return nil, errors.Join(err, streams.close())
	}

	return streams, nil
}

// capture creates files for stdout/stderr capture. Empty path means no capture.
func (s *processStreams) capture(stdout, stderr string) error {
	if stdout != "" {
		file, err := createStream(stdout)
		if err != nil {
			return fmt.Errorf("creating stdout: %w", err)
		}

		s.out = file
	}

	if stderr == "" {
		return nil
	}

	file, err := createStream(stderr)
	if err != nil {
		return fmt.Errorf("creating stderr: %w", err)
	}

	s.err = file

	return nil
}

// createStream creates a capture file, making parent directories as needed.
func createStream(path string) (*os.File, error) {
	err := os.MkdirAll(filepath.Dir(path), stageDirPerm)
	if err != nil {
		return nil, err
	}

	return os.OpenFile(filepath.Clean(path), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, stageFilePerm)
}

// attach wires opened files onto the command. Nil fields are left alone (os/exec uses /dev/null).
func (s *processStreams) attach(cmd *exec.Cmd) {
	if s.in != nil {
		cmd.Stdin = s.in
	}

	if s.out != nil {
		cmd.Stdout = s.out
	}

	if s.err != nil {
		cmd.Stderr = s.err
	}
}

// close closes all opened files, joining errors.
func (s *processStreams) close() error {
	var err error

	for _, file := range []*os.File{s.in, s.out, s.err} {
		if file != nil {
			err = errors.Join(err, file.Close())
		}
	}

	return err
}

// hostPath is this host's PATH, which a tool inherits unless its EnvVarRequirement sets one.
func hostPath() string {
	return os.Getenv(envPath)
}
