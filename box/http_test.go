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

	workspace "github.com/ChristopherDavenport/agentworkspace"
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

// httpKit is a places kit served over HTTP.
type httpKit struct {
	*placesKit
	ts *httptest.Server
	h  *connHandler
	// noStream makes dial's clients open no standalone GET event stream.
	noStream bool
}

func newHTTPKit(t *testing.T, o HTTPOptions, edit func(*Options)) *httpKit {
	t.Helper()
	k := newPlacesKit(t, edit)
	o.Token = testToken
	h := k.srv.HTTPHandler(o).(*connHandler)
	h.wrongDelay = time.Millisecond // tests do not wait whole seconds
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &httpKit{placesKit: k, ts: ts, h: h}
}

// dial connects a client over HTTP, with the listener's token.
func (k *httpKit) dial() (cli, error) {
	k.t.Helper()
	r, err := connect.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:             k.ts.URL,
		HTTPClient:           &http.Client{Transport: headerTransport{http.Header{"Authorization": {"Bearer " + testToken}}}},
		DisableStandaloneSSE: k.noStream,
	}, connect.ConnectOptions{Name: "client", Version: "test", Sets: askHarness})
	if err != nil {
		return cli{}, err
	}
	k.t.Cleanup(func() { r.Close() })
	return cli{t: k.t, r: r}, nil
}

func (k *httpKit) mustDial() cli {
	k.t.Helper()
	c, err := k.dial()
	if err != nil {
		k.t.Fatal(err)
	}
	return c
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
	a, b := k.mustDial(), k.mustDial()
	var wg sync.WaitGroup
	for _, c := range []cli{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, isErr := c.do("make", `{}`); isErr {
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
	first := k.mustDial()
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

func (k *httpKit) postBody(body, token string) int {
	k.t.Helper()
	req, err := http.NewRequest(http.MethodPost, k.ts.URL, strings.NewReader(body))
	if err != nil {
		k.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		k.t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func TestOnlyASingleInitializeOpensASession(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	for name, body := range map[string]string{
		"garbage":      `not json`,
		"batch":        `[` + initBody + `]`,
		"notification": `{"jsonrpc":"2.0","method":"initialize","params":{}}`,
		"probe":        `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`,
		"other":        `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
	} {
		k.postBody(body, testToken)
		k.h.mu.Lock()
		live := k.h.live
		k.h.mu.Unlock()
		if live != 0 {
			t.Errorf("%s: made %d box sessions", name, live)
		}
	}
}

func TestEndingTheHTTPSessionSettlesTheSessionsPlace(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	own := k.mustDial()
	id := got(t, own, "make", `{}`)
	child := k.mustDial()
	derived := got(t, child, "derive", `{"from":"`+id+`"}`)
	// The client's close is the session's DELETE.
	if err := child.r.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the derived place to rest", func() bool { return k.state(derived) == workspace.StateResting })
	if err := own.r.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the place to be returned", func() bool {
		_, returned, _ := k.m.recorded()
		return len(returned) == 1
	})
}

func TestClosingTheServerEndsEveryHTTPSession(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	id := got(t, k.mustDial(), "make", `{}`)
	k.mustDial().must("make", `{}`)
	derived := got(t, k.mustDial(), "derive", `{"from":"`+id+`"}`)
	if err := closeWithin(t, k.srv); err != nil {
		t.Fatal(err)
	}
	if _, returned, _ := k.m.recorded(); len(returned) != 2 {
		t.Errorf("returned %v, want both made places", returned)
	}
	if k.state(derived) != workspace.StateResting {
		t.Errorf("the derived place is %s, want resting", k.state(derived))
	}
	if code, _ := k.post(authed(nil)); code != http.StatusServiceUnavailable {
		t.Errorf("a new connection after the close: %d, want 503", code)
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
