package box

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

const testToken = "test-token"

// headerTransport adds headers to every request.
type headerTransport struct {
	h http.Header
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

// httpKit is a peer kit served over HTTP.
type httpKit struct {
	*peerKit
	ts *httptest.Server
	h  *connHandler
}

func newHTTPKit(t *testing.T, o HTTPOptions, edit func(*Options)) *httpKit {
	t.Helper()
	k := newPeerKit(t, edit)
	o.Token = testToken
	h := k.srv.HTTPHandler(o).(*connHandler)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &httpKit{peerKit: k, ts: ts, h: h}
}

// dial connects a client over HTTP, with the token and, when not empty, a redeem secret.
func (k *httpKit) dial(secret string) (*psession, error) {
	k.t.Helper()
	hdr := http.Header{"Authorization": {"Bearer " + testToken}}
	if secret != "" {
		hdr.Set(RedeemHeader, secret)
	}
	r, err := connect.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:   k.ts.URL,
		HTTPClient: &http.Client{Transport: headerTransport{hdr}},
	}, connect.ConnectOptions{Name: "client", Version: "test"})
	if err != nil {
		return nil, err
	}
	k.t.Cleanup(func() { r.Close() })
	s := &psession{cli: cli{t: k.t, r: r}}
	k.all = append(k.all, s)
	return s, nil
}

func (k *httpKit) mustDial(secret string) *psession {
	k.t.Helper()
	s, err := k.dial(secret)
	if err != nil {
		k.t.Fatal(err)
	}
	return s
}

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`

// post sends an initialize with headers, and answers the status and body.
func (k *httpKit) post(hdr map[string]string) (int, string) {
	k.t.Helper()
	req, err := http.NewRequest(http.MethodPost, k.ts.URL, strings.NewReader(initBody))
	if err != nil {
		k.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for n, v := range hdr {
		if n == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(n, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		k.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func authed(extra map[string]string) map[string]string {
	m := map[string]string{"Authorization": "Bearer " + testToken}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestTwoHTTPConnectionsMakeAndActOnPlacesOfTheirOwn(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	a, b := k.mustDial(""), k.mustDial("")
	var wg sync.WaitGroup
	for _, s := range []*psession{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, isErr := s.cli.do("make", `{}`); isErr {
				t.Error("make failed")
			}
		}()
	}
	wg.Wait()
	made, _, _ := k.m.recorded()
	if len(made) != 2 || made[0] == made[1] {
		t.Fatalf("the makers made %v: want two places", made)
	}
	if text, isErr := a.do("status", `{}`); isErr {
		t.Errorf("status: %q", text)
	}
}

func TestHTTPRefusesARequestWithoutTheToken(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	for name, hdr := range map[string]map[string]string{
		"none":  nil,
		"wrong": {"Authorization": "Bearer nope"},
		"basic": {"Authorization": "Basic " + testToken},
	} {
		if code, body := k.post(hdr); code != http.StatusUnauthorized || body != "" {
			t.Errorf("%s: %d %q, want a bare 401", name, code, body)
		}
	}
	if code, _ := k.post(authed(nil)); code != http.StatusOK {
		t.Errorf("with the token: %d", code)
	}
}

func TestHTTPRefusesWhatABrowserSends(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	for name, hdr := range map[string]map[string]string{
		"origin":     {"Origin": "http://evil.example"},
		"cross-site": {"Sec-Fetch-Site": "cross-site"},
		"host":       {"Host": "evil.example"},
	} {
		if code, _ := k.post(authed(hdr)); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, code)
		}
	}
	if code, _ := k.post(authed(map[string]string{"Sec-Fetch-Site": "same-origin"})); code != http.StatusOK {
		t.Errorf("same-origin: %d", code)
	}
}

func TestHTTPHoldsAtMostSoManySessions(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{Max: 1}, nil)
	first := k.mustDial("")
	if code, body := k.post(authed(nil)); code != http.StatusServiceUnavailable || body != tooManySessions+"\n" {
		t.Errorf("past the cap: %d %q", code, body)
	}
	if err := first.r.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the slot to free", func() bool {
		code, _ := k.post(authed(nil))
		return code == http.StatusOK
	})
}

func TestAnHTTPConnectionWithASecretIsTheDerivedPlace(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	parent := k.parent()
	d := k.derive(parent)
	if d.Connect != nil {
		t.Errorf("derive told where it connects, with no listener set: %+v", d.Connect)
	}
	child := k.mustDial(d.Secret)
	if v := k.views(parent)["p1"]; v.State != "working" {
		t.Errorf("the parent sees %+v, want working", v)
	}
	// make, derive, drop and sweep are refused; the place's own tools work.
	for tool, args := range map[string]string{
		"make": `{}`, "derive": `{}`, "drop": `{"handle":"p1"}`, "sweep": `{}`, "make2": `{"secret":"x"}`,
	} {
		name := strings.TrimSuffix(tool, "2")
		text, isErr := child.do(name, args)
		if !isErr {
			t.Errorf("%s was not refused: %q", name, text)
		}
		if name == "make" && !strings.Contains(text, "this connection was opened for a place") {
			t.Errorf("make said %q", text)
		}
	}
	if _, isErr := child.do("status", `{}`); isErr {
		t.Error("status refused in the child")
	}
	// The parent's session cannot reach the child's place: its tools act on its own.
	child.must("return", `{}`)
	if v := k.views(parent)["p1"]; v.State != "held" {
		t.Errorf("after the child returned: %+v", v)
	}
	k.noLeak(parent, []string{d.Secret}, true)
}

// A client may probe with a request that names no session (server/discover) before it
// initializes, carrying the same headers: the probe must not spend the secret.
func TestAProbeBeforeInitializeDoesNotSpendTheSecret(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	parent := k.parent()
	d := k.derive(parent)
	probe := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`
	req, err := http.NewRequest(http.MethodPost, k.ts.URL, strings.NewReader(probe))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(RedeemHeader, d.Secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		t.Fatalf("the probe was refused: %d", resp.StatusCode)
	}
	time.Sleep(100 * time.Millisecond) // a session the probe wrongly made would rest its place by now
	k.m.pmu.Lock()
	rested := len(k.m.rested)
	k.m.pmu.Unlock()
	if rested != 0 {
		t.Fatalf("the probe opened and rested the derived place (%d rests)", rested)
	}
	child := k.mustDial(d.Secret)
	if _, isErr := child.do("status", `{}`); isErr {
		t.Error("status refused in the child")
	}
	k.m.pmu.Lock()
	reopened := len(k.m.reopened)
	k.m.pmu.Unlock()
	if reopened != 0 {
		t.Errorf("the child reopened a place that was opened once (%d)", reopened)
	}
}

