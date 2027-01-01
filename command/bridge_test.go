package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/internal/redact"
)

const (
	farToken = "far-token-0123456789"
	// legacy is the protocol with initialize, a session and the standing
	// stream; latest is the client's own, which has none of them where the
	// server does not either.
	legacy = "2025-11-25"
	latest = ""
)

// farSeen is one request the far server was sent.
type farSeen struct {
	method, auth, version, session, rpc string
}

// far is an MCP server reached by URL.
type far struct {
	url       string
	server    *sdk.Server
	cancelled chan struct{} // the wait tool's context ended
	release   chan struct{} // ends the wait tool's calls, at the test's end
	started   chan struct{} // a call of the wait tool began

	mu     sync.Mutex
	seen   []farSeen
	refuse func(http.ResponseWriter, *http.Request) bool // answers in the server's place

	onInitialized func(context.Context, *sdk.ServerSession) // what the server says when told
	cut           func()                                    // closes every connection, as something between does
	gone          func()                                    // and takes no new one
}

func (f *far) requests() []farSeen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]farSeen(nil), f.seen...)
}

func (f *far) count(method string) (n int) {
	for _, r := range f.requests() {
		if r.method == method {
			n++
		}
	}
	return n
}

func (f *far) refusing(fn func(http.ResponseWriter, *http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse = fn
}

// rpcMethod is the method of the message r posts; r's body is left to be read.
func rpcMethod(r *http.Request) string {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var m struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(body, &m)
	return m.Method
}

// startFar serves an MCP server that wants farToken.
func startFar(t *testing.T, o *sdk.StreamableHTTPOptions) *far {
	t.Helper()
	f := &far{cancelled: make(chan struct{}, 8), release: make(chan struct{}), started: make(chan struct{}, 8)}
	f.server = sdk.NewServer(&sdk.Implementation{Name: "far", Version: "1"}, &sdk.ServerOptions{InitializedHandler: func(ctx context.Context, req *sdk.InitializedRequest) {
		if f.onInitialized != nil {
			f.onInitialized(ctx, req.Session)
		}
	}})
	text := func(s string) *sdk.CallToolResult {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: s}}}
	}
	sdk.AddTool(f.server, &sdk.Tool{Name: "echo", Description: "Says it back."},
		func(_ context.Context, _ *sdk.CallToolRequest, in struct {
			Text string `json:"text"`
		}) (*sdk.CallToolResult, any, error) {
			return text("echo: " + in.Text), nil, nil
		})
	sdk.AddTool(f.server, &sdk.Tool{Name: "header", Description: "Says the token it was sent."},
		func(_ context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
			return text("sent " + req.Extra.Header.Get("Authorization")), nil, nil
		})
	sdk.AddTool(f.server, &sdk.Tool{Name: "ask", Description: "Asks a colour."},
		func(ctx context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
			res, err := req.Session.Elicit(ctx, &sdk.ElicitParams{Message: "colour?", RequestedSchema: map[string]any{
				"type": "object", "properties": map[string]any{"colour": map[string]any{"type": "string"}},
			}})
			if err != nil {
				return nil, nil, err
			}
			colour, _ := res.Content["colour"].(string)
			return text(res.Action + " " + colour), nil, nil
		})
	sdk.AddTool(f.server, &sdk.Tool{Name: "wait", Description: "Waits until it is cancelled."},
		func(ctx context.Context, req *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
			f.started <- struct{}{}
			_ = req.Session.NotifyProgress(ctx, &sdk.ProgressNotificationParams{ProgressToken: req.Params.GetProgressToken(), Progress: 1, Message: "waiting"})
			select {
			case <-ctx.Done():
				f.cancelled <- struct{}{}
			case <-f.release:
			}
			return nil, nil, context.Canceled
		})
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return f.server }, o)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, farSeen{r.Method, r.Header.Get("Authorization"), r.Header.Get(versionHeader), r.Header.Get(sessionHeader), rpcMethod(r)})
		refuse := f.refuse
		f.mu.Unlock()
		if refuse != nil && refuse(w, r) {
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+farToken {
			http.Error(w, "who are you", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		close(f.release)
		ts.CloseClientConnections()
		ts.Close()
	})
	f.url = ts.URL + "/mcp"
	f.cut = ts.CloseClientConnections
	f.gone = func() {
		_ = ts.Listener.Close()
		ts.CloseClientConnections()
	}
	return f
}

// bridged is a bridge running over pipes.
type bridged struct {
	ctx    context.Context
	in     *io.PipeWriter // the bridge's standard input
	out    *io.PipeReader // its standard output
	wrote  *lockedBuffer  // all it wrote there
	stderr *lockedBuffer
	code   chan int
	stop   context.CancelFunc // ends the bridge's context, as a signal does
}

func startBridge(t *testing.T, args ...string) *bridged {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	t.Cleanup(cancel)
	run, stop := context.WithCancel(context.Background())
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	b := &bridged{ctx: ctx, in: inW, out: outR, wrote: &lockedBuffer{}, stderr: &lockedBuffer{}, code: make(chan int, 1), stop: stop}
	go func() {
		b.code <- Bridge(run, args, Stdio{In: inR, Out: io.MultiWriter(b.wrote, outW), Err: b.stderr}, Options{})
		outW.Close()
		inR.Close()
	}()
	t.Cleanup(func() {
		inW.Close()
		outR.Close()
		stop()
		select {
		case c := <-b.code:
			b.code <- c
		case <-time.After(wait):
			t.Error("the bridge did not end")
		}
		for what, got := range map[string]string{"standard output": b.wrote.String(), "standard error": b.stderr.String()} {
			if strings.Contains(got, farToken) {
				t.Errorf("the token is in %s: %s", what, got)
			}
		}
	})
	return b
}

// bridgeWithToken is a bridge to url that reads farToken from a variable.
func bridgeWithToken(t *testing.T, url string) *bridged {
	t.Helper()
	t.Setenv("WSMCP_FAR", farToken+"\n")
	return startBridge(t, "--token-env", "WSMCP_FAR", url)
}

func (b *bridged) connect(t *testing.T, protocol string, o *sdk.ClientOptions) (*sdk.ClientSession, error) {
	t.Helper()
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, o)
	return c.Connect(b.ctx, &sdk.IOTransport{Reader: b.out, Writer: b.in}, &sdk.ClientSessionOptions{ProtocolVersion: protocol})
}

func (b *bridged) connected(t *testing.T, protocol string, o *sdk.ClientOptions) *sdk.ClientSession {
	t.Helper()
	cs, err := b.connect(t, protocol, o)
	if err != nil {
		t.Fatalf("connecting through the bridge: %v (stderr %q)", err, b.stderr.String())
	}
	return cs
}

