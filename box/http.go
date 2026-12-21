package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The words of the HTTP side's refusals: fixed, so that none says more than it must.
const (
	sessionHeader   = "Mcp-Session-Id"
	tooManySessions = "this server holds as many connections as it may"
	redeemFailed    = "the derived place could not be opened"
	closingServer   = "the server is closing"
	// sessionBearer is the 403 of a request whose bearer is not the one its session was
	// opened with.
	sessionBearer = "this session was opened with another credential"
	// tooManyWrong is the 429 of an unknown bearer when as many are waiting as may.
	tooManyWrong    = "too many requests with an unknown credential are waiting"
	maxRequestBytes = 16 << 20
	// maxInitializeBytes is the most of a body that is read to tell an initialize.
	maxInitializeBytes = 1 << 20
	// wrongSecretDelay is how long a request with an unknown bearer waits for its answer.
	wrongSecretDelay = time.Second
	// maxWrongPending is the most requests with an unknown bearer waiting at once.
	maxWrongPending = 8
)

// The principals a bearer names.
const (
	kindUnknown = iota
	kindParent  // the listener's token (or, with none set, no credential)
	kindChild   // a derived place's token
)

// HTTPOptions say how Server.HTTPHandler serves.
type HTTPOptions struct {
	// Token, when not empty, is the bearer token of a parent's session. A derived
	// place's token (whose hash derive was given) is the bearer of that place's session
	// instead; any other bearer is answered 401 after a fixed second, at most eight at
	// once, and 429 beyond that.
	Token string
	// Unix says the handler serves a unix socket: the Host header is not checked
	// (over TCP it must name a loopback host).
	Unix bool
	// Idle is how long a session may be idle before it ends; zero is 30 minutes. A
	// session is active, and its clock not running, while any holds: a request of it
	// is in flight (a POST, a DELETE, or its open GET event stream), a task it
	// started still runs, or a process it started is alive. The clock starts when
	// none holds and starts again at any new activity. A session opened for a
	// derived place (a peer's) ends as any end of it does, its place at rest; a
	// persistent place is left (no return, no abandon) for the next make to find;
	// a throwaway place ends as a hang-up of a stdio client ends it.
	Idle time.Duration
	// Max is the most sessions held at once; zero is 16.
	Max int
}

// HTTPHandler serves the server's sessions over MCP's streamable HTTP transport:
// each client that initializes is a session of its own, with a place of its own,
// ended as a Connect's is when its client deletes it, goes idle for Options.Idle
// (see there for what is activity, and what becomes of a place) or the server closes.
// The bearer names the session's principal and the session is bound to the bearer
// that opened it: the listener's token opens a parent's session, and the token of a
// derived place (offered or resting) opens that place, at once; a later request of
// a session with another bearer is 403. A request with an unknown bearer, of any
// method, waits a fixed second for its 401 (at most eight at once; then 429), and so
// does a token that opens nothing now (403). A
// request with an Origin or a cross-site Sec-Fetch-Site is refused, and over TCP
// the Host must be a loopback name.
func (s *Server) HTTPHandler(o HTTPOptions) http.Handler {
	return newConnHandler(s, o)
}

// connHandler is HTTPHandler: one box session for each MCP session.
type connHandler struct {
	srv   *Server
	token string
	unix  bool
	max   int
	next  *sdk.StreamableHTTPHandler
	probe *sdk.Server
	// sleep waits d or until ctx ends; a test replaces it.
	sleep func(ctx context.Context, d time.Duration)
	// wrongDelay is how long an unknown bearer waits; a test shortens it.
	wrongDelay time.Duration
	// now and tick are the clock of the idle bound; a test replaces them. tick
	// gives a channel that fires about each d, and the func that stops it.
	now  func() time.Time
	tick func(d time.Duration) (<-chan time.Time, func())
	idle time.Duration

	mu      sync.Mutex
	live    int
	acts    map[string]*activity // the sessions the handler holds, by MCP session id
	looping bool                 // the idle loop runs
	waiting int                  // requests with an unknown bearer waiting for their answer
}

type connKey struct{}

func newConnHandler(srv *Server, o HTTPOptions) *connHandler {
	if o.Idle <= 0 {
		o.Idle = 30 * time.Minute
	}
	if o.Max <= 0 {
		o.Max = 16
	}
	h := &connHandler{srv: srv, token: o.Token, unix: o.Unix, max: o.Max, sleep: sleepCtx, wrongDelay: wrongSecretDelay,
		now: time.Now, tick: realTick, idle: o.Idle, acts: map[string]*activity{},
		probe: sdk.NewServer(&sdk.Implementation{Name: "box"}, nil)}
	h.next = sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		if c, ok := r.Context().Value(connKey{}).(*Conn); ok {
			return c.MCP()
		}
		// A request of a session that started already: the SDK serves it on the
		// server it started on, and reads only the protocol versions of this one.
		return h.probe
	}, &sdk.StreamableHTTPOptions{MaxRequestBodyBytes: maxRequestBytes})
	return h
}

