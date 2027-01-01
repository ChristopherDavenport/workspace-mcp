package connect

// The ssh dialer: the remote's workspace-mcp serve, run over ssh, as a
// Dialer. The connection is ssh's standard input and output, so host keys,
// authentication and everything else about reaching the machine are ssh's
// and its configuration's.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// SSH is a Dialer to the standard tools acting in t's directory on its
// machine: each connection runs "serve" there over ssh, as
//
//	ssh ... [-p port] -- [user@]host 'sh -c ...'
//
// with --processes, --kind=local and --host=t.Host. The connection's end
// closes the server's standard input, which ends it and the processes it
// started (but for those of a hold, with o.Holds), and, if ssh does not then
// exit, ssh is terminated and then killed. A network that drops is noticed
// within ServerAlive's bound at this end, and the server on the remote ends
// when its sshd notices.
//
// The first connection probes the remote and chooses the program p says it
// runs, copying p.File there when the remote's cache does not hold it. Later
// ones run the program chosen at once, and probe again only when it is gone,
// cannot be run there or, for a copy, has changed: a copy's SHA-256 is
// checked before every run of it. If the remote has a servers declaration at
// ~/.config/workspace-mcp/servers.json, serve is given it (--servers).
//
// A reconnection that has to copy the program again takes as long as the
// copy does, which on a slow link is longer than a Remote gives one by
// default: set ConnectOptions.RedialTimeout, to five minutes for one. A
// connection that is dead ends sooner, by ssh's own ServerAlive bound.
func SSH(t SSHTarget, p Provision, o SSHOptions) Dialer {
	d := &sshDialer{t: t, p: p, o: o}
	return d.dial
}

// check refuses what the dialer was given that it cannot use.
func (d *sshDialer) check() error {
	if err := d.t.check(); err != nil {
		return fmt.Errorf("ssh target: %w", err)
	}
	if err := d.p.check(); err != nil {
		return err
	}
	if err := checkShellValue("project", d.o.Project); err != nil {
		return err
	}
	if d.o.Holds && len(d.o.PassEnv) > 0 {
		return errors.New("pass-env does not go with holds: held work outlives the connection and has no variable of it")
	}
	for _, name := range d.o.PassEnv {
		if name == "" || strings.ContainsFunc(name, func(r rune) bool { return r == '=' || r == ',' || unicode.IsSpace(r) }) {
			return fmt.Errorf("pass-env %q is not a variable name", name)
		}
		if err := checkShellValue("variable name", name); err != nil {
			return err
		}
	}
	for _, name := range d.o.LanguageServers {
		if !languageName(name) {
			return fmt.Errorf("language server %q is not an ecosystem name ([a-z0-9-]+ or all)", name)
		}
	}
	if d.o.LanguageServersMax < 0 {
		return fmt.Errorf("language servers max %d is negative", d.o.LanguageServersMax)
	}
	if d.o.LanguageServersMax > 0 && len(d.o.LanguageServers) == 0 {
		return errors.New("language servers max is set but no language server is")
	}
	for _, name := range d.o.EcosystemChecks {
		if !languageName(name) || strings.HasPrefix(name, "-") {
			return fmt.Errorf("ecosystem %q for checks is not an ecosystem name ([a-z0-9-]+ or all)", name)
		}
	}
	if c := d.o.Checks; c != "" {
		if !strings.HasPrefix(c, "/") {
			return fmt.Errorf("the remote checks file must be an absolute path, not %q", c)
		}
		if err := checkShellValue("checks file", c); err != nil {
			return err
		}
	}
	for _, e := range d.o.Env {
		if name, _, ok := strings.Cut(e, "="); !ok || name == "" {
			// The entry's value is not repeated: it may be a secret.
			return errors.New("an entry of the environment added to ssh is not NAME=value")
		}
	}
	return nil
}

// errProgramGone is a serve's when the shell found no program it could run:
// none, one that cannot be run, or a copy that has changed.
var errProgramGone = errors.New("the program is gone from the remote, or cannot be run there")

func (d *sshDialer) dial(ctx context.Context) (sdk.Transport, error) {
	if err := d.check(); err != nil {
		return nil, err
	}
	if c := d.remembered(); c != nil {
		t, err := d.serve(ctx, c)
		if !errors.Is(err, errProgramGone) {
			return t, err
		}
		d.remember(nil)
	}
	c, err := d.resolve(ctx)
	if err != nil {
		return nil, err
	}
	d.remember(c)
	return d.serve(ctx, c)
}