func (b *bridged) exit(t *testing.T) int {
	t.Helper()
	select {
	case c := <-b.code:
		b.code <- c
		return c
	case <-time.After(wait):
		t.Fatal("the bridge did not end")
		return 0
	}
}

func callText(ctx context.Context, cs *sdk.ClientSession, name string, args map[string]any) (string, error) {
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			text += tc.Text
		}
	}
	return text, nil
}

// farKinds are the servers a call is relayed to: one with sessions, and one without.
var farKinds = map[string]*sdk.StreamableHTTPOptions{
	"sessions":    nil,
	"stateless":   {Stateless: true},
	"json answer": {JSONResponse: true},
}

// TestBridgeRelaysACall: a client lists and calls the far server's tools through
// the bridge, over either protocol; what the server says back of the token is
// replaced; and the session is ended when standard input is.
func TestBridgeRelaysACall(t *testing.T) {
	for kind, o := range farKinds {
		for _, protocol := range []string{legacy, latest} {
			t.Run(kind+" "+protocol, func(t *testing.T) {
				f := startFar(t, o)
				b := bridgeWithToken(t, f.url)
				cs := b.connected(t, protocol, nil)
				tools, err := cs.ListTools(b.ctx, nil)
				if err != nil || len(tools.Tools) != 4 {
					t.Fatalf("tools %v, %v", tools, err)
				}
				if got, err := callText(b.ctx, cs, "echo", map[string]any{"text": "<hi>"}); err != nil || got != "echo: <hi>" {
					t.Errorf("echo: %q, %v", got, err)
				}
				if got, err := callText(b.ctx, cs, "header", nil); err != nil || got != "sent Bearer [REDACTED token]" {
					t.Errorf("header: %q, %v", got, err)
				}
				session := ""
				for _, r := range f.requests() {
					session += r.session
					// A server without its version header takes a request for
					// the oldest protocol.
					if r.session != "" && r.version == "" {
						t.Errorf("a %s in a session has no protocol version", r.method)
					}
				}
				if err := cs.Close(); err != nil {
					t.Logf("closing: %v", err)
				}
				if code := b.exit(t); code != 0 {
					t.Errorf("exit %d (stderr %q)", code, b.stderr.String())
				}
				if want := session != ""; (f.count(http.MethodDelete) == 1) != want {
					t.Errorf("%d DELETE of a session %v", f.count(http.MethodDelete), want)
				}
			})
		}
	}
}

// TestBridgeRelaysAQuestion: the server's question reaches the client and its
// answer the server.
func TestBridgeRelaysAQuestion(t *testing.T) {
	f := startFar(t, nil)
	b := bridgeWithToken(t, f.url)
	cs := b.connected(t, legacy, &sdk.ClientOptions{ElicitationHandler: func(_ context.Context, req *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		if req.Params.Message != "colour?" {
			t.Errorf("asked %q", req.Params.Message)
		}
		return &sdk.ElicitResult{Action: "accept", Content: map[string]any{"colour": "blue"}}, nil
	}})
	if got, err := callText(b.ctx, cs, "ask", nil); err != nil || got != "accept blue" {
		t.Errorf("ask: %q, %v", got, err)
	}
}

// changes waits until the client hears that the tools changed, adding one until
// it does: a server tells only the streams that are open when it changes.
func changes(t *testing.T, f *far, heard <-chan struct{}) {
	t.Helper()
	deadline := time.After(wait / 2)
	for i := 0; ; i++ {
		sdk.AddTool(f.server, &sdk.Tool{Name: "new" + strings.Repeat("x", i)}, func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			return nil, nil, nil
		})
		select {
		case <-heard:
			return
		case <-deadline:
			t.Fatal("no list change reached the client")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func hearing() (chan struct{}, *sdk.ClientOptions) {
	heard := make(chan struct{}, 1)
	return heard, &sdk.ClientOptions{ToolListChangedHandler: func(context.Context, *sdk.ToolListChangedRequest) {
		select {
		case heard <- struct{}{}:
		default:
		}
	}}
}

// TestBridgeRelaysAListChange: what the server says with no call open reaches the
// client.
func TestBridgeRelaysAListChange(t *testing.T) {
	for _, protocol := range []string{legacy, latest} {
		t.Run(protocol, func(t *testing.T) {
			f := startFar(t, nil)
			b := bridgeWithToken(t, f.url)
			heard, o := hearing()
			b.connected(t, protocol, o)
			changes(t, f, heard)
			if b.stderr.String() != "" {
				t.Errorf("stderr %q", b.stderr.String())
			}
		})
	}
}

// TestBridgeOpensTheStandingStreamAgain: a standing stream that ends, as one a
// proxy finds idle does, is opened again, with the session and the version.
func TestBridgeOpensTheStandingStreamAgain(t *testing.T) {
	old := bridgeRetry
	bridgeRetry = 10 * time.Millisecond
	t.Cleanup(func() { bridgeRetry = old }) // after the bridge has ended
	f := startFar(t, nil)
	var once sync.Once
	f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
		first := false
		if r.Method == http.MethodGet {
			once.Do(func() { first = true })
		}
		if first { // a stream that ends at once
			w.Header().Set("Content-Type", "text/event-stream")
		}
		return first
	})
	b := bridgeWithToken(t, f.url)
	heard, o := hearing()
	b.connected(t, legacy, o)
	waitFor(t, "second standing stream", func() bool { return f.count(http.MethodGet) > 1 })
	changes(t, f, heard)
	for _, r := range f.requests() {
		if r.method == http.MethodGet && (r.session == "" || r.version != legacy || r.auth == "") {
			t.Errorf("a standing stream asked for with %+v", r)
		}
	}
}

