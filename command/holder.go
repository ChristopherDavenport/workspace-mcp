package command

// serve --holds: this process is a connection's and no more. The tools, and the
// work they hold, are in one holder process for the directory, which the first
// serve starts and each later one finds, and passes its standard input and
// output to, byte for byte, over a unix socket in a directory only the user
// enters. A holder takes a serve of its own program and options. One that
// differs it refuses, which the serve tells its client as a refusal of the hold;
// or, with no connection and no work running, it ends, and that serve starts its
// own. A serve that differs only in the values of the variables that servers
// name as secrets is always taken, and told.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

const (
	// holderArg is serve's one argument in a holder, before the socket's path.
	holderArg = "--holder="
	// holderWait bounds the wait for a holder to answer, which is also the time
	// one has to start, the servers it serves among it.
	holderWait = 60 * time.Second
	helloWait  = 10 * time.Second
	helloMost  = 4 << 20
	// holderFirst is how long a holder waits for its first connection, and
	// holderLinger how long one with no connection and no hold stays after that.
	holderFirst  = 30 * time.Second
	holderLinger = time.Second
)

// What a holder that is starting says to the serve that started it.
const (
	holderReady = "ok"
	holderBusy  = "busy"
)

var (
	errHolderBusy = errors.New("another holder has the directory")
	errNoHolder   = errors.New("no holder answers")
)

// connectionVars, and those that begin with one of connectionPrefixes, belong to
// the one connection, login or terminal that brought them, not to the
// workspace, and end with it.
var connectionVars = []string{
	"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS",
	"XDG_RUNTIME_DIR", "XDG_SEAT", "XDG_SEAT_PATH", "XDG_VTNR",
	"TERM", "TERM_PROGRAM", "TERM_PROGRAM_VERSION", "TERM_SESSION_ID", "COLORTERM",
	"TMUX", "TMUX_PANE", "STY", "WINDOWID", "GPG_TTY", "WSL_INTEROP",
}

var connectionPrefixes = []string{"SSH_", "XDG_SESSION_"}

// holderHello is a serve's first line to a holder, and holderReply the
// holder's, after which the connection is the client's. Values says which
// value the serve has of each variable that Config's servers name as secrets,
// and does not give it: its HMAC under Key, which is new for each hello.
type holderHello struct {
	Program, Version string
	Config           json.RawMessage
	Key              []byte            `json:",omitempty"`
	Values           map[string][]byte `json:",omitempty"`
}

type holderReply struct {
	Refused string `json:"refused,omitempty"`
	Note    string `json:"note,omitempty"` // for the standard error of a serve that is taken
}

