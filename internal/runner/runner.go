// Package runner runs a command with credentials in its environment and
// masks their values in its output.
//
// The runner stays between the command and its output for the command's
// whole life: it passes the output on through redactors, forwards
// interruptions, and reports the command's exit. Running the command in
// place of the runner, or masking afterwards, would hand the raw streams to
// whoever reads them. In the foreground of a terminal the command gets a
// terminal of its own, whose output the runner masks on its way to the real
// one, and a monitor on that terminal is the command's parent. Otherwise the
// runner is, and the command's stdout and stderr are pipes.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Entwining/maskey/internal/redact"
	"github.com/Entwining/maskey/internal/store"
)

// Exit statuses of runner failures, following env(1).
const (
	ExitFailure       = 125 // the runner failed, before or after starting the command
	ExitNotExecutable = 126
	ExitNotFound      = 127
)

// Grace periods for cleanup. Processes started by the command can inherit
// its output pipes and keep them open after the command exits; the runner
// stops reading after outputGrace instead of waiting for them. A command
// asked to stop after an output failure is killed after killGrace.
var (
	outputGrace = 2 * time.Second
	killGrace   = 2 * time.Second
)

// Command describes what to run. Each entry sets its name to its value,
// which the command's output masks; Masked are further values it masks
// without setting them, and Variables are NAME=value pairs set after the
// entries, which it does not mask.
type Command struct {
	Path      string
	Args      []string
	Entries   []store.Entry
	Masked    [][]byte
	Variables []string
	Stdin     *os.File
	Stdout    io.Writer
	Stderr    io.Writer
	// Exited, if set, runs once the command has exited, or the monitor that
	// reports its exit has ended without a report. That can be well before
	// Run returns: processes the command started may hold its output pipes
	// open for up to outputGrace, and passing output on can block.
	Exited func()
}

// Exit is how the command ended: an exit code, or the signal that ended
// it.
type Exit struct {
	Code   int
	Signal syscall.Signal
}

// Error is a runner failure; Code is the status to exit with. Message
// never quotes the command, which may be a value put after -- by mistake;
// Err, the failure it describes, may.
type Error struct {
	Code    int
	Message string
	Err     error
}

func (e *Error) Error() string { return e.Message }

func (e *Error) Unwrap() error { return e.Err }

// Run starts the command and waits for it. It returns an *Error when the
// command could not start or its output could not be passed on whole; the
// command is stopped in the latter case even if it would have succeeded.
// It returns ctx's error, without starting the command, if ctx ended first;
// once the command runs, interruptions reach it as signals instead.
func Run(ctx context.Context, c Command) (Exit, error) {
	values := slices.Clone(c.Masked)
	for _, entry := range c.Entries {
		values = append(values, entry.Value)
	}
	stdout, err := redact.NewWriter(c.Stdout, values)
	if err != nil {
		return Exit{}, &Error{Code: ExitFailure, Message: err.Error()}
	}
	stderr := stdout.ForOutput(c.Stderr)

	path, err := exec.LookPath(c.Path)
	if err != nil {
		return Exit{}, execError(err, ExitNotFound)
	}
	cmd := exec.Command(path, c.Args...)
	cmd.Args[0] = c.Path
	// exec keeps the last value of a duplicate key, so entries replace
	// inherited variables of the same names.
	cmd.Env = os.Environ()
	for _, entry := range c.Entries {
		cmd.Env = append(cmd.Env, entry.Name+"="+string(entry.Value))
	}
	cmd.Env = append(cmd.Env, c.Variables...)

	j := &job{started: make(chan struct{})}
	interrupts := make(chan os.Signal, 4)
	// SIGTSTP stays out: once it is notified, Go's runtime on Darwin never
	// lets it stop the process again, and in terminal mode the runner stops
	// itself with the signal that stopped the command, SIGTSTP for Ctrl-Z.
	signal.Notify(interrupts, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(interrupts)
	// Without this, a write to os.Stdout or os.Stderr whose reader went away
	// ends the process by SIGPIPE before stop can end the command; with it,
	// the write fails like any other output failure.
	brokenPipes := make(chan os.Signal, 1)
	signal.Notify(brokenPipes, syscall.SIGPIPE)
	defer signal.Stop(brokenPipes)
	// An interruption before interrupts was registered ended only ctx.
	if err := ctx.Err(); err != nil {
		return Exit{}, err
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-j.started:
		case <-done:
			return
		}
		for {
			select {
			case sig := <-interrupts:
				// The terminal already delivered Ctrl-C and Ctrl-\ to a command
				// in its foreground group.
				if j.group || (sig != syscall.SIGINT && sig != syscall.SIGQUIT) {
					j.signal(sig.(syscall.Signal))
				}
			case <-done:
				return
			}
		}
	}()

	out := &stoppingWriter{w: stdout, stop: j.stop}
	errOut := &stoppingWriter{w: stderr, stop: j.stop}
	var status syscall.WaitStatus
	if interactive(c, values) {
		status, err = runTerminal(cmd, c, j, out, errOut)
	} else {
		status, err = runPipes(cmd, c, j, out, errOut)
	}

	failure := j.finish()
	if failure == nil {
		for _, w := range []*redact.Writer{stdout, stderr} {
			if failure = w.Close(); failure != nil {
				break
			}
		}
	}
	if failure != nil {
		if j.group {
			// Processes the command started may still run in its group.
			j.signal(syscall.SIGKILL)
		}
		return Exit{}, &Error{Code: ExitFailure, Message: "passing on the command's output failed, so the command was stopped: " + failure.Error()}
	}
	if err != nil {
		return Exit{}, err
	}
	if status.Signaled() {
		return Exit{Signal: status.Signal()}, nil
	}
	return Exit{Code: status.ExitStatus()}, nil
}

