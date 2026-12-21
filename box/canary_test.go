package box

// The canary: a scenario run with KNOWN tokens (a listener's and several places'), recorded at
// the transport and at the HTTP handler so that nothing the server emits can be missed by a hand
// list, and then scanned for the tokens and for every form of their hashes. A later tool that
// returns a token, a statement that names one or an error that echoes one fails here. The one
// place a verifier is legitimately stored, the kept-peers file, is asserted to hold exactly the
// hash of the live token and nothing else.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// Known credentials, each with a marker no other text of the server can hold.
const (
	canaryListener = "CANARY-LISTENER-TOKEN-5f1c9d7a3b8e4026a1d0c7e9b2f4a681"
	canaryP1       = "CANARY-PLACE-TOKEN-ONE-0a9b8c7d6e5f40312a3b4c5d6e7f8091"
	canaryP2       = "CANARY-PLACE-TOKEN-TWO-1b0c9d8e7f6a51423b4c5d6e7f8a9102"
	canaryP2b      = "CANARY-PLACE-TOKEN-TWO-REISSUED-2c1d0e9f8a7b62534c5d6e7f8a9b0213"
)

// canary records what a server emits, by stream, and scans it.
type canary struct {
	t       *testing.T
	mu      sync.Mutex
	streams []canaryStream
	called  map[string]int // the tools the scenario called, by name, as the server read the calls
}

// noteCall counts a tools/call of the named tool.
func (c *canary) noteCall(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.called == nil {
		c.called = map[string]int{}
	}
	c.called[name]++
}

// noteRequest reads the tool a JSON-RPC request body calls, if it is a tools/call (or a batch).
func (c *canary) noteRequest(body []byte) {
	var one struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	read := func(m struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}) {
		if m.Method != "tools/call" {
			return
		}
		var p struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(m.Params, &p) == nil && p.Name != "" {
			c.noteCall(p.Name)
		}
	}
	if json.Unmarshal(body, &one) == nil {
		read(one)
	}
}

type canaryStream struct {
	name string
	data []byte
}

func newCanary(t *testing.T) *canary { return &canary{t: t} }

func (c *canary) record(name string, b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.streams = append(c.streams, canaryStream{name, bytes.Clone(b)})
}

// needle is a form a credential could take in an output.
type needle struct{ what, text string }

// formsOf are the forms of one credential: itself, in base64 (both alphabets), and its SHA-256
// as hex (either case) and in base64.
func formsOf(label, token string) []needle {
	sum := sha256.Sum256([]byte(token))
	hexed := hex.EncodeToString(sum[:])
	return []needle{
		{label + " (raw)", token},
		{label + " (base64)", base64.StdEncoding.EncodeToString([]byte(token))},
		{label + " (base64url)", base64.RawURLEncoding.EncodeToString([]byte(token))},
		{label + " (hash, hex)", hexed},
		{label + " (hash, HEX)", strings.ToUpper(hexed)},
		{label + " (hash, base64)", base64.StdEncoding.EncodeToString(sum[:])},
		{label + " (hash, base64url)", base64.RawURLEncoding.EncodeToString(sum[:])},
	}
}

func canaryNeedles() []needle {
	var out []needle
	for label, tok := range map[string]string{"listener token": canaryListener, "place token one": canaryP1, "place token two": canaryP2, "place token two, reissued": canaryP2b} {
		out = append(out, formsOf(label, tok)...)
	}
	return out
}

// scan fails the test for each needle in any stream (not in skip, a stream name that is
// allowed to hold the hex hash of the live tokens in allowHash).
func (c *canary) scan(allowHash ...string) {
	c.t.Helper()
	if len(c.findings(allowHash...)) == 0 && c.bytesIn("") == 0 {
		c.t.Fatal("the canary recorded nothing")
	}
	for _, f := range c.findings(allowHash...) {
		c.t.Error(f)
	}
}

// findings are the needles found in the streams, one line each.
func (c *canary) findings(allowHash ...string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, s := range c.streams {
		for _, n := range canaryNeedles() {
			if slices.Contains(allowHash, n.text) && strings.HasPrefix(s.name, "file:") {
				continue
			}
			if bytes.Contains(s.data, []byte(n.text)) {
				out = append(out, fmt.Sprintf("%s is in %s: %.300s", n.what, s.name, s.data))
			}
		}
	}
	return out
}