// TestBridgeRelaysACancel: the progress of a call reaches the client, and its
// cancel the server; the call's POST is hung up, which is how a server without
// sessions is told; and the bridge goes on.
func TestBridgeRelaysACancel(t *testing.T) {
	for name, tc := range map[string]struct {
		server   *sdk.StreamableHTTPOptions
		protocol string
		// stops is whether the server stops the tool: the SDK's own server
		// does not, without sessions, for any client.
		stops bool
	}{
		"sessions " + legacy: {nil, legacy, true},
		"sessions latest":    {nil, latest, true},
		"stateless latest":   {&sdk.StreamableHTTPOptions{Stateless: true}, latest, false},
		// The POST of the call has no answer yet when it is cancelled.
		"one body " + legacy:    {&sdk.StreamableHTTPOptions{JSONResponse: true}, legacy, true},
		"stateless of one body": {&sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true}, latest, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := startFar(t, tc.server)
			hungUp := make(chan struct{}, 8)
			f.refusing(func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost && r.Header.Get("Mcp-Method") == "tools/call" {
					context.AfterFunc(r.Context(), func() { hungUp <- struct{}{} })
				}
				return false
			})
			b := bridgeWithToken(t, f.url)
			progress := make(chan string, 1)
			cs := b.connected(t, tc.protocol, &sdk.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *sdk.ProgressNotificationClientRequest) {
				progress <- req.Params.Message
			}})
			ctx, cancel := context.WithCancel(b.ctx)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				p := &sdk.CallToolParams{Name: "wait"}
				p.SetProgressToken("p")
				_, err := cs.CallTool(ctx, p)
				done <- err
			}()
			// A server that answers in one body has no stream for progress.
			if tc.server != nil && tc.server.JSONResponse {
				<-f.started
			} else {
				select {
				case got := <-progress:
					if got != "waiting" {
						t.Errorf("progress %q", got)
					}
				case <-b.ctx.Done():
					t.Fatalf("no progress (stderr %q)", b.stderr.String())
				}
			}
			cancel()
			stopped := f.cancelled
			if !tc.stops {
				stopped = hungUp
			}
			select {
			case <-stopped:
			case <-b.ctx.Done():
				t.Fatalf("the server's call goes on (stderr %q)", b.stderr.String())
			}
			<-done
			if got, err := callText(b.ctx, cs, "echo", map[string]any{"text": "after"}); err != nil || got != "echo: after" {
				t.Errorf("after the cancel: %q, %v", got, err)
			}
			// A cancelled call is not answered by the bridge.
			if got := b.wrote.String(); strings.Contains(got, "workspace-mcp bridge:") {
				t.Errorf("wrote %q", got)
			}
			// The server took the notice of the cancel.
			if got := b.stderr.String(); got != "" {
				t.Errorf("stderr %q", got)
			}
			cancels := 0
			for _, r := range f.requests() {
				if r.rpc != "notifications/cancelled" {
					continue
				}
				cancels++
				if want := cs.InitializeResult().ProtocolVersion; r.version != want {
					t.Errorf("a cancel named the version %q, want %q", r.version, want)
				}
			}
			if cancels != 1 {
				t.Errorf("%d cancels", cancels)
			}
		})
	}
}

// TestBridgeEndsWhenRefused: a 401, at the start or later, ends the bridge with
// an error that says so and where the token was read, so that the next start
// reads a new one.
func TestBridgeEndsWhenRefused(t *testing.T) {
	bodies := map[string]string{
		"text":     "no",
		"jsonrpc":  `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"no"}}`,
		"an echo":  "bad token " + farToken,
		"nothing":  "",
		"not json": "<html>",
	}
	for name, body := range bodies {
		for _, protocol := range []string{legacy, latest} {
			t.Run("at the start, "+name+" "+protocol, func(t *testing.T) {
				f := startFar(t, nil)
				f.refusing(func(w http.ResponseWriter, _ *http.Request) bool {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, body)
					return true
				})
				b := bridgeWithToken(t, f.url+"?key=hidden-key")
				// A client of the latest protocol probes with server/discover
				// first, and reads the reason from the initialize that follows.
				_, err := b.connect(t, protocol, nil)
				if err == nil || !strings.Contains(err.Error(), `calling "initialize"`) || !strings.Contains(err.Error(), "401 Unauthorized") || !strings.Contains(err.Error(), "the variable WSMCP_FAR") {
					t.Errorf("connect: %v", err)
				}
				if code := b.exit(t); code != 1 {
					t.Errorf("exit %d", code)
				}
				if got := b.stderr.String(); strings.Count(got, "401 Unauthorized") != 1 || strings.Contains(got+b.wrote.String(), "hidden-key") {
					t.Errorf("stderr %q, wrote %q", got, b.wrote.String())
				}
			})
		}
	}
	t.Run("at the note that the session is initialized", func(t *testing.T) {
		f := startFar(t, nil)
		f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost && rpcMethod(r) == "notifications/initialized" {
				w.WriteHeader(http.StatusUnauthorized)
				return true
			}
			return false
		})
		b := bridgeWithToken(t, f.url)
		_, _ = b.connect(t, legacy, nil)
		if code := b.exit(t); code != 1 || strings.Count(b.stderr.String(), "401 Unauthorized") != 1 {
			t.Errorf("exit %d, stderr %q", code, b.stderr.String())
		}
	})
	t.Run("a probe with no initialize after it", func(t *testing.T) {
		old := bridgeRefusedWait
		bridgeRefusedWait = 100 * time.Millisecond
		t.Cleanup(func() { bridgeRefusedWait = old })
		f := startFar(t, nil)
		f.refusing(func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusUnauthorized)
			return true
		})
		b := bridgeWithToken(t, f.url)
		go func() { _, _ = io.Copy(io.Discard, b.out) }()
		if _, err := io.WriteString(b.in, `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`+"\n"); err != nil {
			t.Fatal(err)
		}
		if code := b.exit(t); code != 1 || !strings.Contains(b.wrote.String(), "401 Unauthorized") {
			t.Errorf("exit %d, wrote %q", code, b.wrote.String())
		}
	})
	t.Run("a token from a file", func(t *testing.T) {
		f := startFar(t, nil)
		f.refusing(func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusUnauthorized)
			return true
		})
		b := startBridge(t, "--token-file", writeFile(t, t.TempDir(), "token", farToken+"\n"), f.url)
		if _, err := b.connect(t, legacy, nil); err == nil || !strings.Contains(err.Error(), "which is read again at the next start") {
			t.Errorf("connect: %v", err)
		}
	})
	t.Run("later", func(t *testing.T) {
		f := startFar(t, nil)
		b := bridgeWithToken(t, f.url)
		cs := b.connected(t, legacy, nil)
		// The standing stream is asked for beside the calls, and a 401 there
		// ends the bridge too.
		waitFor(t, "standing stream", func() bool { return f.count(http.MethodGet) == 1 })
		open := make(chan error, 1)
		go func() {
			_, err := callText(b.ctx, cs, "wait", nil)
			open <- err
		}()
		<-f.started
		f.refusing(func(w http.ResponseWriter, _ *http.Request) bool {
			http.Error(w, "expired", http.StatusUnauthorized)
			return true
		})
		if _, err := callText(b.ctx, cs, "echo", nil); err == nil || !strings.Contains(err.Error(), "401 Unauthorized") || !strings.Contains(err.Error(), didNotRun) ||
			!strings.Contains(err.Error(), "only when what serves the workspace is started again") {
			t.Errorf("call: %v", err)
		}
		if err := <-open; err == nil || !strings.Contains(err.Error(), "401 Unauthorized") || !strings.Contains(err.Error(), mayHaveRun) {
			t.Errorf("the call that was waiting: %v", err)
		}
		if code := b.exit(t); code != 1 || !strings.Contains(b.stderr.String(), "401 Unauthorized") {
			t.Errorf("exit %d, stderr %q", code, b.stderr.String())
		}
	})
	t.Run("with no token", func(t *testing.T) {
		f := startFar(t, nil)
		b := startBridge(t, f.url)
		if _, err := b.connect(t, legacy, nil); err == nil || !strings.Contains(err.Error(), "it wants a token") {
			t.Errorf("connect: %v", err)
		}
	})
}

