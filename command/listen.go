package command

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/box"
)

// The words of the listener's refusals: fixed, so that none says more than it must.
const (
	redeemHeader      = "X-Workspace-Redeem"
	sessionHeader     = "Mcp-Session-Id"
	tooManySessions   = "this server holds as many connections as it may"
	tooManySecrets    = "too many wrong secrets: try again later"
	secretRefused     = "this secret opens nothing"
	redeemFailed      = "the derived place could not be opened"
	closingServer     = "the server is closing"
	maxRequestBytes   = 16 << 20
	socketPathMax     = 100
	failuresPerMinute = 16
)

// listenFlags are the box command's flags that make it serve over HTTP.
type listenFlags struct {
	addr          string
	tokenFile     string
	idle          time.Duration
	maxSessions   int
	noStdio       bool
	exitWithStdio bool
}

func (l *listenFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&l.addr, "listen", "", "also serve over HTTP on this machine: 127.0.0.1:PORT, [::1]:PORT, localhost:PORT (port 0 picks one) or unix:/absolute/path.sock; each connection is a session with a place of its own, and one that presents X-Workspace-Redeem opens the derived place that secret names; needs --token-file unless it is a unix socket")
	fs.StringVar(&l.tokenFile, "token-file", "", "the file holding the bearer token every HTTP request must carry; made (mode 0600, 32 random bytes) when it does not exist, else it must be a file of your own that others cannot read; outside --dir")
	fs.DurationVar(&l.idle, "session-idle", 30*time.Minute, "how long an HTTP session may start no request before it ends, its place settled as at a hang-up")
	fs.IntVar(&l.maxSessions, "max-sessions", 16, "the most HTTP sessions held at once; more are refused with 503")
	fs.BoolVar(&l.noStdio, "no-stdio", false, "with --listen, do not serve standard input and output (a terminal or /dev/null as input is never served)")
	fs.BoolVar(&l.exitWithStdio, "exit-with-stdio", true, "with --listen and a served standard input, end everything when that client hangs up; false keeps the listener until SIGINT or SIGTERM")
}

// check refuses what no run could use. dir is --dir, absolute.
func (l *listenFlags) check(dir string) error {
	if l.addr == "" {
		if l.tokenFile != "" {
			return errors.New("--token-file goes with --listen")
		}
		return nil
	}
	if l.idle <= 0 {
		return errors.New("--session-idle must be positive")
	}
	if l.maxSessions <= 0 {
		return errors.New("--max-sessions must be positive")
	}
	a, err := parseListen(l.addr)
	if err != nil {
		return err
	}
	if a.unix {
		if in, err := within(a.path, dir); err != nil || in {
			if err == nil {
				err = errors.New("it is inside --dir, where the tools could reach it")
			}
			return fmt.Errorf("--listen %s: %w", l.addr, err)
		}
	} else if l.tokenFile == "" {
		return errors.New("--listen over TCP needs --token-file")
	}
	if l.tokenFile != "" {
		if in, err := within(l.tokenFile, dir); err != nil || in {
			if err == nil {
				err = errors.New("it is inside --dir, where the tools could read it")
			}
			return fmt.Errorf("--token-file %s: %w", l.tokenFile, err)
		}
	}
	return nil
}

// listenAddr is --listen, parsed.
type listenAddr struct {
	unix bool
	path string // the socket's path
	host string // for TCP, the name written
	port string
}

// parseListen reads --listen: this machine only.
func parseListen(s string) (listenAddr, error) {
	if p, ok := strings.CutPrefix(s, "unix:"); ok {
		switch {
		case p == "" || strings.HasPrefix(p, "@") || strings.ContainsRune(p, 0):
			return listenAddr{}, fmt.Errorf("--listen %q: an abstract socket name is refused: give a path", s)
		case !filepath.IsAbs(p):
			return listenAddr{}, fmt.Errorf("--listen %q: the socket path must be absolute", s)
		case len(p) > socketPathMax:
			return listenAddr{}, fmt.Errorf("--listen %q: the socket path is over %d bytes", s, socketPathMax)
		}
		return listenAddr{unix: true, path: filepath.Clean(p)}, nil
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return listenAddr{}, fmt.Errorf("--listen %q: %w", s, err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return listenAddr{}, fmt.Errorf("--listen %q: %q is not a port", s, port)
	}
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		return listenAddr{}, fmt.Errorf("--listen %q: it listens on this machine only (127.0.0.1, [::1] or localhost)", s)
	}
	return listenAddr{host: host, port: port}, nil
}

// listener is the box server's HTTP side.
type listener struct {
	ln       net.Listener
	srv      *http.Server
	h        *connHandler
	info     box.ConnectInfo
	sockPath string
	served   chan struct{}
}