// bytesIn is the number of bytes recorded, for a test to say its scenario was not empty.
func (c *canary) bytesIn(prefix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.streams {
		if strings.HasPrefix(s.name, prefix) {
			n += len(s.data)
		}
	}
	return n
}

// --- recording ---

// recTransport records each message the server writes (what it emits: results, notifications,
// progress, task states, instructions, the offering).
type recTransport struct {
	sdk.Transport
	c    *canary
	name string
}

func (t recTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return recConn{Connection: conn, c: t.c, name: t.name}, nil
}

type recConn struct {
	sdk.Connection
	c    *canary
	name string
}

func (r recConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := r.Connection.Read(ctx)
	if err == nil && msg != nil {
		if b, eerr := jsonrpc.EncodeMessage(msg); eerr == nil {
			r.c.noteRequest(b)
		}
	}
	return msg, err
}

func (r recConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if b, err := jsonrpc.EncodeMessage(msg); err == nil {
		r.c.record("message: "+r.name, b)
	}
	return r.Connection.Write(ctx, msg)
}

// recHandler records every response of the HTTP handler: status, headers and body, as they
// are written (a stream's events as they come).
type recHandler struct {
	next http.Handler
	c    *canary
}

func (h recHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.Body != nil {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.c.noteRequest(body)
	}
	rw := &recWriter{ResponseWriter: w, c: h.c, name: fmt.Sprintf("http: %s %s", r.Method, r.URL.Path)}
	h.next.ServeHTTP(rw, r)
	rw.head(http.StatusOK)
}

type recWriter struct {
	http.ResponseWriter
	c    *canary
	name string
	once sync.Once
}

func (w *recWriter) head(code int) {
	w.once.Do(func() {
		var b bytes.Buffer
		fmt.Fprintf(&b, "%d\n", code)
		for k, v := range w.ResponseWriter.Header() {
			fmt.Fprintf(&b, "%s: %s\n", k, strings.Join(v, ","))
		}
		w.c.record(w.name+" headers", b.Bytes())
	})
}

func (w *recWriter) WriteHeader(code int) {
	w.head(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *recWriter) Write(p []byte) (int, error) {
	w.head(http.StatusOK)
	w.c.record(w.name+" body", p)
	return w.ResponseWriter.Write(p)
}

func (w *recWriter) Flush() {
	w.head(http.StatusOK)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *recWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// --- the doors: the two ways a client reaches the server ---

// door opens sessions of the kit's current server, recorded.
type door interface {
	// parent is a session of the listener's principal, asking for sets.
	parent(sets []string) *psession
	// child is the session the place token opens, or the error that says it opens nothing.
	child(token string, sets []string) (*psession, error)
	// restarted tells the door the kit's server is a new one.
	restarted()
	// extras are what only this door can do (HTTP's raw requests and its cap).
	extras(parent *psession)
	// old is a bare MCP client that says nothing of the ask (an older client), with the
	// listener's principal.
	old() *sdk.ClientSession
}

type inProcDoor struct {
	k *procKit
	c *canary
}

func (d *inProcDoor) client(ct sdk.Transport, sets []string) *psession {
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "client", Version: "test", Sets: sets})
	if err != nil {
		d.k.t.Fatal(err)
	}
	d.k.t.Cleanup(func() { r.Close() })
	return &psession{cli: cli{t: d.k.t, r: r}}
}

func (d *inProcDoor) parent(sets []string) *psession {
	st, ct := sdk.NewInMemoryTransports()
	if _, err := d.k.srv.Connect(context.Background(), recTransport{st, d.c, "parent"}); err != nil {
		d.k.t.Fatal(err)
	}
	return d.client(ct, sets)
}

func (d *inProcDoor) child(token string, sets []string) (*psession, error) {
	st, ct := sdk.NewInMemoryTransports()
	if _, err := d.k.srv.ConnectDerived(context.Background(), recTransport{st, d.c, "child"}, token); err != nil {
		d.c.record("error: ConnectDerived", []byte(err.Error()))
		return nil, err
	}
	return d.client(ct, sets), nil
}

func (d *inProcDoor) restarted()       {}
func (d *inProcDoor) extras(*psession) {}

func (d *inProcDoor) old() *sdk.ClientSession {
	st, ct := sdk.NewInMemoryTransports()
	if _, err := d.k.srv.Connect(context.Background(), recTransport{st, d.c, "old"}); err != nil {
		d.k.t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "old", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		d.k.t.Fatal(err)
	}
	d.k.t.Cleanup(func() { cs.Close() })
	return cs
}