// classify says whom a bearer names: the listener's token (a parent), the token of a
// derived place the server holds (a child; its hash is the second result), or no one.
// With no listener token set no credential is needed, so a bearer that is not a
// child's is a parent's. The hash of a child is one map read.
func (h *connHandler) classify(got string, ok bool) (kind int, sum [sha256.Size]byte) {
	sum = sha256.Sum256([]byte(got))
	if h.token != "" && ok && subtle.ConstantTimeCompare([]byte(got), []byte(h.token)) == 1 {
		return kindParent, sum
	}
	if ok && got != "" && h.srv.knowsToken(sum) {
		return kindChild, sum
	}
	// With no listener token every bearer that is not a child's is a parent's. That is
	// acceptable only because --listen requires a token file over TCP and serves no token only
	// on a unix socket, which listenUnix makes mode 0600 in a directory that is the
	// person's own and that others cannot write (command/listen.go: checkOwnDir); the
	// socket's mode is then the guard.
	if h.token == "" {
		return kindParent, sum
	}
	return kindUnknown, sum
}

// delayed answers a request that holds no valid credential: after the fixed second,
// with code and body, and at most maxWrongPending at once (429 at once beyond that).
func (h *connHandler) delayed(w http.ResponseWriter, r *http.Request, code int, body, reason string) {
	h.mu.Lock()
	if h.waiting >= maxWrongPending {
		h.mu.Unlock()
		http.Error(w, tooManyWrong, http.StatusTooManyRequests)
		return
	}
	h.waiting++
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.waiting--
		h.mu.Unlock()
	}()
	h.sleep(r.Context(), h.wrongDelay)
	if code == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	if reason != "" {
		w.Header().Set(ReasonHeader, reason)
	}
	if body == "" {
		w.WriteHeader(code)
		return
	}
	http.Error(w, body, code)
}