func (k *httpKit) postBody(body, secret string) int {
	k.t.Helper()
	req, err := http.NewRequest(http.MethodPost, k.ts.URL, strings.NewReader(body))
	if err != nil {
		k.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(RedeemHeader, secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		k.t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func TestOnlyASingleInitializeRedeemsAndTwoRacingOneSecretGiveOnePlace(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	parent := k.parent()
	d := k.derive(parent)
	for name, body := range map[string]string{
		"garbage":      `not json`,
		"batch":        `[` + initBody + `]`,
		"notification": `{"jsonrpc":"2.0","method":"initialize","params":{}}`,
		"other":        `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
	} {
		k.postBody(body, d.Secret)
		k.h.mu.Lock()
		live := k.h.live
		k.h.mu.Unlock()
		if live != 0 {
			t.Errorf("%s: made %d box sessions", name, live)
		}
	}
	time.Sleep(50 * time.Millisecond)
	k.m.pmu.Lock()
	rested, reopened := len(k.m.rested), len(k.m.reopened)
	k.m.pmu.Unlock()
	if rested != 0 || reopened != 0 {
		t.Fatalf("a request that was no initialize touched the place: %d rests, %d reopens", rested, reopened)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = k.postBody(initBody, d.Secret)
		}()
	}
	wg.Wait()
	ok, refused := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusForbidden:
			refused++
		}
	}
	if ok != 1 || refused != 1 {
		t.Errorf("two initializes with one secret gave %v, want one 200 and one 403", codes)
	}
	if v := k.views(parent)["p1"]; v.State != "working" {
		t.Errorf("the child is %+v, want working in one session", v)
	}
}

func TestAWrongSecretWaitsASecondAndNothingElseIsLimited(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	parent := k.parent()
	d := k.derive(parent)
	var mu sync.Mutex
	var slept []time.Duration
	k.h.sleep = func(_ context.Context, d time.Duration) {
		mu.Lock()
		slept = append(slept, d)
		mu.Unlock()
	}
	for i := 0; i < 20; i++ {
		code, body := k.post(authed(map[string]string{RedeemHeader: "wrong"}))
		if code != http.StatusForbidden || body != secretOpens+"\n" {
			t.Fatalf("attempt %d: %d %q", i, code, body)
		}
	}
	mu.Lock()
	n := len(slept)
	for _, d := range slept {
		if d != time.Second {
			t.Errorf("a wrong secret waited %v, want 1s", d)
		}
	}
	mu.Unlock()
	if n != 20 {
		t.Errorf("%d waits for 20 wrong secrets", n)
	}
	// The right one opens its place at once: no wait, no block.
	if code, _ := k.post(authed(map[string]string{RedeemHeader: d.Secret})); code != http.StatusOK {
		t.Errorf("the right secret after 20 wrong: %d, want 200", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(slept) != 20 {
		t.Errorf("the right secret waited (%d waits)", len(slept))
	}
}

func TestEndingTheHTTPSessionSettlesTheSessionsPlace(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	own := k.mustDial("")
	own.must("make", `{}`)
	parent := k.parent()
	d := k.derive(parent)
	child := k.mustDial(d.Secret)
	// The client's close is the session's DELETE.
	if err := child.r.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the child to rest", func() bool { return k.views(parent)["p1"].State == "resting" })
	if err := own.r.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the place to be returned", func() bool {
		_, returned, _ := k.m.recorded()
		return len(returned) == 1
	})
}

func TestAnIdleHTTPSessionEndsLikeAHangUp(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{Idle: 300 * time.Millisecond}, nil)
	s := k.mustDial("")
	s.must("make", `{}`)
	eventually(t, "the idle session's place to be returned", func() bool {
		_, returned, _ := k.m.recorded()
		return len(returned) == 1
	})
}

func TestClosingTheServerEndsEveryHTTPSession(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	for i := 0; i < 2; i++ {
		k.mustDial("").must("make", `{}`)
	}
	if err := closeWithin(t, k.srv); err != nil {
		t.Fatal(err)
	}
	if _, returned, _ := k.m.recorded(); len(returned) != 2 {
		t.Errorf("returned %v, want both places", returned)
	}
	if code, _ := k.post(authed(nil)); code != http.StatusServiceUnavailable {
		t.Errorf("a new connection after the close: %d, want 503", code)
	}
}

// A close with live sessions of every kind returns, and settles each place: the
// connections' own are returned, a redeemed child's rests, and the parent that holds
// work is left (not returned), as a hang-up leaves it.
func TestClosingTheServerSettlesEveryLiveSessionKind(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	k.mustDial("").must("make", `{}`)
	k.mustDial("").must("make", `{}`)
	parent := k.parent()
	d := k.derive(parent)
	child := k.mustDial(d.Secret)
	if _, isErr := child.do("status", `{}`); isErr {
		t.Fatal("status refused in the child")
	}
	if err := closeWithin(t, k.srv); err != nil && !strings.Contains(err.Error(), "was left") {
		t.Fatalf("close: %v", err)
	}
	_, returned, _ := k.m.recorded()
	if len(returned) < 2 {
		t.Errorf("returned %v, want at least the two connections' places", returned)
	}
	k.m.pmu.Lock()
	rested := len(k.m.rested)
	k.m.pmu.Unlock()
	if rested != 1 {
		t.Errorf("%d places rested, want the child's", rested)
	}
	if n := k.srv.UnbroughtPeers(); n != 1 {
		t.Errorf("UnbroughtPeers = %d, want the one child", n)
	}
}

func TestDeriveTellsWhereTheServerListensAndNeverTheToken(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	k.srv.SetConnect(&ConnectInfo{URL: "http://127.0.0.1:1/", TokenFile: "/tmp/tok"})
	parent := k.parent()
	d := k.derive(parent)
	if d.Connect == nil || d.Connect.URL != "http://127.0.0.1:1/" || d.Connect.TokenFile != "/tmp/tok" {
		t.Errorf("connect: %+v", d.Connect)
	}
	for _, text := range parent.told {
		if strings.Contains(text, testToken) {
			t.Errorf("the token is told: %q", text)
		}
	}
}

func TestEveryMethodWithoutTheRightTokenIs401AndHostsAreChecked(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		for name, auth := range map[string]string{"none": "", "wrong": "Bearer nope"} {
			req, _ := http.NewRequest(method, k.ts.URL, strings.NewReader(initBody))
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s with %s token: %d, want 401", method, name, resp.StatusCode)
			}
		}
	}
	if code, _ := k.post(authed(map[string]string{"Host": "evil.example"})); code != http.StatusForbidden {
		t.Errorf("a foreign Host with the token: %d, want 403", code)
	}
}

func TestAnUnknownSessionIdIs404AndMakesNoSession(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(method, k.ts.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Mcp-Session-Id", "no-such-session")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", method, resp.StatusCode)
		}
	}
	k.h.mu.Lock()
	live := k.h.live
	k.h.mu.Unlock()
	if live != 0 {
		t.Errorf("%d sessions made", live)
	}
}
