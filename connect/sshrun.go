package connect

// Running the local ssh, and saying what went wrong with it.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

const (
	// sshNoiseBound is the most output that may come before what a script
	// or the program it runs says: a login shell's banner.
	sshNoiseBound = 64 << 10
	// sshOutputBound is the most of a script's output that is kept.
	sshOutputBound = 4 * sshNoiseBound
	// sshStderrBound is how much of the end of ssh's standard error is
	// kept for an error's message.
	sshStderrBound = 4 << 10
)

// sshWaitDelay is how long the wait for an ssh that exited goes on for its
// standard error, which a process it left behind (a connection master) may
// hold open.
const sshWaitDelay = 2 * time.Second

// command is the local ssh running script, in a process group of its own, so
// that ending it ends what it started (a ProxyCommand) and an interrupt
// typed at this process does not.
func (d *sshDialer) command(script string) *exec.Cmd {
	program := d.o.Program
	if program == "" {
		program = "ssh"
	}
	cmd := exec.Command(program, sshArgs(d.t, script)...)
	cmd.Env = localSSHEnviron(d.o.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = sshWaitDelay
	return cmd
}

// signalGroup sends sig to cmd's process group. cmd has started and has not
// been waited for.
func signalGroup(cmd *exec.Cmd, sig syscall.Signal) {
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
		cmd.Process.Signal(sig)
	}
}

// run runs script on the remote to its end, with stdin as its standard input
// (nil is none), and returns the start of its output, at most
// sshOutputBound, and the end of standard error. ctx ends it.
func (d *sshDialer) run(ctx context.Context, script string, stdin *os.File) (out []byte, stderr string, err error) {
	cmd := d.command(script)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stdout, errs := &headBuffer{max: sshOutputBound}, &tailBuffer{max: sshStderrBound}
	cmd.Stdout, cmd.Stderr = stdout, errs
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	// The wait is what reaps the process, so the group is signalled only
	// before it returns.
	var mu sync.Mutex
	waited := false
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !waited {
			signalGroup(cmd, syscall.SIGKILL)
		}
	})
	defer stop()
	err = cmd.Wait()
	mu.Lock()
	waited = true
	mu.Unlock()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		err = nil
	}
	if cerr := ctx.Err(); cerr != nil && err != nil {
		err = fmt.Errorf("%w (%v)", cerr, err)
	}
	return stdout.buf.Bytes(), errs.String(), err
}

// failure is the error of a dial whose ssh ended with err and said stderr,
// doing what.
func (d *sshDialer) failure(what string, err error, stderr string) error {
	code := -1
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	}
	// ssh's own failures are status 255; any other is the remote's.
	if code == 255 {
		has := func(s string) bool { return strings.Contains(stderr, s) }
		switch {
		case has("REMOTE HOST IDENTIFICATION HAS CHANGED"):
			return d.errorf(stderr, "the host key is not the one ssh knows: find out why before removing the old one (ssh-keygen -R): %w", err)
		case has("Host key verification failed"), has("host key is known"):
			return d.errorf(stderr, "the host key is not known: ssh to it once (%s), check the key and accept it: %w", d.byHand(), err)
		case has("Permission denied"):
			return d.errorf(stderr, "permission denied: ssh runs in batch mode and asks for no password or passphrase, so load a key into an ssh agent or name one in ~/.ssh/config, until %q asks nothing: %w", d.byHand(), err)
		case has("Could not resolve hostname"):
			return d.errorf(stderr, "host not found: %w", err)
		}
		return d.errorf(stderr, "ssh failed: %w", err)
	}
	return d.errorf(stderr, "%s: %w", what, err)
}

// errorf is an error of the dial, naming the target, with the last lines of
// standard error: ssh's, and what it relays of the remote's.
func (d *sshDialer) errorf(stderr, format string, args ...any) error {
	err := fmt.Errorf("%s: "+format, append([]any{d.t.String()}, args...)...)
	if said := lastLines(stderr); said != "" {
		return fmt.Errorf("%w; standard error: %s", err, said)
	}
	return err
}

// byHand is the ssh command a person runs to try the target.
func (d *sshDialer) byHand() string {
	if d.t.Port != "" {
		return "ssh -p " + d.t.Port + " " + d.t.destination()
	}
	return "ssh " + d.t.destination()
}

// clean is s as one line with no control or format character.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	return strings.TrimSpace(s)
}

// lastLines are the last lines of stderr that say something, cleaned, as
// one line.
func lastLines(stderr string) string {
	const lines, most = 5, 800
	var out []string
	all := strings.Split(stderr, "\n")
	for i := len(all) - 1; i >= 0 && len(out) < lines; i-- {
		if line := clean(all[i]); line != "" {
			out = append([]string{line}, out...)
		}
	}
	s := strings.Join(out, " / ")
	if len(s) > most {
		s = "..." + strings.ToValidUTF8(s[len(s)-most:], "")
	}
	return s
}

// headBuffer keeps the first max bytes written to it and drops the rest.
type headBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	b.buf.Write(p[:min(len(p), b.max-b.buf.Len())])
	return len(p), nil
}

// tailBuffer keeps the last max bytes written to it. It may be read while it
// is written.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.max; over > 0 {
		b.buf = append(b.buf[:0], b.buf[over:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
