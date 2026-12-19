package box

import (
	"bytes"
	"context"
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
	// RedeemHeader carries a redeem secret on the request that initializes an MCP
	// session: the session is then opened as that derived place.
	RedeemHeader = "X-Workspace-Redeem"

	sessionHeader   = "Mcp-Session-Id"
	tooManySessions = "this server holds as many connections as it may"
	tooManySecrets  = "too many wrong secrets: try again later"
	redeemFailed    = "the derived place could not be opened"
	closingServer   = "the server is closing"
	maxRequestBytes = 16 << 20
	// maxInitializeBytes is the most of a body that is read to tell an initialize.
	maxInitializeBytes = 1 << 20
	failuresPerMinute  = 16
)

// HTTPOptions say how Server.HTTPHandler serves.
type HTTPOptions struct {
	// Token, when not empty, is the bearer token every request must carry.
	Token string
	// Unix says the handler serves a unix socket: the Host header is not checked
	// (over TCP it must name a loopback host).
	Unix bool
	// Idle is how long a session may start no request before it ends; zero is 30 minutes.
	Idle time.Duration
	// Max is the most sessions held at once; zero is 16.
	Max int
}

// HTTPHandler serves the server's sessions over MCP's streamable HTTP transport:
// each client that initializes is a session of its own, with a place of its own,
// ended as a Connect's is when its client deletes it, goes idle for Options.Idle
// or the server closes. A request carrying RedeemHeader at initialize opens the
// derived place its secret names, at once, and a wrong, spent or expired secret
// is answered 403; sixteen of them in a minute are answered 429 for a minute. A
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
	now   func() time.Time

	mu      sync.Mutex
	live    int
	fails   []time.Time // the wrong secrets of the last minute
	blocked time.Time   // secrets are answered 429 until then
}

type connKey struct{}

func newConnHandler(srv *Server, o HTTPOptions) *connHandler {
	if o.Idle <= 0 {
		o.Idle = 30 * time.Minute
	}
	if o.Max <= 0 {
		o.Max = 16
	}
	h := &connHandler{srv: srv, token: o.Token, unix: o.Unix, max: o.Max, now: time.Now,
		probe: sdk.NewServer(&sdk.Implementation{Name: "box"}, nil)}
	h.next = sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		if c, ok := r.Context().Value(connKey{}).(*Conn); ok {
			return c.MCP()
		}
		// A request of a session that started already: the SDK serves it on the
		// server it started on, and reads only the protocol versions of this one.
		return h.probe
	}, &sdk.StreamableHTTPOptions{SessionTimeout: o.Idle, MaxRequestBodyBytes: maxRequestBytes})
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
		r.Header.Del(RedeemHeader)
		h.next.ServeHTTP(w, r)
		return
	}
	h.start(w, r)
}

// start is a POST that names no session: the one that may initialize one.
func (h *connHandler) start(w http.ResponseWriter, r *http.Request) {
	secret := r.Header.Get(RedeemHeader)
	r.Header.Del(RedeemHeader)
	// Only an initialize opens a session. A client may first probe with another
	// request (server/discover) that names no session, or send garbage: it must not
	// spend the secret or hold a place, so it is served by the probe server alone,
	// with no redeem header. The first MiB is read to tell; the SDK gets all of it.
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
			if errors.Is(err, ErrSecret) {
				h.failed()
				http.Error(w, secretOpens, http.StatusForbidden)
				return
			}
			http.Error(w, redeemFailed, http.StatusBadGateway)
			return
		}
	}
	h.next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), connKey{}, conn)))
	_ = conn.Attach()
}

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

// failed counts a wrong secret: at failuresPerMinute in a minute, secrets are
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