// serverVars are the variables the servers name as secrets, each once.
func serverVars(servers []handshake.DeclaredServer) []string {
	var names []string
	for _, s := range servers {
		names = append(names, s.Secrets...)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func valueMAC(key []byte, value string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = io.WriteString(m, value)
	return m.Sum(nil)
}

// self is the path that runs this program again, and that reads it: on Linux
// the one of the running process, which is the same program when the file it
// was started from has been replaced.
func self() (string, error) {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", nil
	}
	return os.Executable()
}

// programDigest says which program this is.
func programDigest() (string, error) {
	path, err := self()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// holderSockets are where the socket of dir's holder may be, the one to start a
// holder at first: under the user's cache directory, where that path is short
// enough for a socket, and under /tmp.
func holderSockets(dir string) ([]string, error) {
	real, err := resolve(dir)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(real))
	name := hex.EncodeToString(sum[:8]) + ".sock"
	var socks []string
	if cache, err := os.UserCacheDir(); err == nil {
		if path := filepath.Join(cache, "workspace-mcp", "hold", name); len(path) <= socketPathMax {
			socks = append(socks, path)
		}
	}
	return append(socks, filepath.Join("/tmp", "workspace-mcp-hold-"+strconv.Itoa(os.Geteuid()), name)), nil
}

// holderSocket is the first of socks whose directory is, or can be made, one of
// this user's that no one else enters, as for a container's user with no home
// the one under /tmp. It goes by owner and mode alone, not by whether a file can
// be made there now, which may pass: a holder that runs is looked for at each
// (greetAt).
func holderSocket(socks []string) (sock string, err error) {
	for _, sock = range socks {
		if err = private(filepath.Dir(sock)); err == nil {
			break
		}
	}
	return sock, err
}

// private makes dir, or takes the one there, as a directory of this user's that
// no one else enters. A link is refused.
func private(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return mine(dir)
}

// mine is private of a directory that is there, which it does not make.
func mine(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !fi.IsDir() || !ok || int64(st.Uid) != int64(os.Geteuid()) {
		return fmt.Errorf("%s is not a directory of yours", dir)
	}
	if fi.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// holderRefusal is what a holder that does not take a serve says of it.
type holderRefusal struct{ why string }

func (e *holderRefusal) Error() string { return e.why }

// refuse answers each request of the client's with why and reason, as a server
// refuses a hold (handshake.Refusal), so that a client reads it as that over any
// pipe, until the client hangs up or ctx ends.
func refuse(ctx context.Context, std Stdio, reason, why string) error {
	data, err := json.Marshal(handshake.Refusal{Reason: reason})
	if err != nil {
		return err
	}
	answer := func(line []byte) error {
		msg, err := jsonrpc.DecodeMessage(line)
		req, ok := msg.(*jsonrpc.Request)
		if err != nil || !ok || !req.IsCall() {
			return nil
		}
		out, err := jsonrpc.EncodeMessage(&jsonrpc.Response{ID: req.ID,
			Error: &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "executor: " + why, Data: data}})
		if err != nil {
			return err
		}
		_, err = std.Out.Write(append(out, '\n'))
		return err
	}
	done := make(chan error, 1)
	go func() {
		r := bufio.NewReader(std.In)
		for {
			line, err := readLine(r, helloMost)
			if aerr := answer(line); aerr != nil {
				done <- aerr
				return
			}
			if err != nil {
				done <- nil // the client hung up
				return
			}
		}
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

// throughHolder is serve --holds: it passes std to the directory's holder,
// which it starts when there is none, until either end closes or ctx ends.
func throughHolder(ctx context.Context, so ServeOptions, std Stdio, o Options) int {
	fail := func(err error) int {
		fmt.Fprintf(std.Err, "%s serve: %v\n", o.name(), err)
		return 1
	}
	// answer says why the client is not passed on, to it as well as on standard
	// error.
	answer := func(reason string, why error) int {
		code := fail(why)
		if err := refuse(ctx, std, reason, why.Error()); err != nil {
			return fail(err)
		}
		return code
	}
	unreached := func(err error) int { return answer(handshake.HoldUnreachable, err) }
	// Resolved, so that a directory has one holder however it is spelled.
	dir, err := resolve(so.Dir)
	if err != nil {
		return unreached(err)
	}
	so.Dir, so.Env, so.Local, so.Stderr = dir, nil, nil, nil
	config, err := json.Marshal(so)
	if err != nil {
		return unreached(err)
	}
	program, err := programDigest()
	if err != nil {
		return unreached(err)
	}
	vars := serverVars(so.Servers)
	socks, err := holderSockets(dir)
	if err != nil {
		return unreached(err)
	}
	deadline := time.Now().Add(holderWait)
	for wait := 10 * time.Millisecond; ctx.Err() == nil; wait = min(2*wait, 500*time.Millisecond) {
		asked := holderHello{Program: program, Version: o.version(), Config: config, Key: make([]byte, 32), Values: map[string][]byte{}}
		_, _ = rand.Read(asked.Key) // it does not fail
		for _, name := range vars {
			if v, ok := os.LookupEnv(name); ok {
				asked.Values[name] = valueMAC(asked.Key, v)
			}
		}
		hello, err := json.Marshal(asked)
		if err != nil {
			return unreached(err)
		}
		c, r, note, err := greetAt(socks, hello)
		if err == nil {
			defer c.Close()
			if note != "" {
				fmt.Fprintf(std.Err, "%s serve: %s\n", o.name(), note)
			}
			if err := passThrough(ctx, c, r, std); err != nil {
				return fail(err)
			}
			return 0
		}
		var refused *holderRefusal
		if errors.As(err, &refused) {
			return answer(handshake.HoldServer, err)
		}
		if !errors.Is(err, errNoHolder) {
			return unreached(err)
		}
		sock, err := holderSocket(socks)
		if err != nil {
			return unreached(err)
		}
		if time.Now().After(deadline) {
			return unreached(fmt.Errorf("no holder answers at %s, after %v (what one said is in %s.log, and its process id in %s.lock)", sock, holderWait, sock, sock))
		}
		switch err := startHolder(ctx, o, sock, config, vars); {
		case err == nil:
			continue
		case !errors.Is(err, errHolderBusy):
			return unreached(err)
		}
		// One is starting, or ending.
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
	}
	return 0
}

// greetAt greets the holder that answers at one of socks, in a directory of
// this user's. errNoHolder is when none does.
func greetAt(socks []string, hello []byte) (*net.UnixConn, *bufio.Reader, string, error) {
	for _, sock := range socks {
		if mine(filepath.Dir(sock)) != nil {
			continue
		}
		if c, r, note, err := greet(sock, hello); !errors.Is(err, errNoHolder) {
			return c, r, note, err
		}
	}
	return nil, nil, "", errNoHolder
}

// greet connects to the holder at sock and says hello, and returns the
// holder's note. errNoHolder is when none is there, or the one there is ending.
func greet(sock string, hello []byte) (*net.UnixConn, *bufio.Reader, string, error) {
	nc, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return nil, nil, "", errNoHolder
	}
	c := nc.(*net.UnixConn)
	r := bufio.NewReader(c)
	var reply holderReply
	answer := func() error {
		if err := c.SetDeadline(time.Now().Add(helloWait)); err != nil {
			return err
		}
		if _, err := c.Write(append(slices.Clip(hello), '\n')); err != nil {
			return errNoHolder
		}
		line, err := readLine(r, helloMost)
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded):
			return fmt.Errorf("the holder at %s does not answer", sock)
		case err != nil:
			return errNoHolder
		}
		if err := json.Unmarshal(line, &reply); err != nil {
			return fmt.Errorf("what answers at %s is not a holder", sock)
		}
		if reply.Refused != "" {
			return &holderRefusal{reply.Refused}
		}
		return c.SetDeadline(time.Time{})
	}
	if err := answer(); err != nil {
		c.Close()
		return nil, nil, "", err
	}
	return c, r, reply.Note, nil
}