func (h *connHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// What a browser sends is refused first and at once, whatever the bearer: a page that
	// cannot present one must not take a delayed slot from a client that can.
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
	got, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	kind, sum := h.classify(got, hasBearer)
	var a *activity
	if id := r.Header.Get(sessionHeader); id != "" {
		a = h.lookup(id)
	}
	bound := a != nil && a.boundTo(kind, sum)
	if !bound && kind == kindUnknown {
		h.delayed(w, r, http.StatusUnauthorized, "", "")
		return
	}
	if a != nil && !bound {
		w.Header().Set(ReasonHeader, ReasonWrongBearer)
		http.Error(w, sessionBearer, http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost || r.Header.Get(sessionHeader) != "" {
		if a != nil {
			if !a.begin() {
				http.Error(w, "session ended", http.StatusNotFound)
				return
			}
			defer a.end()
		}
		h.next.ServeHTTP(w, r)
		return
	}
	h.start(w, r, kind, sum)
}

// start is a POST that names no session: the one that may initialize one, for the
// principal the bearer names (kind, and for a child the hash of its token).
func (h *connHandler) start(w http.ResponseWriter, r *http.Request, kind int, sum [sha256.Size]byte) {
	// Only an initialize opens a session. A client may first probe with another
	// request (server/discover) that names no session, or send garbage: it must not
	// spend a token or hold a place, so it is served by the probe server alone.
	// The first MiB is read to tell; the SDK gets all of it.
	head, err := io.ReadAll(io.LimitReader(r.Body, maxInitializeBytes+1))
	if err != nil {
		http.Error(w, "unreadable request", http.StatusBadRequest)
		return
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
	if len(head) > maxInitializeBytes || !isInitialize(head) {
		h.next.ServeHTTP(w, r)
		return
	}
	if !h.reserve() {
		http.Error(w, tooManySessions, http.StatusServiceUnavailable)
		return
	}
	conn, err := h.srv.newConn()
	if err != nil {
		h.release()
		http.Error(w, closingServer, http.StatusServiceUnavailable)
		return
	}
	a := &activity{h: h, conn: conn, inflight: 1, kind: kind}
	if kind == kindChild {
		a.sum = sum
	}
	go func() {
		<-conn.Ended()
		h.forget(a)
		h.release()
	}()
	if kind == kindChild {
		if err := conn.redeem(r.Context(), sum); err != nil {
			conn.Release()
			if errors.Is(err, ErrSecret) {
				h.delayed(w, r, http.StatusForbidden, secretOpens, reasonOf(err))
				return
			}
			http.Error(w, redeemFailed, http.StatusBadGateway)
			return
		}
	}
	// The session's id is taken from the response that gives it, before the client
	// can use it, so no request of it is missed.
	h.next.ServeHTTP(&idWriter{ResponseWriter: w, reg: func(id string) { h.register(id, a) }},
		r.WithContext(context.WithValue(r.Context(), connKey{}, conn)))
	_ = conn.Attach()
	a.end()
}

// activity is what the handler knows of one session's use: the requests of it in
// flight, and since when it has had none and no work running.
type activity struct {
	h    *connHandler
	conn *Conn
	// kind is the principal that opened the session, and sum, for a child, the hash
	// of the token it was opened with: every request must carry that bearer.
	kind int
	sum  [sha256.Size]byte

	mu        sync.Mutex
	id        string
	inflight  int       // requests of the session being served, GET streams included
	reaping   bool      // the idle decision was made: no request is begun any more
	idleSince time.Time // zero while the session is active, or has not been seen idle
}

// boundTo says whether a bearer (kind and hash as classify gave them) is the one the
// session was opened with. A child's session needs the hash itself, not the registry.
func (a *activity) boundTo(kind int, sum [sha256.Size]byte) bool {
	if a.kind == kindChild {
		return subtle.ConstantTimeCompare(a.sum[:], sum[:]) == 1
	}
	return kind == kindParent
}

// begin counts a request of the session, unless the session is being reaped: then
// it says false and the request must be answered 404 and served nothing.
func (a *activity) begin() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.reaping {
		return false
	}
	a.inflight++
	a.idleSince = time.Time{}
	return true
}

func (a *activity) end() {
	a.mu.Lock()
	a.inflight--
	if a.inflight == 0 {
		a.idleSince = a.h.now()
	}
	a.mu.Unlock()
}

// expired says whether the session has been idle for the bound at now, and keeps
// its clock: running while nothing holds it active. When it says true it has
// marked the session reaping in the same step, under the lock begin takes, so no
// request is let in between the decision and the close.
func (a *activity) expired(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.reaping {
		return false
	}
	if a.inflight > 0 || a.conn.Active() > 0 {
		a.idleSince = time.Time{}
		return false
	}
	if a.idleSince.IsZero() {
		a.idleSince = now
		return false
	}
	if now.Sub(a.idleSince) < a.h.idle {
		return false
	}
	a.reaping = true
	return true
}

func (h *connHandler) lookup(id string) *activity {
	if id == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acts[id]
}

// register holds a under id, and starts the idle loop if it does not run.
func (h *connHandler) register(id string, a *activity) {
	a.mu.Lock()
	a.id = id
	a.mu.Unlock()
	h.mu.Lock()
	h.acts[id] = a
	start := !h.looping
	h.looping = true
	h.mu.Unlock()
	if start {
		go h.loop()
	}
}

func (h *connHandler) forget(a *activity) {
	a.mu.Lock()
	id := a.id
	a.mu.Unlock()
	h.mu.Lock()
	if id != "" && h.acts[id] == a {
		delete(h.acts, id)
	}
	h.mu.Unlock()
}

// loop reaps idle sessions each tick, until the handler holds none.
func (h *connHandler) loop() {
	ch, stop := h.tick(min(max(h.idle/4, 10*time.Millisecond), time.Minute))
	defer stop()
	for range ch {
		h.sweep()
		h.mu.Lock()
		if len(h.acts) == 0 {
			h.looping = false
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
	}
}

// sweep reaps each session that has been idle for the bound. It does not wait for
// their ends.
func (h *connHandler) sweep() {
	now := h.now()
	h.mu.Lock()
	list := make([]*activity, 0, len(h.acts))
	for _, a := range h.acts {
		list = append(list, a)
	}
	h.mu.Unlock()
	for _, a := range list {
		if a.expired(now) {
			a.conn.Reap()
		}
	}
}

func realTick(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// idWriter tells the handler the session id a response gives, once, before the
// response reaches the client.
type idWriter struct {
	http.ResponseWriter
	once sync.Once
	reg  func(id string)
}

func (w *idWriter) note() {
	w.once.Do(func() {
		if id := w.Header().Get(sessionHeader); id != "" {
			w.reg(id)
		}
	})
}

func (w *idWriter) WriteHeader(code int) { w.note(); w.ResponseWriter.WriteHeader(code) }

func (w *idWriter) Write(b []byte) (int, error) { w.note(); return w.ResponseWriter.Write(b) }

func (w *idWriter) Flush() {
	w.note()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *idWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// isInitialize says whether a request body is one JSON-RPC request whose method is
// initialize (not a batch, not a notification without an id).
func isInitialize(body []byte) bool {
	var m struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &m) != nil {
		return false
	}
	return m.Method == "initialize" && len(m.ID) > 0 && string(m.ID) != "null"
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

// sleepCtx waits d, or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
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