// TestBridgeSaysItWasRefused: once the server has answered 401, a call is told
// that, whatever the server said with it.
func TestBridgeSaysItWasRefused(t *testing.T) {
	var out lockedBuffer
	id, err := jsonrpc.MakeID(float64(1))
	if err != nil {
		t.Fatal(err)
	}
	call := &pendingCall{cancel: func() {}}
	b := &bridge{out: &out, secrets: redact.New(nil), unauthorized: "answered 401", web: &bridgeHTTP{denied: true}, pending: map[jsonrpc.ID]*pendingCall{id: call}}
	b.fail(id, call, &jsonrpc.Error{Code: -32001, Message: "the server's words"})
	if got := out.String(); !strings.Contains(got, "answered 401") || strings.Contains(got, "the server's words") {
		t.Errorf("wrote %q", got)
	}
}

// TestBridgeAnswersACallItCannotSend: a call the server fails is answered with an
// error, and the bridge goes on.
func TestBridgeAnswersACallItCannotSend(t *testing.T) {
	f := startFar(t, nil)
	b := bridgeWithToken(t, f.url+"?key=hidden-key")
	cs := b.connected(t, legacy, nil)
	f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return r.Method == http.MethodPost
	})
	_, err := callText(b.ctx, cs, "echo", nil)
	if err == nil || !strings.Contains(err.Error(), "Service Unavailable") {
		t.Errorf("call: %v", err)
	}
	f.refusing(nil)
	if got, err := callText(b.ctx, cs, "echo", map[string]any{"text": "again"}); err != nil || got != "echo: again" {
		t.Errorf("after: %q, %v", got, err)
	}
	if got := b.stderr.String() + b.wrote.String(); strings.Contains(got, "hidden-key") {
		t.Errorf("wrote %q", got)
	}
}