// startListener binds lf's address and serves bs's sessions over it. The address
// and the token file are written to stderr, and told to the server for derive.
func startListener(bs *BoxServer, lf listenFlags, dir string, stderr io.Writer) (*listener, error) {
	if err := lf.check(dir); err != nil {
		return nil, err
	}
	a, err := parseListen(lf.addr)
	if err != nil {
		return nil, err
	}
	var token string
	if lf.tokenFile != "" {
		var created bool
		if token, created, err = ensureToken(lf.tokenFile); err != nil {
			return nil, fmt.Errorf("--token-file %s: %w", lf.tokenFile, err)
		}
		if created {
			fmt.Fprintf(stderr, "box: made the token file %s\n", lf.tokenFile)
		}
	}
	l := &listener{served: make(chan struct{})}
	if a.unix {
		if l.ln, err = listenUnix(a.path); err != nil {
			return nil, fmt.Errorf("--listen %s: %w", lf.addr, err)
		}
		l.sockPath = a.path
		l.info.Socket = a.path
	} else {
		host := a.host
		if host == "localhost" {
			host = "127.0.0.1"
		}
		if l.ln, err = net.Listen("tcp", net.JoinHostPort(host, a.port)); err != nil {
			return nil, fmt.Errorf("--listen %s: %w", lf.addr, err)
		}
		l.info.URL = "http://" + l.ln.Addr().String() + "/"
	}
	if lf.tokenFile != "" {
		l.info.TokenFile = lf.tokenFile
	}
	l.h = newConnHandler(bs.Server, token, a.unix, lf.idle, lf.maxSessions)
	l.srv = &http.Server{Handler: l.h, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		defer close(l.served)
		_ = l.srv.Serve(l.ln)
	}()
	where := l.info.URL
	if a.unix {
		where = "unix:" + l.info.Socket
	}
	fmt.Fprintf(stderr, "box: listening on %s\n", where)
	if l.info.TokenFile != "" {
		fmt.Fprintf(stderr, "box: token file %s\n", l.info.TokenFile)
	}
	info := l.info
	bs.Server.SetConnect(&info)
	return l, nil
}

// Info is where the listener listens.
func (l *listener) Info() box.ConnectInfo { return l.info }

// Close stops listening and drops the connections. The sessions end with the
// box server's Close, which settles their places.
func (l *listener) Close() error {
	err := l.srv.Close()
	<-l.served
	if l.sockPath != "" {
		_ = os.Remove(l.sockPath)
	}
	if errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return err
}

// ensureToken reads the token file, or makes it (0600, 32 random bytes, base64url)
// when it does not exist.
func ensureToken(path string) (token string, created bool, err error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", false, err
		}
		tok := base64.RawURLEncoding.EncodeToString(raw[:])
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return "", false, err
		}
		_, werr := f.WriteString(tok + "\n")
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(path)
			return "", false, werr
		}
		created = true
	}
	f, err := openOwn(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return "", false, fmt.Errorf("it is readable or writable by group or others (mode %#o)", perm)
	}
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", false, err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", false, errors.New("it is empty")
	}
	if len(b) > 4096 {
		return "", false, errors.New("it is over 4096 bytes")
	}
	return tok, created, nil
}