type httpDoor struct {
	k  *procKit
	c  *canary
	ts *httptest.Server
	h  *connHandler
}

func newHTTPDoor(k *procKit, c *canary) *httpDoor {
	d := &httpDoor{k: k, c: c}
	d.restarted()
	return d
}

func (d *httpDoor) restarted() {
	if d.ts != nil {
		d.ts.Close()
	}
	d.h = d.k.srv.HTTPHandler(HTTPOptions{Token: canaryListener}).(*connHandler)
	d.h.wrongDelay = time.Millisecond
	d.ts = httptest.NewServer(recHandler{d.h, d.c})
	d.k.t.Cleanup(d.ts.Close)
}

func (d *httpDoor) dial(bearer string, sets []string) (*psession, error) {
	hdr := http.Header{"Authorization": {"Bearer " + bearer}}
	r, err := connect.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:   d.ts.URL,
		HTTPClient: &http.Client{Transport: headerTransport{hdr}},
	}, connect.ConnectOptions{Name: "client", Version: "test", Sets: sets})
	if err != nil {
		return nil, err
	}
	d.k.t.Cleanup(func() { r.Close() })
	return &psession{cli: cli{t: d.k.t, r: r}}, nil
}

func (d *httpDoor) parent(sets []string) *psession {
	p, err := d.dial(canaryListener, sets)
	if err != nil {
		d.k.t.Fatal(err)
	}
	return p
}

func (d *httpDoor) old() *sdk.ClientSession {
	hdr := http.Header{"Authorization": {"Bearer " + canaryListener}}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "old", Version: "1"}, nil).Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:   d.ts.URL,
		HTTPClient: &http.Client{Transport: headerTransport{hdr}},
	}, nil)
	if err != nil {
		d.k.t.Fatal(err)
	}
	d.k.t.Cleanup(func() { cs.Close() })
	return cs
}

func (d *httpDoor) child(token string, sets []string) (*psession, error) { return d.dial(token, sets) }