// TestBridgeKeepsTheTokenOutOfErrors: a server that refuses a message and
// quotes the token has it replaced, in the client's answer and on standard error.
func TestBridgeKeepsTheTokenOutOfErrors(t *testing.T) {
	f := startFar(t, nil)
	f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !strings.Contains(string(body), "notifications/initialized") && !strings.Contains(string(body), "tools/call") {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"error":{"code":-32001,"message":"not with `+farToken+`"}}`)
		return true
	})
	b := bridgeWithToken(t, f.url)
	cs := b.connected(t, legacy, nil)
	_, err := callText(b.ctx, cs, "echo", nil)
	if err == nil || !strings.Contains(err.Error(), "not with [REDACTED token]") {
		t.Errorf("call: %v", err)
	}
	if got := b.stderr.String(); !strings.Contains(got, "not with [REDACTED token]") {
		t.Errorf("stderr %q", got)
	}
}

// TestBridgeReadsTheStandingStream: what the standing stream may answer, and
// what is taken from it.
func TestBridgeReadsTheStandingStream(t *testing.T) {
	const changed = "data: {\"jsonrpc\":\"2.0\",\ndata: \"method\":\"notifications/tools/list_changed\"}\n\n"
	stream := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}
	for name, tc := range map[string]struct {
		retry time.Duration
		// get answers the nth GET, from 1; false passes it to the server.
		get   func(n int, w http.ResponseWriter, r *http.Request) bool
		check func(t *testing.T, f *far, b *bridged, cs *sdk.ClientSession, heard chan struct{})
	}{
		"an event of two lines, its id and its wait": {
			retry: time.Hour, // the wait the server asks for is taken
			get: func(n int, w http.ResponseWriter, r *http.Request) bool {
				switch n {
				case 1:
					stream(w, "retry: 1\nid: 7\nevent: other\ndata: nonsense\n\n: a comment\nevent: message\n"+changed)
				case 2:
					if r.Header.Get("Last-Event-ID") != "7" {
						http.Error(w, "no", http.StatusMethodNotAllowed)
						return true
					}
					// This server keeps no events, and would refuse to replay.
					r.Header.Del("Last-Event-ID")
					return false
				}
				return n < 2
			},
			check: func(t *testing.T, f *far, b *bridged, _ *sdk.ClientSession, heard chan struct{}) {
				select {
				case <-heard:
				case <-b.ctx.Done():
					t.Fatal("the event did not reach the client")
				}
				waitFor(t, "second standing stream", func() bool { return f.count(http.MethodGet) == 2 })
				select {
				case <-heard:
				default:
				}
				changes(t, f, heard)
				if got := b.stderr.String(); got != "" {
					t.Errorf("stderr %q", got)
				}
			},
		},
		"none offered": {
			retry: time.Millisecond,
			get: func(_ int, w http.ResponseWriter, _ *http.Request) bool {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return true
			},
			check: func(t *testing.T, f *far, b *bridged, cs *sdk.ClientSession, _ chan struct{}) {
				waitFor(t, "standing stream", func() bool { return f.count(http.MethodGet) == 1 })
				time.Sleep(50 * time.Millisecond)
				if n := f.count(http.MethodGet); n != 1 {
					t.Errorf("asked %d times", n)
				}
				if _, err := callText(b.ctx, cs, "echo", nil); err != nil {
					t.Errorf("echo: %v", err)
				}
			},
		},
		"unavailable for once": {
			retry: time.Millisecond,
			get: func(n int, w http.ResponseWriter, _ *http.Request) bool {
				if n == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				return n == 1
			},
			check: func(t *testing.T, f *far, _ *bridged, _ *sdk.ClientSession, heard chan struct{}) {
				changes(t, f, heard)
			},
		},
		"refused for good": {
			retry: time.Millisecond,
			get: func(_ int, w http.ResponseWriter, _ *http.Request) bool {
				w.WriteHeader(http.StatusForbidden)
				return true
			},
			check: func(t *testing.T, f *far, b *bridged, cs *sdk.ClientSession, _ chan struct{}) {
				waitFor(t, "line on standard error", func() bool { return strings.Contains(b.stderr.String(), "403 Forbidden") })
				time.Sleep(50 * time.Millisecond)
				// Once before the note that the session is initialized and once after.
				if n, lines := f.count(http.MethodGet), strings.Count(b.stderr.String(), "\n"); n != 2 || lines != 1 {
					t.Errorf("asked %d times, said %q", n, b.stderr.String())
				}
				if _, err := callText(b.ctx, cs, "echo", nil); err != nil {
					t.Errorf("echo: %v", err)
				}
			},
		},
		"a cut stream counted as open still": {retry: time.Millisecond, get: answering(http.StatusConflict), check: hears},
		"too early":                          {retry: time.Millisecond, get: answering(http.StatusTooEarly), check: hears},
		"timed out":                          {retry: time.Millisecond, get: answering(http.StatusRequestTimeout), check: hears},
		// A stream that lasted is opened again as soon as the first was, however
		// many ended before it with nothing said.
		"streams that last and say nothing": {
			retry: 20 * time.Millisecond,
			get: func(n int, w http.ResponseWriter, _ *http.Request) bool {
				if n > 6 {
					return false
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_ = http.NewResponseController(w).Flush()
				time.Sleep(60 * time.Millisecond)
				return true
			},
			check: func(t *testing.T, f *far, _ *bridged, _ *sdk.ClientSession, _ chan struct{}) {
				waitFor(t, "sixth standing stream", func() bool { return f.count(http.MethodGet) == 6 })
				began := time.Now()
				waitFor(t, "seventh standing stream", func() bool { return f.count(http.MethodGet) == 7 })
				// Doubled each time the wait would be 640ms by now.
				if took := time.Since(began); took > 400*time.Millisecond {
					t.Errorf("the seventh was %s after the sixth", took)
				}
			},
		},
		"the session forgotten": {
			retry: time.Millisecond,
			get: func(_ int, w http.ResponseWriter, _ *http.Request) bool {
				w.WriteHeader(http.StatusNotFound)
				return true
			},
			check: func(t *testing.T, _ *far, b *bridged, _ *sdk.ClientSession, _ chan struct{}) {
				if code := b.exit(t); code != 1 || !strings.Contains(b.stderr.String(), "no longer has the session") {
					t.Errorf("exit %d, stderr %q", code, b.stderr.String())
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			old := bridgeRetry
			bridgeRetry = tc.retry
			t.Cleanup(func() { bridgeRetry = old })
			f := startFar(t, nil)
			var mu sync.Mutex
			n := 0
			f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet {
					return false
				}
				mu.Lock()
				n++
				nth := n
				mu.Unlock()
				return tc.get(nth, w, r)
			})
			b := bridgeWithToken(t, f.url)
			heard, o := hearing()
			tc.check(t, f, b, b.connected(t, legacy, o), heard)
		})
	}
}

// answering answers the first two GETs with status and leaves the rest to the
// server. The first is sent before the note that the session is initialized and
// is asked again after it whatever it was refused with, so the second is the one
// that tells the statuses apart.
func answering(status int) func(int, http.ResponseWriter, *http.Request) bool {
	return func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n <= 2 {
			w.WriteHeader(status)
		}
		return n <= 2
	}
}

// hears checks that the standing stream was got in the end, with nothing said.
func hears(t *testing.T, f *far, b *bridged, _ *sdk.ClientSession, heard chan struct{}) {
	t.Helper()
	changes(t, f, heard)
	if got := b.stderr.String(); got != "" {
		t.Errorf("stderr %q", got)
	}
}

// TestBridgeOpensTheStandingStreamFirst: the stream is open when the server is
// told that the session is initialized, so what it says then arrives.
func TestBridgeOpensTheStandingStreamFirst(t *testing.T) {
	f := startFar(t, nil)
	f.onInitialized = func(ctx context.Context, s *sdk.ServerSession) {
		_ = s.NotifyProgress(ctx, &sdk.ProgressNotificationParams{ProgressToken: "t", Progress: 1, Message: "welcome"})
	}
	atNote := make(chan int, 1)
	f.refusing(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Mcp-Method") == "notifications/initialized" || (r.Method == http.MethodPost && rpcMethod(r) == "notifications/initialized") {
			atNote <- f.count(http.MethodGet)
		}
		return false
	})
	b := bridgeWithToken(t, f.url)
	heard := make(chan string, 1)
	b.connected(t, legacy, &sdk.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *sdk.ProgressNotificationClientRequest) {
		heard <- req.Params.Message
	}})
	if n := <-atNote; n != 1 {
		t.Errorf("%d standing streams asked for when the note arrived", n)
	}
	select {
	case got := <-heard:
		if got != "welcome" {
			t.Errorf("heard %q", got)
		}
	case <-time.After(wait / 2):
		t.Errorf("what the server said at the note did not arrive (stderr %q)", b.stderr.String())
	}
}

// TestBridgeDoesNotWaitLongForTheStandingStream: a server that does not answer
// the request for it is told of the session all the same, and the stream is
// taken when it opens.
func TestBridgeDoesNotWaitLongForTheStandingStream(t *testing.T) {
	old := bridgeStreamWait
	bridgeStreamWait = 100 * time.Millisecond
	t.Cleanup(func() { bridgeStreamWait = old })
	f := startFar(t, nil)
	answer := make(chan struct{})
	f.refusing(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			select {
			case <-answer:
			case <-r.Context().Done():
			}
		}
		return false
	})
	b := bridgeWithToken(t, f.url)
	heard, o := hearing()
	cs := b.connected(t, legacy, o)
	if got, err := callText(b.ctx, cs, "echo", map[string]any{"text": "on"}); err != nil || got != "echo: on" {
		t.Errorf("echo: %q, %v", got, err)
	}
	close(answer)
	changes(t, f, heard)
}

// TestBridgeAsksAgainAfterTheNote: a server that refuses the standing stream
// before it was told of the session is asked once more after.
func TestBridgeAsksAgainAfterTheNote(t *testing.T) {
	f := startFar(t, nil)
	var told atomic.Bool
	old := bridgeStreamWait
	bridgeStreamWait = 100 * time.Millisecond
	t.Cleanup(func() { bridgeStreamWait = old })
	f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && rpcMethod(r) == "notifications/initialized" {
			told.Store(true)
		}
		if r.Method == http.MethodGet && !told.Load() {
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		return false
	})
	b := bridgeWithToken(t, f.url)
	heard, o := hearing()
	b.connected(t, legacy, o)
	changes(t, f, heard)
	if n := f.count(http.MethodGet); n != 2 || b.stderr.String() != "" {
		t.Errorf("asked %d times, stderr %q", n, b.stderr.String())
	}
}

// TestBridgeOpensOneStandingStream: a client that says twice that it is
// initialized does not get a second reader.
func TestBridgeOpensOneStandingStream(t *testing.T) {
	f := startFar(t, nil)
	b := bridgeWithToken(t, f.url)
	cs := b.connected(t, legacy, nil)
	if _, err := io.WriteString(b.in, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second note", func() bool {
		n := 0
		for _, r := range f.requests() {
			if r.rpc == "notifications/initialized" {
				n++
			}
		}
		return n == 2
	})
	if _, err := callText(b.ctx, cs, "echo", nil); err != nil {
		t.Errorf("echo: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := f.count(http.MethodGet); n != 1 {
		t.Errorf("%d standing streams", n)
	}
}

const (
	mayHaveRun = "the call may or may not have run, and was not sent again"
	notSent    = "the call was not sent to the server"
	didNotRun  = "the server refused the call, which did not run"
)

// TestBridgeSaysWhetherACallMayHaveRun: a call that failed is taken as not run
// only when it never left or the server refused it.
func TestBridgeSaysWhetherACallMayHaveRun(t *testing.T) {
	check := func(t *testing.T, b *bridged, f *far, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("call: %v; want %q", err, want)
		}
		for _, other := range []string{mayHaveRun, notSent, didNotRun} {
			if other != want && strings.Contains(err.Error(), other) {
				t.Errorf("call: %v", err)
			}
		}
		for _, r := range f.requests() {
			if r.session != "" && strings.Contains(err.Error()+b.stderr.String()+b.wrote.String(), r.session) {
				t.Fatalf("the session ID is in what was written: %v, %q", err, b.stderr.String())
			}
		}
	}
	// The answer is lost on its way: with no event ids the stream is over, and
	// with them the SDK asks for the rest, which here fails.
	for name, o := range map[string]*sdk.StreamableHTTPOptions{
		"the stream is cut":                   nil,
		"the stream is cut and not resumed":   {EventStore: sdk.NewMemoryEventStore(nil)},
		"the body of one answer is cut short": {JSONResponse: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := startFar(t, o)
			f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet && r.Header.Get("Last-Event-ID") != "" {
					w.WriteHeader(http.StatusBadGateway)
					return true
				}
				return false
			})
			b := bridgeWithToken(t, f.url)
			cs := b.connected(t, legacy, nil)
			done := make(chan error, 1)
			go func() {
				p := &sdk.CallToolParams{Name: "wait"}
				p.SetProgressToken("p")
				_, err := cs.CallTool(b.ctx, p)
				done <- err
			}()
			<-f.started
			time.Sleep(100 * time.Millisecond) // the progress reaches the bridge
			f.cut()
			check(t, b, f, <-done, mayHaveRun)
		})
	}
	t.Run("the server is gone", func(t *testing.T) {
		f := startFar(t, nil)
		b := bridgeWithToken(t, f.url)
		cs := b.connected(t, legacy, nil)
		f.gone()
		time.Sleep(100 * time.Millisecond) // the kept connections are seen to be closed
		_, err := callText(b.ctx, cs, "echo", nil)
		check(t, b, f, err, notSent)
		// What only reads is not told anything of running.
		if _, err := cs.ListTools(b.ctx, nil); err == nil || strings.Contains(err.Error(), notSent) {
			t.Errorf("list: %v", err)
		}
	})
	// Go's client follows a 307 or 308 by sending the POST again, and that one
	// may have reached a server whatever the first was answered.
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run("redirected and then lost, "+http.StatusText(status), func(t *testing.T) {
			f := startFar(t, nil)
			b := bridgeWithToken(t, f.url)
			cs := b.connected(t, legacy, nil)
			f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.Method != http.MethodPost:
					return false
				case r.URL.Path == "/there":
					panic(http.ErrAbortHandler) // the connection ends with no answer
				}
				http.Redirect(w, r, "/there", status)
				return true
			})
			_, err := callText(b.ctx, cs, "echo", nil)
			check(t, b, f, err, mayHaveRun)
		})
	}
	for status, want := range map[int]string{
		http.StatusTooManyRequests:    didNotRun,
		http.StatusBadGateway:         mayHaveRun,
		http.StatusServiceUnavailable: mayHaveRun,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f := startFar(t, nil)
			b := bridgeWithToken(t, f.url)
			cs := b.connected(t, legacy, nil)
			f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost {
					w.WriteHeader(status)
				}
				return r.Method == http.MethodPost
			})
			_, err := callText(b.ctx, cs, "echo", nil)
			check(t, b, f, err, want)
		})
	}
}

// TestBridgeCutsTheSessionID: the SDK's errors name it.
func TestBridgeCutsTheSessionID(t *testing.T) {
	b := &bridge{secrets: redact.New(nil)}
	for in, want := range map[string]string{
		`sending "x": failed to reconnect (session ID: SECRET-1): gone`: `sending "x": failed to reconnect: gone`,
		`failed to connect (session ID: SECRET-2): session not found`:   `failed to connect: session not found`,
		`mismatching session IDs "SECRET-3" and "SECRET-4"`:             `mismatching session IDs`,
	} {
		if got := b.say(errors.New(in)); got != want {
			t.Errorf("say(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBridgeSkipsAnEventTooLong: it is logged and passed over, what follows is
// read, and its id is kept so that it is not asked for again. The id of an event
// that did not end is not.
func TestBridgeSkipsAnEventTooLong(t *testing.T) {
	var out, errw lockedBuffer
	b := &bridge{out: &out, errw: &errw, secrets: redact.New(nil), maxEvent: 256, pending: map[jsonrpc.ID]*pendingCall{}}
	long := strings.Repeat("a", 1000)
	const next = "data: {\"jsonrpc\":\"2.0\",\"method\":\"next\"}\n\n"
	for name, tc := range map[string]struct{ stream, last string }{
		"one line, its id first": {"id: 1\ndata: " + long + "\n\nid: 2\n" + next, "2"},
		"one line, its id after": {next + "data: " + long + "\nid: 3\n\n", "3"},
		"many lines":             {next + "id: 4\n" + strings.Repeat("data: 0123456789\n", 100) + "\n", "4"},
		"cut short":              {next + "id: 5\n\nid: 9\ndata: {", "5"},
	} {
		var last string
		before := strings.Count(out.String(), `"next"`)
		b.events(strings.NewReader(tc.stream), &last)
		if last != tc.last || strings.Count(out.String(), `"next"`) != before+1 || strings.Contains(out.String(), long) {
			t.Errorf("%s: last %q, want %q; passed on %q", name, last, tc.last, out.String())
		}
	}
	if got := strings.Count(errw.String(), "skipped"); got != 3 {
		t.Errorf("said %d times: %q", got, errw.String())
	}
}

// TestBridgeBoundsAnEvent: an event longer than the bound is not gathered.
func TestBridgeBoundsAnEvent(t *testing.T) {
	var out, errw lockedBuffer
	b := &bridge{out: &out, errw: &errw, secrets: redact.New(nil), maxEvent: 64, pending: map[jsonrpc.ID]*pendingCall{}}
	event := "data: {\"jsonrpc\":\"2.0\",\"method\":\"x\",\n" + strings.Repeat("data: \n", 10) +
		"data: \"params\":{\"a\":\"" + strings.Repeat("b", 30) + "\"}}\n\n"
	var last string
	came, _ := b.events(strings.NewReader(event), &last)
	if came || out.String() != "" {
		t.Errorf("passed on %q", out.String())
	}
	b.maxEvent = 1 << 10
	if came, _ := b.events(strings.NewReader(event), &last); !came || !strings.Contains(out.String(), strings.Repeat("b", 30)) {
		t.Errorf("passed on %q (%q)", out.String(), errw.String())
	}
}

// TestBridgeGoesOnPastAHungNotification: a notification the server does not
// accept is given up, and what the client says next is sent.
func TestBridgeGoesOnPastAHungNotification(t *testing.T) {
	old := bridgeNoteWait
	bridgeNoteWait = 100 * time.Millisecond
	t.Cleanup(func() { bridgeNoteWait = old })
	f := startFar(t, nil)
	f.refusing(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !strings.Contains(string(body), "notifications/progress") {
			return false
		}
		<-f.release
		return true
	})
	b := bridgeWithToken(t, f.url)
	cs := b.connected(t, legacy, nil)
	if err := cs.NotifyProgress(b.ctx, &sdk.ProgressNotificationParams{ProgressToken: "p", Progress: 1}); err != nil {
		t.Fatal(err)
	}
	if got, err := callText(b.ctx, cs, "echo", map[string]any{"text": "past"}); err != nil || got != "echo: past" {
		t.Errorf("echo: %q, %v", got, err)
	}
	waitFor(t, "line on standard error", func() bool { return strings.Contains(b.stderr.String(), "notifications/progress") })
}

// TestBridgeEndsWithACallOpen: standard input's end ends the bridge while a
// call waits, and nothing is written after.
func TestBridgeEndsWithACallOpen(t *testing.T) {
	f := startFar(t, &sdk.StreamableHTTPOptions{JSONResponse: true})
	b := bridgeWithToken(t, f.url)
	cs := b.connected(t, legacy, nil)
	go func() { _, _ = cs.CallTool(b.ctx, &sdk.CallToolParams{Name: "wait"}) }()
	<-f.started
	before := b.wrote.String()
	b.in.Close()
	if code := b.exit(t); code != 0 {
		t.Errorf("exit %d (stderr %q)", code, b.stderr.String())
	}
	time.Sleep(100 * time.Millisecond)
	if got := b.wrote.String(); got != before {
		t.Errorf("wrote %q after the end", strings.TrimPrefix(got, before))
	}
}

// TestBridgeEndsWithTheSession: a server that has forgotten the session ends the
// bridge, and the call waiting is told.
func TestBridgeEndsWithTheSession(t *testing.T) {
	f := startFar(t, nil)
	b := bridgeWithToken(t, f.url)
	cs := b.connected(t, legacy, nil)
	f.refusing(func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "session not found", http.StatusNotFound)
		return true
	})
	if _, err := callText(b.ctx, cs, "echo", nil); err == nil {
		t.Error("the call succeeded")
	}
	if code := b.exit(t); code != 1 || !strings.Contains(b.stderr.String(), "session") {
		t.Errorf("exit %d, stderr %q", code, b.stderr.String())
	}
}

// TestBridgeEndsOnASignal: the context's end ends the bridge and the session.
func TestBridgeEndsOnASignal(t *testing.T) {
	f := startFar(t, nil)
	b := bridgeWithToken(t, f.url)
	b.connected(t, legacy, nil)
	b.stop()
	if code := b.exit(t); code != 0 || f.count(http.MethodDelete) != 1 {
		t.Errorf("exit %d, %d DELETE (stderr %q)", code, f.count(http.MethodDelete), b.stderr.String())
	}
}

// TestBridgeKeepsTheTokenToItsOrigin: a redirect to another origin is refused
// before anything is sent there, and one within the origin is followed.
func TestBridgeKeepsTheTokenToItsOrigin(t *testing.T) {
	var reached lockedBuffer
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(&reached, r.Method+" "+r.Header.Get("Authorization")+"\n")
	}))
	defer elsewhere.Close()
	f := startFar(t, nil)
	f.refusing(func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, elsewhere.URL+"/there?key=hidden-key", http.StatusTemporaryRedirect)
		return true
	})
	b := bridgeWithToken(t, f.url)
	_, err := b.connect(t, legacy, nil)
	if err == nil || !strings.Contains(err.Error(), "redirected to "+elsewhere.URL+", another origin") {
		t.Errorf("connect: %v", err)
	}
	b.in.Close()
	b.exit(t)
	if got := reached.String(); got != "" {
		t.Errorf("the other origin was sent %q", got)
	}
	if got := b.stderr.String() + b.wrote.String(); strings.Contains(got, "hidden-key") || strings.Contains(got, "/there") {
		t.Errorf("wrote %q", got)
	}

	within := startFar(t, nil)
	within.refusing(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
		}
		return r.URL.Path == "/old"
	})
	b = bridgeWithToken(t, strings.TrimSuffix(within.url, "/mcp")+"/old")
	cs := b.connected(t, legacy, nil)
	if got, err := callText(b.ctx, cs, "echo", map[string]any{"text": "moved"}); err != nil || got != "echo: moved" {
		t.Errorf("echo: %q, %v", got, err)
	}
}

// TestBridgeNamesOnlyTheOrigin: an error of a connection that fails names the
// URL's origin, and none of its path, query or user.
func TestBridgeNamesOnlyTheOrigin(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens there
	b := bridgeWithToken(t, "http://hidden-user:hidden-pass@"+addr+"/hidden-path?key=hidden-key")
	_, err = b.connect(t, legacy, nil)
	if err == nil || !strings.Contains(err.Error(), "http://"+addr) {
		t.Errorf("connect: %v", err)
	}
	b.in.Close()
	b.exit(t)
	if got := err.Error() + b.stderr.String() + b.wrote.String(); strings.Contains(got, "hidden") {
		t.Errorf("wrote %q", got)
	}
}

func TestOriginsOnly(t *testing.T) {
	for in, want := range map[string]string{
		`Post "https://u:p@host/a?b=c": dial`: `Post "https://host": dial`,
		`at http://host:8/x, then`:            `at http://host:8, then`,
		`at http://[::1/x`:                    `at (a URL)`,
		`no url`:                              `no url`,
	} {
		if got := originsOnly(in); got != want {
			t.Errorf("originsOnly(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBridgeRefusesToStart: a token or a URL that cannot be used is an error at
// start, which names where the token was read and never the token or the URL.
func TestBridgeRefusesToStart(t *testing.T) {
	dir := t.TempDir()
	file := func(name, body string) string { return writeFile(t, dir, name, body) }
	t.Setenv("WSMCP_EMPTY", "")
	t.Setenv("WSMCP_NEWLINE", "\n")
	t.Setenv("WSMCP_SHORT", "zq9")
	t.Setenv("WSMCP_LINES", "secret-line-one\nsecret-line-two")
	t.Setenv("WSMCP_GOOD", "secret-good-token")
	os.Unsetenv("WSMCP_UNSET")
	const good = "http://127.0.0.1:1/mcp"
	for name, tc := range map[string]struct {
		args []string
		want []string
	}{
		"both flags":       {[]string{"--token-env", "WSMCP_GOOD", "--token-file", file("t", "secret-file-token"), good}, []string{"WSMCP_GOOD", "give one"}},
		"not set":          {[]string{"--token-env", "WSMCP_UNSET", good}, []string{"the variable WSMCP_UNSET is empty or not set"}},
		"empty":            {[]string{"--token-env", "WSMCP_EMPTY", good}, []string{"the variable WSMCP_EMPTY is empty"}},
		"only a newline":   {[]string{"--token-env", "WSMCP_NEWLINE", good}, []string{"the variable WSMCP_NEWLINE is empty"}},
		"no name":          {[]string{"--token-env", "", good}, []string{"is empty or not set"}},
		"short":            {[]string{"--token-env", "WSMCP_SHORT", good}, []string{"WSMCP_SHORT", "too short"}},
		"two lines":        {[]string{"--token-env", "WSMCP_LINES", good}, []string{"WSMCP_LINES", "control character"}},
		"no file":          {[]string{"--token-file", dir + "/missing", good}, []string{dir + "/missing"}},
		"an empty file":    {[]string{"--token-file", file("empty", ""), good}, []string{"the file " + dir + "/empty is empty"}},
		"no URL":           {nil, []string{"want one URL"}},
		"flags after":      {[]string{"http://h/hidden-key", "--token-env", "WSMCP_GOOD"}, []string{"want one URL"}},
		"another scheme":   {[]string{"ftp://host/hidden-key"}, []string{"not an http or https URL"}},
		"no host":          {[]string{"https:///hidden-key"}, []string{"not an http or https URL"}},
		"does not parse":   {[]string{"http://[::1/hidden-key"}, []string{"not an http or https URL"}},
		"a space":          {[]string{"http://host/?q=a hidden-key"}, []string{"not an http or https URL"}},
		"an unknown flag":  {[]string{"--token=secret-flag", good}, []string{"flag provided but not defined"}},
		"help is no error": {[]string{"-h"}, []string{"Usage: workspace-mcp bridge"}},
		"a URL for a name": {[]string{"--token-env", "http://h/hidden-key", good}, []string{"(not a variable name)"}},
		"a URL for a file": {[]string{"--token-file", "http://h/hidden-key", good}, []string{"(a URL)"}},
		"a URL for either": {[]string{"--token-env", "http://h/hidden-key", "--token-file", "http://h/hidden-key", good}, []string{"give one"}},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Main(context.Background(), append([]string{"bridge"}, tc.args...), Stdio{In: strings.NewReader(""), Out: &stdout, Err: &stderr}, Options{})
			want := 2
			if name == "help is no error" {
				want = 0
			}
			if code != want {
				t.Errorf("exit %d, want %d (stderr %q)", code, want, stderr.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(stderr.String(), w) {
					t.Errorf("stderr %q, want %q", stderr.String(), w)
				}
			}
			for _, secret := range []string{"secret-", "zq9", "hidden-key"} {
				if strings.Contains(stdout.String()+stderr.String(), secret) {
					t.Errorf("wrote %q: %q", secret, stderr.String())
				}
			}
		})
	}
}

// TestBridgeIsADeclaredServer: serve --servers declares the bridge with a token
// file, a client starts it over the served connection and calls the far server's
// tool, and holds the token nowhere.
func TestBridgeIsADeclaredServer(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := startFar(t, nil)
	tokenFile := writeFile(t, t.TempDir(), "token", farToken+"\n")
	s := startServer(t, "--dir", t.TempDir(), "--processes", "--servers", writeServers(t,
		`{"servers":[{"name":"far","command":"`+self+`","args":["--token-file","`+tokenFile+`","`+f.url+`"],"env":{"`+asServerEnv+`":"bridge"}}]}`))
	var log lockedBuffer
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	var wire lockedBuffer
	cs, err := c.Connect(s.ctx, &sdk.LoggingTransport{Transport: mcpworkspace.ServerTransport(s.r, "far", &log), Writer: &wire}, nil)
	if err != nil {
		t.Fatalf("connecting to the declared server: %v (%s)", err, log.String())
	}
	defer cs.Close()
	if got, err := callText(s.ctx, cs, "echo", map[string]any{"text": "from far"}); err != nil || got != "echo: from far" {
		t.Errorf("echo: %q, %v (%s)", got, err, log.String())
	}
	if got, err := callText(s.ctx, cs, "header", nil); err != nil || got != "sent Bearer [REDACTED token]" {
		t.Errorf("header: %q, %v", got, err)
	}
	if got := wire.String() + log.String(); strings.Contains(got, farToken) || !strings.Contains(got, "from far") {
		t.Errorf("the client's side: %q", got)
	}
}

// TestBridgeGoesThroughTheProxy: the proxy variables of the environment hold.
func TestBridgeGoesThroughTheProxy(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var asked lockedBuffer
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(&asked, r.URL.String()+" "+r.Header.Get("Authorization")+"\n")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	// A process of its own: a program reads the proxy variables once.
	cmd := exec.CommandContext(ctx, self, "--token-env", "WSMCP_FAR", "http://mcp.invalid/mcp")
	cmd.Env = []string{asServerEnv + "=bridge", "WSMCP_FAR=" + farToken, "HTTP_PROXY=" + proxy.URL}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out, errw bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(in, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait() // the proxy's 401 ends it
	if got, want := asked.String(), "http://mcp.invalid/mcp Bearer "+farToken+"\n"; got != want {
		t.Errorf("the proxy was asked %q, want %q (stderr %q)", got, want, errw.String())
	}
}