// listenUnix listens on the socket at path, 0600, in a directory that is this
// user's own and that no one else may write. A stale socket (one that refuses
// connections) is replaced; anything else at the path is refused.
func listenUnix(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	di, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !di.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	if st, ok := di.Sys().(*syscall.Stat_t); !ok || int64(st.Uid) != int64(os.Geteuid()) {
		return nil, fmt.Errorf("the directory %s is not yours", dir)
	}
	if perm := di.Mode().Perm(); perm&0o022 != 0 {
		return nil, fmt.Errorf("the directory %s is writable by group or others (mode %#o)", dir, perm)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		c, derr := net.DialTimeout("unix", path, time.Second)
		if derr == nil {
			c.Close()
			return nil, fmt.Errorf("%s is in use", path)
		}
		if !errors.Is(derr, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("%s exists and could not be shown stale: %w", path, derr)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// connHandler serves the box server's sessions over streamable HTTP: one box
// session for each MCP session, ended with it.
type connHandler struct {
	srv   *box.Server
	token string
	unix  bool
	max   int
	next  *sdk.StreamableHTTPHandler
	probe *sdk.Server
	now   func() time.Time

	mu      sync.Mutex
	live    int
	fails   []time.Time // the wrong secrets of the last minute
	blocked time.Time   // wrong secrets are answered 429 until then
}

type connKey struct{}

func newConnHandler(srv *box.Server, token string, unix bool, idle time.Duration, max int) *connHandler {
	h := &connHandler{srv: srv, token: token, unix: unix, max: max, now: time.Now, probe: sdk.NewServer(&sdk.Implementation{Name: "box"}, nil)}
	h.next = sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		if c, ok := r.Context().Value(connKey{}).(*box.Conn); ok {
			return c.MCP()
		}
		// A request of a session that started already: the SDK serves it on the
		// server it started on, and reads only the protocol versions of this one.
		return h.probe
	}, &sdk.StreamableHTTPOptions{SessionTimeout: idle, MaxRequestBodyBytes: maxRequestBytes})
	return h
}

func (h *connHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.token != "" {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	if !h.unix && !loopbackHost(r.Host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	if r.Header.Get("Origin") != "" {
		http.Error(w, "cross-origin requests are refused", http.StatusForbidden)
		return
	}
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "none" && s != "same-origin" {
		http.Error(w, "cross-site requests are refused", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost || r.Header.Get(sessionHeader) != "" {
		r.Header.Del(redeemHeader)
		h.next.ServeHTTP(w, r)
		return
	}
	h.start(w, r)
}

// start is a POST that names no session: the one that may initialize one.
func (h *connHandler) start(w http.ResponseWriter, r *http.Request) {
	secret := r.Header.Get(redeemHeader)
	r.Header.Del(redeemHeader)
	if secret != "" && h.blockedNow() {
		w.Header().Set("Retry-After", "60")
		http.Error(w, tooManySecrets, http.StatusTooManyRequests)
		return
	}
	if !h.reserve() {
		http.Error(w, tooManySessions, http.StatusServiceUnavailable)
		return
	}
	conn, err := h.srv.NewConn()
	if err != nil {
		h.release()
		http.Error(w, closingServer, http.StatusServiceUnavailable)
		return
	}
	go func() {
		<-conn.Ended()
		h.release()
	}()
	if secret != "" {
		if err := conn.Redeem(r.Context(), secret); err != nil {
			conn.Release()
			if errors.Is(err, box.ErrSecret) {
				h.failed()
				http.Error(w, secretRefused, http.StatusForbidden)
				return
			}
			http.Error(w, redeemFailed, http.StatusBadGateway)
			return
		}
	}
	h.next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), connKey{}, conn)))
	_ = conn.Attach()
}

func (h *connHandler) reserve() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.live >= h.max {
		return false
	}
	h.live++
	return true
}

func (h *connHandler) release() {
	h.mu.Lock()
	h.live--
	h.mu.Unlock()
}

// failed counts a wrong secret: past failuresPerMinute in a minute, secrets are
// answered 429 for a minute.
func (h *connHandler) failed() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	keep := h.fails[:0]
	for _, t := range h.fails {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	h.fails = append(keep, now)
	if len(h.fails) >= failuresPerMinute {
		h.blocked = now.Add(time.Minute)
		h.fails = nil
	}
}

func (h *connHandler) blockedNow() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now().Before(h.blocked)
}

// loopbackHost says whether the Host header names this machine by a loopback
// name: localhost, or a loopback address.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// stdioServed says whether the box serves standard input too: not when --no-stdio,
// and not when the input is a terminal or /dev/null (a character device), which no
// MCP client writes to.
func (l listenFlags) stdioServed(in io.Reader) bool {
	if l.noStdio {
		return false
	}
	if f, ok := in.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			return false
		}
	}
	return true
}

// serveListening serves bs over the listener, and standard input and output when
// lf says so, until SIGINT or SIGTERM, ctx's end, or (with --exit-with-stdio) the
// stdio client's end. Everything ends as a stdio session's end does: each session's
// place is returned, or rests if it is a peer's.
func serveListening(ctx context.Context, bs *BoxServer, ln *listener, lf listenFlags, std Stdio, name string) int {
	stderr := std.Err
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	var stdioEnded <-chan struct{}
	if lf.stdioServed(std.In) {
		input := &endingReader{r: std.In, ended: make(chan struct{})}
		t := &sdk.IOTransport{Reader: io.NopCloser(input), Writer: nopCloser{std.Out}}
		ss, err := bs.Server.Connect(ctx, t)
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", name, errors.Join(err, ln.Close(), bs.Close()))
			return 1
		}
		ended := make(chan struct{})
		go func() {
			_ = ss.Wait()
			close(ended)
		}()
		merged := make(chan struct{})
		go func() {
			select {
			case <-input.ended:
			case <-ended:
			}
			close(merged)
		}()
		stdioEnded = merged
	}
	var exit <-chan struct{}
	if lf.exitWithStdio {
		exit = stdioEnded // nil without stdio: never
	}
	select {
	case <-sigCtx.Done():
	case <-exit:
	}
	err := errors.Join(ln.Close(), bs.CloseUnits(), bs.Close())
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}
