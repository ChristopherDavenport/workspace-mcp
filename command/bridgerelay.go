package command

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The relay of bridge. It passes messages, and is neither a client nor a server:
// what it does not know reaches the other side as it came. The SDK's HTTP
// connection sends each message and reads its answer. Two things of that
// connection wait for the SDK's own client, which alone can tell it that
// initialize is done, so they are done here: the protocol version header
// (bridgeHTTP) and the standing GET stream (listen).

const (
	sessionHeader = "Mcp-Session-Id"
	versionHeader = "Mcp-Protocol-Version"
	// statelessVersion is the first protocol without sessions, whose requests
	// name their method in a header.
	statelessVersion = "2026-07-28"
	// bridgeLinger is how long an answered call's stream has to end by itself,
	// so that its connection is used again.
	bridgeLinger = 5 * time.Second
	// rejectedCode is the SDK's own error for a message its transport could not
	// deliver, which is not the server's.
	rejectedCode = -32005
)

// bridgeRetry is the wait before the standing stream is opened again, which
// doubles up to bridgeRetryMax; bridgeNoteWait bounds the sending of a
// notification or an answer, which the server only has to accept.
// bridgeStreamWait is how long the note that the session is initialized waits
// for the standing stream, and bridgeRefusedWait how long a relay refused
// before its client was told stays to tell it. A test shortens them.
var (
	bridgeRetry, bridgeNoteWait         = time.Second, 30 * time.Second
	bridgeStreamWait, bridgeRefusedWait = 2 * time.Second, 2 * time.Second
)

const bridgeRetryMax = 30 * time.Second

type bridge struct {
	url          *url.URL
	name         string
	unauthorized string // what is said once the server answered 401
	retry        time.Duration
	noteWait     time.Duration // bounds the sending of a notification or an answer
	streamWait   time.Duration // bounds the wait for the standing stream
	refusedWait  time.Duration // how long a refused relay stays to say so
	maxEvent     int           // the most bytes of one event of the standing stream
	secrets      interface {
		Redact([]byte) ([]byte, map[string]int)
		String(string) string
	}

	web    *bridgeHTTP
	client *http.Client
	conn   sdk.Connection
	fatal  chan error    // the first reason to end
	passed chan struct{} // closed once the client's initialized note is passed on; nil before it comes

	errw io.Writer

	mu      sync.Mutex // guards what follows, and the writing of out
	out     io.Writer
	closed  bool // nothing more is written
	pending map[jsonrpc.ID]*pendingCall
	// ready is that the server has answered initialize, or a discover the
	// client goes on from; told is that an initialize was answered with a failure.
	ready, told bool
}

// pendingCall is a request of the client the server has not answered, and what
// is known of how far it got, for what is said if it fails.
type pendingCall struct {
	method  string
	version string // the protocol version the request itself names
	cancel  context.CancelFunc

	mu       sync.Mutex
	handed   bool // given to the network to send
	wrote    bool // its headers were written, so the server may have it
	status   int  // the status the server answered it with; 0 is none
	returned bool // the sending has ended, so what is not sent never is
	dropped  bool // answered as never sent, so it is not to be sent
}

// callKey is the context key of the pendingCall a POST sends.
type callKey struct{}

// hand gives the call to the network, unless it was answered as not sent. It is
// given again where a redirect is followed, and what the POST before it was
// answered says nothing of this one.
func (c *pendingCall) hand() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handed, c.status = !c.dropped, 0
	return c.handed
}

func (c *pendingCall) note(set func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	set()
}

// fate is what a failed tools/call is told of whether it ran. Only a call that
// the server refused, or that never left, may be taken as not run.
func (c *pendingCall) fate() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.status >= 400 && c.status < 500, c.status == http.StatusTemporaryRedirect, c.status == http.StatusPermanentRedirect:
		return "the server refused the call, which did not run"
	case !c.wrote && (c.returned || !c.handed):
		c.dropped = true
		return "the call was not sent to the server"
	}
	return "the call may or may not have run, and was not sent again"
}

// log writes one line to standard error. What is logged has gone through say
// where it came from elsewhere.
func (b *bridge) log(format string, a ...any) {
	fmt.Fprintf(b.errw, "%s: %s\n", b.name, fmt.Sprintf(format, a...))
}