// runPipes runs cmd with the runner's stdin and its output through pipes.
func runPipes(cmd *exec.Cmd, c Command, j *job, stdout, stderr io.Writer) (syscall.WaitStatus, error) {
	// Sharing the terminal's foreground process group lets the command read
	// the terminal and receive Ctrl-C and Ctrl-Z directly. Otherwise the
	// command gets a group of its own, so interruptions and cleanup reach
	// the processes it starts without touching the runner's caller.
	j.group = !foreground(c.Stdin)
	cmd.Stdin = c.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: j.group}
	cmd.WaitDelay = outputGrace
	if err := cmd.Start(); err != nil {
		return 0, execError(err, ExitFailure)
	}
	j.start(cmd.Process.Pid)
	if c.Exited != nil {
		watchExit(cmd.Process.Pid, c.Exited)
	}
	waitErr := cmd.Wait()
	if cmd.ProcessState == nil {
		// Waiting itself failed, so the command's status is unknown.
		return 0, &Error{Code: ExitFailure, Message: fmt.Sprintf("waiting for the command: %v", waitErr)}
	}
	// errors.Is(waitErr, exec.ErrWaitDelay): processes the command started
	// still hold its output pipes. Their later output is dropped, which
	// exposes nothing, and the command's own status stands.
	return cmd.ProcessState.Sys().(syscall.WaitStatus), nil
}

// watchExit calls exited once the process pid exits. cmd.Wait returns only
// once the child's output pipes close or WaitDelay passes, too late for
// exited, and a kqueue reaps nothing. Registered for a child before
// cmd.Wait can reap it, the watch names no other process. Where the exit
// cannot be watched, exited runs at once, ending early rather than late.
func watchExit(pid int, exited func()) {
	kq, err := unix.Kqueue()
	if err != nil {
		exited()
		return
	}
	watch := unix.Kevent_t{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}
	if _, err := unix.Kevent(kq, []unix.Kevent_t{watch}, nil, nil); err != nil {
		unix.Close(kq)
		exited()
		return
	}
	go func() {
		defer unix.Close(kq)
		events := make([]unix.Kevent_t, 1)
		for {
			if _, err := unix.Kevent(kq, nil, events, nil); err != unix.EINTR {
				break
			}
		}
		exited()
	}()
}

// execError classifies a failure to find or start the command: 127 when
// nothing is there, 126 when something is but cannot run. Its message
// names the cause without the command or its path.
func execError(err error, otherwise int) *Error {
	e := &Error{Code: otherwise, Err: err}
	switch {
	case errors.Is(err, exec.ErrNotFound):
		e.Code, e.Message = ExitNotFound, "the command was not found in PATH"
	case errors.Is(err, exec.ErrDot):
		e.Code, e.Message = ExitNotFound, "the command was found only through a relative PATH entry"
	case errors.Is(err, os.ErrNotExist):
		e.Code, e.Message = ExitNotFound, "there is no file at the command's path"
	case errors.Is(err, os.ErrPermission):
		e.Code, e.Message = ExitNotExecutable, "the command is not executable"
	case errors.Is(err, syscall.EISDIR):
		e.Code, e.Message = ExitNotExecutable, "the command is a directory"
	case errors.Is(err, syscall.ENOEXEC):
		e.Code, e.Message = ExitNotExecutable, "the command is not in a format this Mac can run"
	default:
		// The innermost error is the system's, such as an errno, which
		// os/exec and os wrap with the command's name or path.
		cause := err
		for inner := errors.Unwrap(cause); inner != nil; inner = errors.Unwrap(cause) {
			cause = inner
		}
		e.Message = "starting the command failed: " + cause.Error()
	}
	return e
}

// foreground reports whether f is the runner's controlling terminal, by
// whatever name, and the runner is in its foreground process group.
func foreground(f *os.File) bool {
	if f == nil {
		return false
	}
	group, err := unix.IoctlGetInt(int(f.Fd()), unix.TIOCGPGRP)
	return err == nil && group == unix.Getpgrp()
}

// job is the started command as signals reach it: its process group when
// it has one of its own, otherwise the process alone.
type job struct {
	group   bool
	started chan struct{} // closed once the command runs

	mu      sync.Mutex
	pid     int
	failure error
	kill    *time.Timer
}

func (j *job) start(pid int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.pid = pid
	close(j.started)
	if j.failure != nil {
		j.terminate()
	}
}

func (j *job) signal(sig syscall.Signal) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.send(sig)
}

func (j *job) send(sig syscall.Signal) {
	// Before the command runs there is nobody to signal, and kill(0)
	// would reach the runner's own group.
	if j.pid == 0 {
		return
	}
	pid := j.pid
	if j.group {
		pid = -pid
	}
	_ = syscall.Kill(pid, sig)
}

// stop records the first output failure and stops the command, politely
// and then by force.
func (j *job) stop(err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failure != nil {
		return
	}
	j.failure = err
	if j.pid != 0 {
		j.terminate()
	}
}

func (j *job) terminate() {
	j.send(syscall.SIGTERM)
	j.kill = time.AfterFunc(killGrace, func() { j.signal(syscall.SIGKILL) })
}

// failed reports whether an output failure is stopping the command.
func (j *job) failed() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.failure != nil
}

// finish ends stopping the command and returns the output failure, if any.
func (j *job) finish() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.kill != nil {
		j.kill.Stop()
	}
	return j.failure
}

// stoppingWriter stops the command when its output cannot be passed on,
// instead of letting it run on with nobody reading.
type stoppingWriter struct {
	w    io.Writer
	stop func(error)
}

func (s *stoppingWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		s.stop(err)
	}
	return n, err
}