// extras sends the raw requests whose answers (200, 401, 403, 429, the probe path) are
// recorded by the handler.
func (d *httpDoor) extras(parent *psession) {
	t := d.k.t
	hk := &httpKit{peerKit: d.k.peerKit, ts: d.ts, h: d.h}
	probe := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`
	for _, bearer := range []string{"", "not-a-token", canaryP2, canaryP1 + "x"} {
		for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			hk.rawRequest(m, bearer, "", initBody)
		}
		hk.rawRequest(http.MethodPost, bearer, "", probe)
	}
	// A session refuses a bearer it was not opened with (403), the probe with the right one is served.
	id := hk.initSession(canaryListener)
	hk.rawRequest(http.MethodPost, canaryP2b, id, listBody)
	hk.rawRequest(http.MethodPost, canaryListener, id, listBody)
	hk.rawRequest(http.MethodPost, canaryListener, "", probe)
	// The cap: eight unknown bearers waiting, the ninth is answered 429.
	entered := make(chan struct{}, 16)
	release := make(chan struct{})
	d.h.sleep = func(ctx context.Context, _ time.Duration) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	var wg sync.WaitGroup
	for range maxWrongPending {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hk.rawRequest(http.MethodGet, "unknown-waiting", "", "")
		}()
	}
	for range maxWrongPending {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the unknown bearers did not wait")
		}
	}
	if code, _, _ := hk.rawRequest(http.MethodGet, "unknown-ninth", "", ""); code != http.StatusTooManyRequests {
		t.Errorf("the ninth unknown bearer: %d", code)
	}
	close(release)
	wg.Wait()
	d.h.sleep = sleepCtx
}

// --- the scenario ---

// canarySvc is the peer-and-check maker with services: the three service tools are offered.
type canarySvc struct{ *peerCheck }

func (m canarySvc) Services(context.Context, string) ([]workspace.ServiceStatus, error) {
	return []workspace.ServiceStatus{{Name: "db"}}, nil
}

func (m canarySvc) ServiceLogs(_ context.Context, _, name string, _ workspace.ServiceLogOptions) (workspace.ServiceLog, error) {
	return workspace.ServiceLog{Text: "line of " + name + "\n"}, nil
}

func (m canarySvc) RestartService(_ context.Context, _, name string) (workspace.ServiceStatus, error) {
	return workspace.ServiceStatus{Name: name}, nil
}

// withCanaryServices gives a kit's options a maker that runs services and a reader that names one.
func withCanaryServices(o *Options) {
	o.Maker = canarySvc{o.Maker.(*peerCheck)}
	o.Services = Services{
		Read: func(context.Context, workspace.MakeMode) ([]workspace.Service, []string, error) {
			return []workspace.Service{{Name: "db", Image: "postgres:16"}}, nil, nil
		},
		Caps: workspace.ServiceCaps{MaxServices: 8, Images: []string{"postgres:*"}},
	}
}

// canaryKit is a persistent kit whose parent's place has a Go module (so the check tools are
// offered), with the canary hooked to the server's error sink.
func newCanaryKit(t *testing.T, c *canary) *procKit {
	t.Helper()
	pk := &persistentKit{}
	var op *Options
	pl := newPlaceKitWith(t, goModule(), func(o *Options) {
		o.Allow.Persistent = true
		o.StateDir = t.TempDir()
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
			pk.mu.Lock()
			defer pk.mu.Unlock()
			if pk.stored != nil {
				return *pk.stored, true, nil
			}
			return workspace.Made{}, false, nil
		}
		o.OnError = func(ref string, err error) { c.record("OnError", []byte(ref+": "+err.Error())) }
		withCanaryServices(o)
		op = o
	})
	pk.peerKit = pl.peerKit
	return &procKit{persistentKit: pk, opts: *op, state: op.StateDir}
}

// store keeps the persistent place the first make made, as persistentKit.parent does, so a
// new server finds it again.
func (k *procKit) store() {
	k.t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	made, _, _ := k.m.recorded()
	made0 := workspace.Made{ID: made[0], Workdir: k.m.dir, Place: fakePlace(), Persistent: true}
	k.stored = &made0
}

// canaryNotCalled lists a listed tool the scenario does not call, with the reason. None today.
var canaryNotCalled = map[string]string{}

func derivedWith(t *testing.T, p *psession, token string) string {
	t.Helper()
	return p.must("derive", `{"verifier":"`+verifierOf(token)+`"}`)
}

// task is a client of the same session that takes tasks, so that a call's task states, progress
// and notifications are on the wire too.
func task(p *psession) *psession {
	return &psession{cli: cli{t: p.t, r: p.r, tasks: true}}
}

func TestCanaryNoTokenNorHashOfOneIsEmittedOrStoredButTheVerifierInTheKeptFile(t *testing.T) {
	for _, mode := range []string{"in process", "over HTTP"} {
		for _, asking := range []bool{true, false} {
			name := fmt.Sprintf("%s, %s", mode, map[bool]string{true: "asking for the harness sets", false: "asking for nothing"}[asking])
			t.Run(name, func(t *testing.T) {
				c := newCanary(t)
				k := newCanaryKit(t, c)
				var d door
				if mode == "over HTTP" {
					d = newHTTPDoor(k, c)
				} else {
					d = &inProcDoor{k: k, c: c}
				}
				var sets []string
				if asking {
					sets = askHarness
				}
				runCanaryScenario(t, k, c, d, sets, asking)
			})
		}
	}
}

func runCanaryScenario(t *testing.T, k *procKit, c *canary, d door, sets []string, asking bool) {
	t.Helper()
	ctx := bounded(t)
	_ = ctx
	a := d.parent(sets)
	a.must("make", `{"persistent":true}`)
	k.store()
	if p, err := a.r.Place(bounded(t)); err != nil || p == nil {
		t.Fatalf("the statement: %v, %v", p, err)
	}
	calls := func(p *psession) {
		for _, tc := range []struct{ tool, args string }{
			{"status", `{}`}, {"discards", `{}`}, {"derived", `{}`},
			{"check_status", `{}`}, {"check_output", `{"run":99,"step":"run","command":0}`},
			{"read", `{"path":"no-such-file.txt"}`}, // a failing call
			{"drop", `{"handle":"p9"}`},             // an unknown handle
			{"ls", `{}`}, {"glob", `{"pattern":"*"}`}, {"grep", `{"pattern":"x"}`},
			{"bash", `{"command":"echo hi"}`}, {"background", `{"action":"list"}`},
			{"edit", `{"path":"w.txt","old_string":"a","new_string":"b"}`},
			{"fetch", `{"ecosystem":"go"}`},
			{"services", `{}`}, {"service_logs", `{"name":"db"}`}, {"service_restart", `{"name":"db"}`},
			{"bring", `{"handle":"p9"}`},
		} {
			p.do(tc.tool, tc.args)
		}
	}
	calls(a)
	listed := listedNames(t, a.r)
	// A second session makes a place and abandons it, so that abandon is in the scenario.
	x := d.parent(sets)
	x.must("make", `{}`)
	x.do("abandon", `{}`)
	// An older client, and a hidden or unknown tool called through it: the server's refusal.
	oc := d.old()
	for _, tool := range []string{"derive", "reissue", "sweep", "no_such_tool"} {
		oc.CallTool(bounded(t), &sdk.CallToolParams{Name: tool, Arguments: map[string]any{"verifier": verifierOf(canaryP2)}})
	}
	if asking {
		a.do("sweep", `{}`)
		a.do("derive", `{"verifier":"abc"}`) // a refused call
		derivedWith(t, a, canaryP1)
		c1, err := d.child(canaryP1, sets)
		if err != nil {
			t.Fatalf("the first place's token: %v", err)
		}
		c1.must("write", `{"path":"w.txt","content":"work of the first"}`)
		c1.must("read", `{"path":"w.txt"}`)
		calls(c1)
		ct := task(c1)
		ct.do("check", `{"name":"go-vet"}`)
		ct.do("return", `{}`)
		c1.r.Close()
		a.must("derived", `{}`)
		a.must("bring", `{"handle":"p1"}`)

		// The second place: used, left resting, reissued; the old token opens nothing.
		derivedWith(t, a, canaryP2)
		c2, err := d.child(canaryP2, sets)
		if err != nil {
			t.Fatalf("the second place's token: %v", err)
		}
		c2.must("write", `{"path":"w2.txt","content":"work of the second"}`)
		c2.r.Close()
		eventually(t, "the second place to rest", func() bool { return k.views(a)["p2"].State == "resting" })
		a.must("reissue", reissueArgsFor("p2", verifierOf(canaryP2b)))
		if _, err := d.child(canaryP2, sets); err == nil {
			t.Error("the old token of a reissued place opened it")
		}
		c2b, err := d.child(canaryP2b, sets)
		if err != nil {
			t.Fatalf("the reissued token: %v", err)
		}
		c2b.must("read", `{"path":"w2.txt"}`)
		c2b.r.Close()
		eventually(t, "the second place to rest again", func() bool { return k.views(a)["p2"].State == "resting" })
		// A refused reissue, a refused derive and a gone place.
		a.do("reissue", reissueArgsFor("p1", verifierOf(canaryP2b)))
		a.do("derive", `{"verifier":"`+verifierOf(canaryP2b)+`"}`)
		a.do("drop", `{"handle":"p1"}`)
	}
	d.extras(a)

	// While the place is kept, the file holds exactly the live verifier.
	if asking {
		peers := snapshotFiles(k, c, "before the close")
		if !strings.Contains(string(peers), hex.EncodeToString(sha256Of(canaryP2b))) {
			t.Errorf("the kept-peers file lacks the live verifier: %s", peers)
		}
		for _, old := range []string{canaryP1, canaryP2} {
			if strings.Contains(string(peers), hex.EncodeToString(sha256Of(old))) {
				t.Errorf("the kept-peers file still holds a verifier that was replaced or brought: %s", peers)
			}
		}
	}
	// The persistent parent is closed and a new server over the same files restores it.
	k.close(a)
	k.restart()
	d.restarted()
	b := d.parent(sets)
	b.must("make", `{"persistent":true}`)
	calls(b)
	if asking {
		if v := k.views(b)["p2"]; v.State != "resting" {
			t.Fatalf("the restored place: %+v", v)
		}
		if _, err := d.child(canaryP2, sets); err == nil {
			t.Error("the old token opens a restored place")
		}
		c, err := d.child(canaryP2b, sets)
		if err != nil {
			t.Fatalf("the reissued token after a restore: %v", err)
		}
		if got := c.must("read", `{"path":"w2.txt"}`); !strings.Contains(got, "work of the second") {
			t.Errorf("the restored place's work: %q", got)
		}
		task(c).do("return", `{}`)
		c.r.Close()
		b.must("bring", `{"handle":"p2"}`)
	}
	d.extras(b)

	// What the server holds on the host: only the kept-peers file may hold a verifier, the live
	// one's hash, and nothing there is a token.
	live := []string{}
	snapshotFiles(k, c, "end")
	if asking {
		// The record exists only while a place is not brought: p2 was brought, so the file may
		// be gone; before the restart it held p2's reissued hash. Assert it at that point too
		// (in the kept-peers tests), and here only that no token is in what is left.
		live = append(live, hex.EncodeToString(sha256Of(canaryP2b)))
	}
	if err := closeWithin(t, k.srv); err != nil {
		c.record("close error", []byte(err.Error()))
	}
	if asking {
		// Every tool the box lists to an asking session was called at least once: a new tool
		// fails here until the scenario calls it (or the exclusion table says why not).
		c.mu.Lock()
		for _, name := range listed {
			if c.called[name] == 0 && canaryNotCalled[name] == "" {
				t.Errorf("the tool %s is listed to an asking session and the canary scenario never called it", name)
			}
		}
		c.mu.Unlock()
	}
	if c.bytesIn("message: parent")+c.bytesIn("http: ") == 0 || c.bytesIn("message: old")+c.bytesIn("http: ") == 0 {
		t.Fatal("the canary saw no message of the parent's or the older client's session")
	}
	c.scan(live...)
}

// snapshotFiles records every file of the box's state directory as a stream and answers the
// kept-peers file's bytes (nil when there is none).
func snapshotFiles(k *procKit, c *canary, when string) []byte {
	var peers []byte
	filepath.WalkDir(k.state, func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		c.record("file:"+when+":"+strings.TrimPrefix(path, k.state), raw)
		if strings.HasSuffix(path, ".peers.json") {
			peers = raw
		}
		return nil
	})
	return peers
}

func sha256Of(token string) []byte {
	s := sha256.Sum256([]byte(token))
	return s[:]
}

// The verifier is stored where it must be: while a place is kept, the kept-peers file holds the
// hash of the live token, in the file and nowhere else, and never a token.
func TestCanaryTheKeptPeersFileHoldsTheLiveHashAndNoToken(t *testing.T) {
	c := newCanary(t)
	k := newCanaryKit(t, c)
	d := &inProcDoor{k: k, c: c}
	a := d.parent(askHarness)
	a.must("make", `{"persistent":true}`)
	k.store()
	derivedWith(t, a, canaryP2)
	c2, err := d.child(canaryP2, askHarness)
	if err != nil {
		t.Fatal(err)
	}
	c2.must("write", `{"path":"w2.txt","content":"x"}`)
	c2.r.Close()
	eventually(t, "the place to rest", func() bool { return k.views(a)["p1"].State == "resting" })
	a.must("reissue", reissueArgsFor("p1", verifierOf(canaryP2b)))
	raw, err := os.ReadFile(k.peersFile())
	if err != nil {
		t.Fatal(err)
	}
	liveHash := hex.EncodeToString(sha256Of(canaryP2b))
	if !strings.Contains(string(raw), liveHash) {
		t.Errorf("the kept-peers file lacks the live verifier: %s", raw)
	}
	for _, n := range canaryNeedles() {
		if n.text == liveHash {
			continue
		}
		if bytes.Contains(raw, []byte(n.text)) {
			t.Errorf("%s is in the kept-peers file: %s", n.what, raw)
		}
	}
	// Everywhere else on the host, not even the verifier.
	filepath.WalkDir(k.state, func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() || strings.HasSuffix(path, ".peers.json") {
			return nil
		}
		other, _ := os.ReadFile(path)
		for _, n := range canaryNeedles() {
			if bytes.Contains(other, []byte(n.text)) {
				t.Errorf("%s is in %s", n.what, path)
			}
		}
		return nil
	})
}

// The scan itself: a token in any form, in any stream, is found, and the live hash is allowed
// only in a file.
func TestCanaryTheScanFindsEveryFormOfACredential(t *testing.T) {
	for _, n := range canaryNeedles() {
		c := newCanary(t)
		c.record("message: parent", []byte("x "+n.text+" y"))
		if len(c.findings()) == 0 {
			t.Errorf("%s was not found", n.what)
		}
	}
	live := hex.EncodeToString(sha256Of(canaryP2b))
	c := newCanary(t)
	c.record("file:/box-kept/p.peers.json", []byte(live))
	if got := c.findings(live); len(got) != 0 {
		t.Errorf("the live hash in a file was refused: %v", got)
	}
	c.record("message: parent", []byte(live))
	if got := c.findings(live); len(got) == 0 {
		t.Error("the live hash in a message was allowed")
	}
}