// The SDK's errors name the session's ID, which whoever holds it may be able
// to use.
var (
	sessionInText    = regexp.MustCompile(` ?\(session ID: [^)]*\)`)
	mismatchedInText = regexp.MustCompile(`session IDs "[^"]*" and "[^"]*"`)
)

// say is err as this side may be told it: no token, no session ID, and of a URL
// the origin.
func (b *bridge) say(err error) string {
	if b.web != nil && b.web.refused() {
		return b.unauthorized
	}
	text := sessionInText.ReplaceAllString(err.Error(), "")
	text = mismatchedInText.ReplaceAllString(text, "session IDs")
	return b.secrets.String(originsOnly(text))
}

// end gives the relay its reason to end; the first one stands.
func (b *bridge) end(err error) {
	select {
	case b.fatal <- err:
	default:
	}
}

// run relays between in, b.out and the server until in ends or ctx does.
func (b *bridge) run(ctx context.Context, in io.Reader, token string) error {
	b.fatal = make(chan error, 1)
	b.pending = map[jsonrpc.ID]*pendingCall{}
	b.web = &bridgeHTTP{url: b.url, token: token, unauthorized: func() { b.end(errors.New(b.unauthorized)) }}
	b.client = &http.Client{Transport: b.web}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	conn, err := (&sdk.StreamableClientTransport{Endpoint: b.url.String(), HTTPClient: b.client}).Connect(ctx)
	if err != nil {
		return err
	}
	b.conn = conn
	defer conn.Close() // ends the HTTP session
	defer b.close()
	stdin, err := (&sdk.IOTransport{Reader: io.NopCloser(in), Writer: nopCloser{io.Discard}}).Connect(ctx)
	if err != nil {
		return err
	}
	fromClient, clientEnd := make(chan jsonrpc.Message), make(chan error, 1)
	go func() {
		for {
			msg, err := stdin.Read(ctx)
			if err != nil {
				clientEnd <- err
				return
			}
			select {
			case fromClient <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		for {
			msg, err := conn.Read(ctx)
			if err != nil {
				if ctx.Err() == nil {
					b.end(err)
				}
				return
			}
			b.emit(msg)
		}
	}()
	for {
		select {
		case msg := <-fromClient:
			b.send(ctx, msg)
		case err := <-clientEnd:
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("reading standard input: %w", err)
		case err := <-b.fatal:
			b.failAll(err)
			if b.web.refused() && b.unheard() {
				b.refuse(ctx, fromClient, clientEnd)
			}
			return err
		case <-ctx.Done():
			return nil
		}
	}
}

// unheard is whether a client that is connecting has yet to be given the reason
// where it looks for it, as the answer to initialize.
func (b *bridge) unheard() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.ready && !b.told
}

// refuse answers a client whose connection the server refused before it was
// told: one that probed with server/discover goes on to initialize, which is
// where it reads why. Nothing more goes to the server.
func (b *bridge) refuse(ctx context.Context, fromClient <-chan jsonrpc.Message, clientEnd <-chan error) {
	wait := time.After(b.refusedWait)
	for b.unheard() {
		select {
		case msg := <-fromClient:
			req, ok := msg.(*jsonrpc.Request)
			if !ok || !req.IsCall() {
				continue
			}
			call := &pendingCall{method: req.Method, cancel: func() {}}
			b.mu.Lock()
			b.pending[req.ID] = call
			b.mu.Unlock()
			b.fail(req.ID, call, errors.New(b.unauthorized))
		case <-wait:
			return
		case <-clientEnd:
			return
		case <-ctx.Done():
			return
		}
	}
}

// send passes a message of the client to the server. A call is sent beside the
// others, since its answer may be as long in coming as the POST's own, and what
// else the client says meanwhile, a cancel or an answer to the server's
// question, must not wait for it. The rest is sent in the order it came.
func (b *bridge) send(ctx context.Context, msg jsonrpc.Message) {
	req, isRequest := msg.(*jsonrpc.Request)
	if isRequest && req.IsCall() {
		call := &pendingCall{method: req.Method, version: namedVersion(req.Params)}
		callCtx, cancel := context.WithCancel(context.WithValue(ctx, callKey{}, call))
		call.cancel = cancel
		b.mu.Lock()
		b.pending[req.ID] = call
		b.mu.Unlock()
		go func() {
			if err := b.conn.Write(callCtx, msg); err != nil {
				call.note(func() { call.returned = true })
				b.fail(req.ID, call, err)
			}
		}()
		return
	}
	// The standing stream is opened before the server is told that the session is
	// initialized, as the SDK's own client does: what a server says at that note
	// it says on the stream, and drops when there is none.
	if isRequest && req.Method == "notifications/initialized" && b.passed == nil {
		b.passed = make(chan struct{})
		defer close(b.passed)
		b.openStream(ctx)
	}
	noteCtx, done := context.WithTimeout(ctx, b.noteWait)
	defer done()
	// A refusal is said once, as the reason the relay ends.
	if err := b.conn.Write(noteCtx, msg); err != nil && !b.web.refused() {
		b.log("%s", b.say(err))
	}
	if isRequest && req.Method == "notifications/cancelled" {
		b.cancelled(req.Params)
	}
}

// openStream starts the reading of the standing stream and waits, for a while,
// until the server has answered the request for it.
func (b *bridge) openStream(ctx context.Context) {
	opened := make(chan struct{})
	go b.listen(ctx, sync.OnceFunc(func() { close(opened) }), b.passed)
	select {
	case <-opened:
	case <-time.After(b.streamWait):
	case <-ctx.Done():
	}
}

// cancelled ends the POST of the call a cancel names, which a server without
// sessions learns of in no other way.
func (b *bridge) cancelled(params json.RawMessage) {
	var p struct {
		RequestID any `json:"requestId"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	id, err := jsonrpc.MakeID(p.RequestID)
	if err != nil {
		return
	}
	b.mu.Lock()
	call := b.pending[id]
	delete(b.pending, id)
	b.mu.Unlock()
	if call != nil {
		call.cancel()
	}
}

// namedVersion is the protocol version a request's own _meta names.
func namedVersion(params json.RawMessage) string {
	var p struct {
		Meta map[string]any `json:"_meta"`
	}
	_ = json.Unmarshal(params, &p)
	v, _ := p.Meta[sdk.MetaKeyProtocolVersion].(string)
	return v
}

// emit passes a message of the server to the client.
func (b *bridge) emit(msg jsonrpc.Message) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if res, ok := msg.(*jsonrpc.Response); ok {
		if call := b.pending[res.ID]; call != nil {
			delete(b.pending, res.ID)
			// An error that is not a message of the server's is the SDK's own,
			// for a stream that ended before its answer came.
			var said *jsonrpc.Error
			if res.Error != nil && !errors.As(res.Error, &said) {
				msg = &jsonrpc.Response{ID: res.ID, Error: b.failure(call, res.Error)}
			}
			b.answered(call, res)
		}
	}
	b.writeLocked(msg)
}

// answered takes from the answer to call the version the later requests name in
// their header. It is taken before the client has the answer.
func (b *bridge) answered(call *pendingCall, res *jsonrpc.Response) {
	time.AfterFunc(bridgeLinger, call.cancel)
	if res.Error != nil {
		return
	}
	switch call.method {
	case "initialize":
		var r struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(res.Result, &r)
		b.web.speaks(r.ProtocolVersion)
		b.ready = true
	case "server/discover":
		// A server that answers it may speak only older versions, and is then
		// initialized, which must not name this one.
		var r struct {
			SupportedVersions []string `json:"supportedVersions"`
		}
		_ = json.Unmarshal(res.Result, &r)
		if slices.Contains(r.SupportedVersions, call.version) {
			b.web.speaks(call.version)
			b.ready = true
		}
	}
}

// writeLocked writes msg to the client, the token replaced in it. b.mu is held.
func (b *bridge) writeLocked(msg jsonrpc.Message) {
	if b.closed {
		return
	}
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		b.log("%s", b.say(err))
		return
	}
	data, _ = b.secrets.Redact(data)
	if _, err := b.out.Write(append(data, '\n')); err != nil {
		b.end(fmt.Errorf("writing standard output: %w", err))
	}
}

// fail answers a call that could not be sent, or whose answer could not be read:
// with the server's own error when it gave one.
func (b *bridge) fail(id jsonrpc.ID, call *pendingCall, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending[id] != call { // answered, or cancelled
		return
	}
	delete(b.pending, id)
	call.cancel()
	b.told = b.told || call.method == "initialize"
	var said *jsonrpc.Error
	if b.web.refused() || !errors.As(err, &said) || said.Code == rejectedCode {
		said = b.failure(call, err)
	}
	b.writeLocked(&jsonrpc.Response{ID: id, Error: said})
}

// failure is the relay's own error for call. A call of a tool is told whether it
// may have run.
func (b *bridge) failure(call *pendingCall, err error) *jsonrpc.Error {
	text := b.say(err)
	if call.method == "tools/call" {
		text = call.fate() + ": " + text
	}
	return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: b.name + ": " + text}
}

// failAll answers every call still waiting with why the relay ends.
func (b *bridge) failAll(err error) {
	b.mu.Lock()
	calls := maps.Clone(b.pending)
	b.mu.Unlock()
	for id, call := range calls {
		b.fail(id, call, err)
	}
}

// close stops the writing of out, once what is being written is.
func (b *bridge) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
}

// listen reads the server's standing stream, on which it says what no call asked
// for, and opens it again when it ends, as a proxy ends an idle one. A server
// that offers none is left alone. The stream and the session's other requests
// are told apart by nothing else, so a server that has forgotten the session
// ends the relay. opened is called once the server has answered the first
// request, and passed is closed once the server has the client's initialized
// note.
func (b *bridge) listen(ctx context.Context, opened func(), passed <-chan struct{}) {
	defer opened()
	last, wait := "", b.retry
	for {
		early := true
		select {
		case <-passed:
			early = false
		default:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url.String(), nil)
		if err != nil {
			return
		}
		req.Header.Set("Accept", "text/event-stream")
		if last != "" {
			req.Header.Set("Last-Event-ID", last)
		}
		resp, err := b.client.Do(req)
		opened()
		if err == nil {
			kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
			switch code := resp.StatusCode; {
			case code == http.StatusNotFound && b.web.sessionID() != "":
				resp.Body.Close()
				b.end(fmt.Errorf("the server at %s no longer has the session", shownOrigin(b.url)))
				return
			case code == http.StatusUnauthorized: // which has ended the relay
				resp.Body.Close()
				return
			case code >= 500 || code == http.StatusTooManyRequests ||
				// A server answers 409 while it still counts a cut stream as open.
				code == http.StatusRequestTimeout || code == http.StatusConflict || code == http.StatusTooEarly:
				resp.Body.Close()
			case code == http.StatusOK && kind == "text/event-stream":
				open := time.Now()
				came, retry := b.events(resp.Body, &last)
				resp.Body.Close()
				if came || time.Since(open) > wait {
					wait = b.retry
				}
				if retry > 0 {
					wait = retry
				}
			case early && code != http.StatusMethodNotAllowed:
				// A server may want the initialized note first.
				resp.Body.Close()
				select {
				case <-passed:
					continue
				case <-ctx.Done():
					return
				}
			default:
				resp.Body.Close()
				// 405 is how a server says that it has no such stream.
				if code != http.StatusMethodNotAllowed {
					b.log("the server at %s answered the request for the standing stream with %d %s, so it is not asked again: what the server says with no call open does not arrive", shownOrigin(b.url), code, http.StatusText(code))
				}
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, bridgeRetryMax)
	}
}

// events passes on the messages of a stream of server-sent events until it ends.
// It reports whether any came, and the wait the server asked for before the
// stream is opened again. An event's id is kept in last once the event is whole,
// also when it is too long to pass on, so that it is not asked for again.
func (b *bridge) events(body io.Reader, last *string) (came bool, retry time.Duration) {
	lines := bufio.NewReader(body)
	var data []byte
	var id *string
	event, over := "", false
	for {
		line, long, err := eventLine(lines, b.maxEvent)
		if err != nil {
			return came, retry
		}
		if long {
			over, data = true, nil
			continue
		}
		if line == "" {
			switch {
			case over:
				b.log("an event of the server is over %d bytes and is skipped", b.maxEvent)
			case len(data) > 0 && (event == "" || event == "message"):
				if msg, err := jsonrpc.DecodeMessage(bytes.TrimSuffix(data, []byte("\n"))); err != nil {
					b.log("an event of the server is not a message: %s", b.say(err))
				} else {
					b.emit(msg)
					came = true
				}
			}
			if id != nil {
				*last = *id
			}
			data, id, event, over = nil, nil, "", false
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			switch {
			case over:
			case len(data)+len(value) >= b.maxEvent:
				over, data = true, nil
			default:
				data = append(append(data, value...), '\n')
			}
		case "id":
			id = &value
		case "event":
			event = value
		case "retry":
			if n, err := strconv.Atoi(value); err == nil && n > 0 {
				retry = time.Duration(n) * time.Millisecond
			}
		}
	}
}

// eventLine is the next line of r without its end. A line of more than limit bytes
// is read to its end and said to be long, with nothing of it. What has no end is
// not a line.
func eventLine(r *bufio.Reader, limit int) (line string, long bool, err error) {
	var read []byte
	for {
		part, err := r.ReadSlice('\n')
		if !long {
			if len(read)+len(part) > limit {
				long, read = true, nil
			} else {
				read = append(read, part...)
			}
		}
		switch {
		case err == nil:
			return strings.TrimSuffix(strings.TrimSuffix(string(read), "\n"), "\r"), long, nil
		case !errors.Is(err, bufio.ErrBufferFull):
			return "", false, err
		}
	}
}

// bridgeHTTP is every request of the relay on its way out: the token, and the
// session and version a request does not name itself. Nothing leaves for another
// origin than the URL's, so a redirect elsewhere gets neither.
type bridgeHTTP struct {
	url          *url.URL
	token        string
	unauthorized func()

	mu               sync.Mutex
	session, version string
	denied           bool // the server answered 401
}

func (h *bridgeHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	if !sameOrigin(req.URL, h.url) {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, fmt.Errorf("the server at %s redirected to %s, another origin, which is refused", shownOrigin(h.url), shownOrigin(req.URL))
	}
	req = req.Clone(req.Context())
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	h.mu.Lock()
	if req.Header.Get(sessionHeader) == "" && h.session != "" {
		req.Header.Set(sessionHeader, h.session)
	}
	if req.Header.Get(versionHeader) == "" && h.version != "" {
		req.Header.Set(versionHeader, h.version)
		if h.version >= statelessVersion {
			nameMethod(req)
		}
	}
	h.mu.Unlock()
	// A call's POST is followed, for what is said if it fails.
	call, _ := req.Context().Value(callKey{}).(*pendingCall)
	if req.Method != http.MethodPost {
		call = nil
	}
	if call != nil {
		if !call.hand() {
			if req.Body != nil {
				req.Body.Close()
			}
			return nil, errors.New("the relay ended before it was sent")
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			WroteHeaders: func() { call.note(func() { call.wrote = true }) },
		}))
	}
	// The proxy variables of the environment hold, which in a box are the network.
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if call != nil {
		call.note(func() { call.status = resp.StatusCode })
	}
	h.mu.Lock()
	if id := resp.Header.Get(sessionHeader); id != "" && h.session == "" {
		h.session = id
	}
	denied := resp.StatusCode == http.StatusUnauthorized
	h.denied = h.denied || denied
	h.mu.Unlock()
	// A sign-in (the SDK transport's OAuthHandler), once there is one, must come
	// before this ends the relay, and the standing GET, which listen sends
	// itself, needs its token too.
	if denied {
		h.unauthorized()
	}
	return resp, nil
}

// nameMethod names a notification's method in its header, which the SDK's
// connection does only for a message that names its own protocol version.
func nameMethod(req *http.Request) {
	if req.GetBody == nil {
		return
	}
	body, err := req.GetBody()
	if err != nil {
		return
	}
	defer body.Close()
	var m struct {
		Method string `json:"method"`
	}
	if json.NewDecoder(body).Decode(&m) == nil && m.Method != "" {
		req.Header.Set("Mcp-Method", m.Method)
	}
}

// sameOrigin is whether a and b name one scheme, host and port.
func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		switch {
		case u.Port() != "":
			return u.Port()
		case u.Scheme == "https":
			return "443"
		}
		return "80"
	}
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func (h *bridgeHTTP) speaks(version string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.version = version
}

func (h *bridgeHTTP) sessionID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.session
}

func (h *bridgeHTTP) refused() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.denied
}