// readLine reads one line of at most most bytes.
func readLine(r *bufio.Reader, most int) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > most {
			return nil, errors.New("the line is too long")
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, err
		}
	}
}

// passThrough copies std to the holder and back, byte for byte. The end of
// std.In is passed on, and the holder then closes; ctx's end drops the
// connection.
func passThrough(ctx context.Context, c *net.UnixConn, from *bufio.Reader, std Stdio) error {
	go func() {
		_, _ = io.Copy(c, std.In)
		_ = c.CloseWrite()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(std.Out, from)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

// startHolder starts a holder of what config says at sock and waits until it
// listens. It is in a session of its own, with no descriptor of this process's
// and, of its environment, holderEnv and vars, the variables the servers name as
// secrets: the holder gives each to its server and takes them all out of what
// its commands get, as serve does. errHolderBusy is when another has the
// directory.
func startHolder(ctx context.Context, o Options, sock string, config []byte, vars []string) error {
	path, err := self()
	if err != nil {
		return err
	}
	ready, said, err := os.Pipe()
	if err != nil {
		return err
	}
	defer ready.Close()
	logged, err := holderLog(sock + ".log")
	if err != nil {
		said.Close()
		return err
	}
	cmd := exec.Command(path, o.words("serve", holderArg+sock)...)
	cmd.Args[0] = os.Args[0]
	cmd.Env, cmd.Dir = holderEnv(os.Environ()), "/"
	for _, name := range vars {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	cmd.Stdin, cmd.Stderr = bytes.NewReader(config), logged
	cmd.ExtraFiles = []*os.File{said}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	sealDescriptors()
	err = cmd.Start()
	said.Close()
	logged.Close()
	if err != nil {
		return fmt.Errorf("starting the holder: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	if err := ready.SetReadDeadline(time.Now().Add(holderWait)); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { ready.Close() })()
	b, err := io.ReadAll(io.LimitReader(ready, 1<<16))
	if err != nil {
		return fmt.Errorf("starting the holder: %w", err)
	}
	switch string(b) {
	case holderReady:
		return nil
	case holderBusy:
		return errHolderBusy
	case "":
		return fmt.Errorf("the holder ended as it started: see %s.log", sock)
	}
	return errors.New(string(b))
}

// holderEnv is env as a holder keeps it: what every serve gives its commands
// (tools.DefaultEnv), less what is one connection's. Held work outlives the
// connection that started the holder. A serve cannot tell its workspace's
// variables from its starter's, so what else the starter passed stays: whoever
// starts a serve --holds passes nothing of its own.
func holderEnv(env []string) []string {
	return slices.DeleteFunc(tools.ChildEnv(env, nil), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(connectionVars, name) ||
			slices.ContainsFunc(connectionPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
	})
}

// sealDescriptors marks every descriptor of this process past its standard
// three to be closed in a program it starts: those it was itself started with
// among them, which are not so marked.
func sealDescriptors() {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return
	}
	for _, e := range entries {
		if fd, err := strconv.Atoi(e.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
}

// holderLog opens the file a holder's standard error goes to, emptied when it
// has grown large.
func holderLog(path string) (*os.File, error) {
	flags := os.O_WRONLY | os.O_CREATE | os.O_APPEND | syscall.O_NOFOLLOW
	if fi, err := os.Lstat(path); err == nil && fi.Size() > 1<<20 {
		flags |= os.O_TRUNC
	}
	return os.OpenFile(path, flags, 0o600)
}

// lockHolder takes the lock that a directory's one holder has for as long as it
// runs, and writes its process id there.
func lockHolder(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errHolderBusy
		}
		return nil, err
	}
	err = f.Truncate(0)
	if err == nil {
		_, err = fmt.Fprintf(f, "%d\n", os.Getpid())
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// holder is the process that has a directory's tools.
type holder struct {
	a     *assembled
	hello holderHello // what it is
	vars  []string    // the variables its servers name as secrets

	mu    sync.Mutex
	conns int
	// served counts the connections passed to, which keep the holder from
	// giving way.
	served  int
	wait    time.Duration // how long it stays with nothing to do
	closing bool
}

// runHolder is the holder at sock: it reads what to serve from std.In, says on
// descriptor 3 that it listens, or why not, and serves until it has had no
// connection and no hold for a while, it gives way to a serve that differs, or
// ctx ends.
func runHolder(ctx context.Context, sock string, std Stdio, o Options) int {
	syscall.CloseOnExec(3)
	said := os.NewFile(3, "holder ready")
	say := func(s string) {
		_, _ = io.WriteString(said, s)
		_ = said.Close()
	}
	fail := func(err error) int {
		fmt.Fprintf(std.Err, "%s: holder %d: %v\n", o.name(), os.Getpid(), err)
		say(err.Error())
		return 1
	}
	config, err := io.ReadAll(io.LimitReader(std.In, helloMost))
	if err != nil {
		return fail(err)
	}
	var so ServeOptions
	if err := json.Unmarshal(config, &so); err != nil {
		return fail(fmt.Errorf("the holder was not told what to serve: %w", err))
	}
	lock, err := lockHolder(sock + ".lock")
	if errors.Is(err, errHolderBusy) {
		say(holderBusy)
		return 0
	}
	if err != nil {
		return fail(err)
	}
	defer lock.Close() // the lock is held until the process ends
	so.Env, so.Stderr = tools.DefaultEnv(nil), std.Err
	vso, err := so.validate(o)
	if err != nil {
		return fail(err)
	}
	vso.holds = &offer.HoldOptions{}
	program, err := programDigest()
	if err != nil {
		return fail(err)
	}
	a, err := assemble(ctx, o, vso)
	if err != nil {
		return fail(err)
	}
	ln, err := listenUnix(sock)
	if err != nil {
		return fail(errors.Join(err, a.close()))
	}
	h := &holder{a: a, hello: holderHello{Program: program, Version: o.version(), Config: config}, vars: serverVars(so.Servers), wait: holderFirst}
	say(holderReady)
	h.serve(ctx, ln)
	if err := a.close(); err != nil {
		fmt.Fprintf(std.Err, "%s: holder %d: %v\n", o.name(), os.Getpid(), err)
		return 1
	}
	return 0
}

// serve takes connections on ln until the holder has had nothing to do for its
// wait, it gives way, or ctx ends, and closes ln.
func (h *holder) serve(ctx context.Context, ln net.Listener) {
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			h.mu.Lock()
			if h.closing {
				h.mu.Unlock()
				c.Close()
				continue
			}
			h.conns++
			h.wait = holderLinger
			h.mu.Unlock()
			go h.connection(ctx, c)
		}
	}()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	idleSince := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			h.mu.Lock()
			if h.conns > 0 || h.a.srv.Holds() > 0 {
				idleSince = now
			}
			if h.closing || now.Sub(idleSince) >= h.wait {
				h.closing = true
				h.mu.Unlock()
				return
			}
			h.mu.Unlock()
		}
	}
}

// connection is one serve's connection: its hello, then its client's session.
func (h *holder) connection(ctx context.Context, c net.Conn) {
	defer func() {
		c.Close()
		h.mu.Lock()
		defer h.mu.Unlock()
		h.conns--
	}()
	r := bufio.NewReader(c)
	if err := c.SetDeadline(time.Now().Add(helloWait)); err != nil {
		return
	}
	line, err := readLine(r, helloMost)
	if err != nil {
		return
	}
	var asked holderHello
	if err := json.Unmarshal(line, &asked); err != nil {
		return
	}
	refused, note := h.refuses(asked), ""
	if refused == "" {
		note = h.otherValues(asked)
	}
	h.mu.Lock()
	switch {
	case h.closing:
		h.mu.Unlock()
		return
	case refused == "":
		h.served++
		defer func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.served--
		}()
	case h.served == 0 && !h.a.srv.HoldsRunning():
		// Nobody is here and nothing runs: this one ends, unanswered, and the
		// serve that asked starts its own once the directory is free.
		h.closing = true
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	reply, err := json.Marshal(holderReply{Refused: refused, Note: note})
	if err != nil {
		return
	}
	if _, err := c.Write(append(reply, '\n')); err != nil || refused != "" {
		return
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return
	}
	t := &sdk.IOTransport{Reader: readerClosing{Reader: r, Closer: c}, Writer: nopCloser{c}}
	ss, err := h.a.srv.Connect(context.WithoutCancel(ctx), t, nil)
	if err != nil {
		return
	}
	_ = ss.Wait()
}

// refuses is why a serve that says asked is not passed to this holder, "" when
// it is. It names what differs and no value of it.
func (h *holder) refuses(asked holderHello) string {
	at := fmt.Sprintf("this workspace is held by process %d on this machine", os.Getpid())
	end := "it gives way once it has no connection and no work running, and stopping it ends its work"
	if asked.Program != h.hello.Program {
		return fmt.Sprintf("%s, which is another version of the program (%s; this one is %s): %s", at, h.hello.Version, asked.Version, end)
	}
	var have, want map[string]json.RawMessage
	if json.Unmarshal(h.hello.Config, &have) != nil || json.Unmarshal(asked.Config, &want) != nil {
		return at + ", and what this one asks for cannot be read"
	}
	var differ []string
	for name := range want {
		if !bytes.Equal(have[name], want[name]) {
			differ = append(differ, name)
		}
	}
	if len(differ) == 0 {
		return ""
	}
	slices.Sort(differ)
	return fmt.Sprintf("%s, which was started with other options (%s): ask for the same; %s", at, strings.Join(differ, ", "), end)
}

// otherValues is what a serve that says asked, and is taken, is told of the
// variables the servers name as secrets that it has and the holder has not, or
// has another value of; "" of none. One the serve lacks, as another login
// often does, is no difference. It names them and no value.
func (h *holder) otherValues(asked holderHello) string {
	var said []string
	for _, name := range h.vars {
		sum, there := asked.Values[name]
		v, here := os.LookupEnv(name)
		switch {
		case !there:
		case !here:
			said = append(said, fmt.Sprintf("the holder of this workspace (process %d) was started without %s, so the server that names it does not start until the holder ends", os.Getpid(), name))
		case !hmac.Equal(sum, valueMAC(asked.Key, v)):
			said = append(said, fmt.Sprintf("%s differs from what the holder of this workspace (process %d) was started with; its server keeps the old value until the holder ends", name, os.Getpid()))
		}
	}
	return strings.Join(said, ". ")
}

// readerClosing is a reader with the close of what it reads.
type readerClosing struct {
	io.Reader
	io.Closer
}