// languageName says whether name is an ecosystem name of the form the remote's
// --language-servers takes, or all.
func languageName(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// languageUnsupported is the serve script's exit status for a remote program
// whose serve has no --language-servers flag.
const languageUnsupported = 67

// checksUnsupported is the serve script's exit status for a remote program
// whose serve lacks --ecosystem-checks or --checks, when one is asked for.
const checksUnsupported = 68

// holdsUnsupported is the serve script's exit status for a remote program
// whose serve has no --holds flag, when holds are asked for.
const holdsUnsupported = 69

// readyLine is what the serve script says just before it becomes the server.
const readyLine = "ws-ready"

// notADirectory is the serve script's exit status for a path that is not a
// directory.
const notADirectory = 66

// serveScript is the script that becomes the server.
func (d *sshDialer) serveScript(c *sshChosen) (string, error) {
	var q quoter
	words := `exec "$p"`
	for _, w := range d.p.Prefix {
		words += " " + q.quote("prefix word", w)
	}
	words += " serve " + q.quote("directory", "--dir="+c.dir) + " --processes --kind=local " + q.quote("host", "--host="+d.t.Host)
	if d.o.Project != "" {
		words += " " + q.quote("project", "--project="+d.o.Project)
	}
	for _, name := range d.o.PassEnv {
		words += " " + q.quote("variable name", "--pass-env="+name)
	}
	if len(d.o.LanguageServers) > 0 {
		words += " " + q.quote("language servers", "--language-servers="+strings.Join(d.o.LanguageServers, ","))
		if d.o.LanguageServersMax > 0 {
			words += " " + q.quote("language servers max", "--language-servers-max="+strconv.Itoa(d.o.LanguageServersMax))
		}
	}
	if len(d.o.EcosystemChecks) > 0 {
		words += " " + q.quote("ecosystem checks", "--ecosystem-checks="+strings.Join(d.o.EcosystemChecks, ","))
	}
	if d.o.Checks != "" {
		words += " " + q.quote("checks file", "--checks="+d.o.Checks)
	}
	if d.o.Holds {
		words += " --holds"
	}
	s := []string{
		"set -f",
		"p=" + q.quote("program", c.program),
		"d=" + q.quote("directory", c.dir),
		`[ -f "$p" ] && [ -x "$p" ] || { echo "$p: there is no program to run" >&2; exit 127; }`,
		fmt.Sprintf(`[ -d "$d" ] || { echo "$d is not a directory" >&2; exit %d; }`, notADirectory),
	}
	if c.sum != "" {
		// A copy is run only while it is still the local file: the exit is
		// that of a program that is gone, so the next probe copies it again.
		s = append(s, "s=$("+c.hasher+` < "$p")`,
			`[ "${s%% *}" = `+q.quote("checksum", c.sum)+` ] || { echo "$p: the cached copy has changed" >&2; exit 127; }`)
	}
	if len(d.o.LanguageServers) > 0 || len(d.o.EcosystemChecks) > 0 || d.o.Checks != "" || d.o.Holds {
		// A program too old to know a flag is found out before anything runs: its
		// serve -h, which prints the flags and serves nothing, does not name it.
		probe := `"$p"`
		for _, w := range d.p.Prefix {
			probe += " " + q.quote("prefix word", w)
		}
		s = append(s, `h=$(`+probe+` serve -h 2>&1 </dev/null)`)
		if len(d.o.LanguageServers) > 0 {
			s = append(s, `case "$h" in *language-servers*) ;; *) echo "$p: this program does not serve language tools (its serve has no --language-servers flag)" >&2; exit `+strconv.Itoa(languageUnsupported)+`;; esac`)
		}
		if len(d.o.EcosystemChecks) > 0 {
			s = append(s, `case "$h" in *ecosystem-checks*) ;; *) echo "$p: this program does not derive checks (its serve has no --ecosystem-checks flag)" >&2; exit `+strconv.Itoa(checksUnsupported)+`;; esac`)
		}
		if d.o.Checks != "" {
			s = append(s, `case "$h" in *" -checks"*) ;; *) echo "$p: this program does not serve a checks file (its serve has no --checks flag)" >&2; exit `+strconv.Itoa(checksUnsupported)+`;; esac`)
		}
		if d.o.Holds {
			s = append(s, `case "$h" in *" -holds"*) ;; *) echo "$p: this program keeps no work beyond a connection (its serve has no --holds flag)" >&2; exit `+strconv.Itoa(holdsUnsupported)+`;; esac`)
		}
	}
	s = append(s,
		"set --",
		// The remote's declared servers, which serve checks as it reads
		// them: a link is given to it to refuse.
		`case $HOME in /*) s="$HOME/.config/workspace-mcp/servers.json"; if [ -e "$s" ] || [ -L "$s" ]; then set -- "--servers=$s"; fi;; esac`,
		"echo "+readyLine,
		words+` "$@"`)
	return strings.Join(s, "; "), q.err
}

// serve runs the chosen program's serve and waits for the script to say it
// is about to. errProgramGone when there is no program it can run.
func (d *sshDialer) serve(ctx context.Context, c *sshChosen) (sdk.Transport, error) {
	script, err := d.serveScript(c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", d.t, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	proc, err := d.start(script)
	if err != nil {
		return nil, d.errorf("", "starting ssh: %w", err)
	}
	s := &sshStream{d: d, proc: proc, r: bufio.NewReader(proc.stdout), settled: make(chan struct{})}
	stop := context.AfterFunc(ctx, proc.kill)
	err = s.awaitReady()
	if !stop() {
		err = d.errorf(proc.stderr.String(), "%w", ctx.Err())
	}
	if err != nil {
		proc.close()
		return nil, err
	}
	return &sshTransport{s}, nil
}

// sshCloseGrace is how long ssh is given to exit at each step of its end.
const sshCloseGrace = 5 * time.Second

// sshProc is a running ssh, in a process group of its own.
type sshProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *os.File
	stderr *tailBuffer
	grace  time.Duration // sshCloseGrace, or the options'

	done chan struct{} // closed once it is waited for
	err  error         // the wait's, set before done is closed

	once     sync.Once
	closeErr error
}

func (d *sshDialer) start(script string) (*sshProc, error) {
	cmd := d.command(script)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// A pipe of our own, which Wait does not close while it is read.
	stdout, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderr := &tailBuffer{max: sshStderrBound}
	cmd.Stdout, cmd.Stderr = w, stderr
	err = cmd.Start()
	w.Close()
	if err != nil {
		stdout.Close()
		stdin.Close()
		return nil, err
	}
	p := &sshProc{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr, grace: cmp.Or(d.o.grace, sshCloseGrace), done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// exited waits up to d for the process to have been waited for.
func (p *sshProc) exited(d time.Duration) bool {
	select {
	case <-p.done:
		return true
	case <-time.After(d):
		return false
	}
}

func (p *sshProc) signal(sig syscall.Signal) {
	select {
	case <-p.done:
	default:
		signalGroup(p.cmd, sig)
	}
}

func (p *sshProc) kill() { p.signal(syscall.SIGKILL) }

// close ends the process: the end of its input, which ends the server, then,
// if it does not exit, SIGTERM and SIGKILL.
func (p *sshProc) close() error {
	p.once.Do(func() {
		defer p.stdout.Close()
		p.stdin.Close()
		if p.exited(p.grace) {
			return
		}
		p.signal(syscall.SIGTERM)
		if p.exited(p.grace) {
			return
		}
		p.kill()
		if !p.exited(p.grace) {
			p.closeErr = errors.New("ssh did not end when killed")
		}
	})
	return p.closeErr
}

// status is the exit status of a process that ended on its own, or is
// killed here for not ending: -1 for a signal.
func (p *sshProc) status() (code int, err error) {
	if !p.exited(p.grace) {
		p.kill()
		<-p.done
	}
	var exit *exec.ExitError
	switch {
	case p.err == nil:
		return 0, errors.New("exit status 0")
	case errors.As(p.err, &exit):
		return exit.ExitCode(), p.err
	}
	return -1, p.err
}

// sshStream is what the client reads of the server: ssh's standard output
// past what the login shell and the script said before the first JSON-RPC
// message.
type sshStream struct {
	d     *sshDialer
	proc  *sshProc
	r     *bufio.Reader
	noise int    // bytes passed over so far
	first string // the first line of them that says something

	pending []byte // the first message, not yet read

	settled chan struct{} // closed once the first message, or its lack, is read
	err     error         // why there is none, set before settled is closed
}

// line reads the next line, its newline included, or what there is of one at
// the end of the stream, of at most limit bytes; tooLong says it is longer.
func (s *sshStream) line(limit int) (line []byte, tooLong bool, err error) {
	for {
		part, err := s.r.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > limit {
			return line, true, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, false, err
		}
	}
}

// skip counts line as noise, and is the error when there is too much.
func (s *sshStream) skip(line []byte, tooLong bool) error {
	if s.first == "" {
		s.first = clean(string(line[:min(len(line), 400)]))
	}
	s.noise += len(line)
	if tooLong || s.noise > sshNoiseBound {
		return s.d.errorf(s.proc.stderr.String(), "%w", noiseError(s.first))
	}
	return nil
}

// awaitReady reads up to the script's readyLine.
func (s *sshStream) awaitReady() error {
	for {
		line, tooLong, err := s.line(sshNoiseBound)
		// A banner with no newline runs into the line.
		if text, ok := bytes.CutSuffix(line, []byte(readyLine+"\n")); ok {
			s.noise += len(text)
			return nil
		}
		if len(line) > 0 {
			if err := s.skip(line, tooLong); err != nil {
				return err
			}
		}
		if err != nil {
			return s.ended()
		}
	}
}

// refusedStart is err, of a server that will not serve what was asked, as
// ErrRefused: trying again gets the same.
func refusedStart(err error) error { return said(err.Error(), err, ErrRefused) }

// ended is the error of a server that ended before it answered.
func (s *sshStream) ended() error {
	code, exit := s.proc.status()
	stderr := s.proc.stderr.String()
	switch code {
	case 126, 127:
		// The next dial probes again.
		s.d.remember(nil)
		return fmt.Errorf("%w: %w", errProgramGone, s.d.errorf(stderr, "the server's program could not be run: %w", exit))
	case notADirectory:
		return refusedStart(s.d.errorf(stderr, "there is no directory to serve: %w", exit))
	case languageUnsupported:
		return refusedStart(s.d.errorf(stderr, "the remote program does not serve language tools: %w", exit))
	case checksUnsupported:
		return refusedStart(s.d.errorf(stderr, "the remote program does not serve the checks flags asked for: %w", exit))
	case holdsUnsupported:
		return refusedStart(s.d.errorf(stderr, "the remote program keeps no work beyond a connection: %w", exit))
	}
	return s.d.failure("the server ended before it answered", exit, stderr)
}

// isMessage says whether line is a JSON-RPC message.
func isMessage(line []byte) bool {
	var m struct {
		JSONRPC string `json:"jsonrpc"`
	}
	return json.Unmarshal(line, &m) == nil && m.JSONRPC == "2.0"
}

// awaitMessage passes over lines up to the first JSON-RPC message.
func (s *sshStream) awaitMessage() error {
	for {
		limit := sshNoiseBound
		// A line that starts as a message does may be a long one.
		if b, err := s.r.Peek(1); err == nil && b[0] == '{' {
			limit = sdk.DefaultMaxLineLength
		}
		line, tooLong, err := s.line(limit)
		if !tooLong && isMessage(line) {
			s.pending = line
			return nil
		}
		if len(line) > 0 {
			if err := s.skip(line, tooLong); err != nil {
				return err
			}
		}
		if err != nil {
			return s.ended()
		}
	}
}

// lost is why the server ended before it answered, once that is known; nil
// when it answered, or may yet.
func (s *sshStream) lost() error {
	select {
	case <-s.settled:
		return s.err
	default:
		return nil
	}
}

func (s *sshStream) Read(p []byte) (int, error) {
	select {
	case <-s.settled:
	default:
		s.err = s.awaitMessage()
		close(s.settled)
	}
	if s.err != nil {
		return 0, s.err
	}
	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	return s.r.Read(p)
}

// sshWriter is what the client writes to the server; its Close is the
// connection's end.
type sshWriter struct{ s *sshStream }

func (w sshWriter) Write(p []byte) (int, error) {
	n, err := w.s.proc.stdin.Write(p)
	if err == nil {
		return n, nil
	}
	// The reader alone says why, from all the server said: the client closes
	// the connection, and with it what is not read yet, once this returns.
	select {
	case <-w.s.settled:
	case <-time.After(w.s.proc.grace):
		// Something ssh started holds its output open.
		w.s.proc.stdout.Close()
		<-w.s.settled
	}
	return n, cmp.Or(w.s.lost(), err)
}

func (w sshWriter) Close() error { return w.s.proc.close() }

// sshTransport is the connection over one running ssh.
type sshTransport struct{ s *sshStream }

func (t *sshTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	return (&sdk.IOTransport{Reader: io.NopCloser(t.s), Writer: sshWriter{t.s}}).Connect(ctx)
}
