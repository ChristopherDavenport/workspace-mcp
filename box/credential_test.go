package box

// The place's credential: the holder mints a token and derive is given only its
// verifier; the bearer of a connection names its principal and binds its session.

import (
	"os"

	"context"
	"encoding/json"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// rawRequest sends one request to the handler with bearer and, when not empty, the
// session id; it answers the status, the body and the session id the response gives.
func (k *httpKit) rawRequest(method, bearer, session, body string) (int, string, string) {
	k.t.Helper()
	req, err := http.NewRequest(method, k.ts.URL, strings.NewReader(body))
	if err != nil {
		k.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if session != "" {
		req.Header.Set(sessionHeader, session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		k.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header.Get(sessionHeader)
}

// initSession initializes a session with bearer and answers its id.
func (k *httpKit) initSession(bearer string) string {
	k.t.Helper()
	code, body, id := k.rawRequest(http.MethodPost, bearer, "", initBody)
	if code != http.StatusOK || id == "" {
		k.t.Fatalf("initialize with a bearer: %d %q", code, body)
	}
	return id
}

const listBody = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`

func TestAPlaceTokenOpensItsPlaceAndNoOther(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	parent := k.parent()
	d1 := k.derive(parent)
	d2 := k.derive(parent)
	// The listener's token is a parent's: it does not open a child's place, whatever
	// it is asked.
	if text, isErr := k.tryOpen(testToken); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the listener's token in process: %q, %v", text, isErr)
	}
	own := k.mustDial("")
	own.must("make", `{}`)
	for h, v := range k.views(parent) {
		if v.State != "offered" {
			t.Errorf("%s is %+v after a session with the listener's token", h, v)
		}
	}
	// The first place's token opens the first place.
	child := k.mustDial(d1.Secret)
	views := k.views(parent)
	if views["p1"].State != "working" || views["p2"].State != "offered" {
		t.Errorf("after d1's token: %+v", views)
	}
	if _, isErr := child.do("status", `{}`); isErr {
		t.Error("status refused in the child")
	}
	// Nothing makes d2's token open d1's place or the reverse: d1 is held by a session.
	if text, isErr := k.tryOpen(d1.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the token of a place in use: %q, %v", text, isErr)
	}
	k.mustDial(d2.Secret)
	if v := k.views(parent); v["p1"].State != "working" || v["p2"].State != "working" {
		t.Errorf("after both: %+v", v)
	}
	// A token that is the hash, or a prefix, of one is no token.
	for name, tok := range map[string]string{"its verifier": verifierOf(d1.Secret), "a prefix": d1.Secret[:20], "empty": ""} {
		if text, isErr := k.tryOpen(tok); !isErr || !strings.Contains(text, opensNothing) {
			t.Errorf("%s: %q, %v", name, text, isErr)
		}
	}
}

func TestASessionRefusesABearerOtherThanTheOneItWasOpenedWith(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	parent := k.parent()
	d1 := k.derive(parent)
	d2 := k.derive(parent)
	parentID := k.initSession(testToken)
	childID := k.initSession(d1.Secret)
	for _, c := range []struct {
		name, bearer, session string
		want                  int // 0: neither 401 nor 403
	}{
		{"a parent's session with its own bearer", testToken, parentID, 0},
		{"a child's session with its own bearer", d1.Secret, childID, 0},
		{"a parent's session with a child's bearer", d2.Secret, parentID, http.StatusForbidden},
		{"a child's session with the listener's bearer", testToken, childID, http.StatusForbidden},
		{"a child's session with another child's bearer", d2.Secret, childID, http.StatusForbidden},
		{"a parent's session with an unknown bearer", "nope", parentID, http.StatusUnauthorized},
		{"a child's session with an unknown bearer", "nope", childID, http.StatusUnauthorized},
		{"a parent's session with no bearer", "", parentID, http.StatusUnauthorized},
	} {
		code, body, _ := k.rawRequest(http.MethodPost, c.bearer, c.session, listBody)
		switch {
		case c.want == 0 && (code == http.StatusUnauthorized || code == http.StatusForbidden):
			t.Errorf("%s: %d %q, want it served", c.name, code, body)
		case c.want != 0 && code != c.want:
			t.Errorf("%s: %d %q, want %d", c.name, code, body, c.want)
		}
		if c.want == http.StatusForbidden && body != sessionBearer+"\n" {
			t.Errorf("%s: the body is %q", c.name, body)
		}
		for _, secret := range []string{d1.Secret, d2.Secret, testToken} {
			if strings.Contains(body, secret) {
				t.Errorf("%s: the body echoes a credential: %q", c.name, body)
			}
		}
	}
	// A DELETE with another bearer ends nothing.
	if code, _, _ := k.rawRequest(http.MethodDelete, d2.Secret, parentID, ""); code != http.StatusForbidden {
		t.Errorf("a DELETE of the parent's session with a child's bearer: %d, want 403", code)
	}
	if code, _, _ := k.rawRequest(http.MethodPost, testToken, parentID, listBody); code == http.StatusNotFound {
		t.Error("the parent's session ended")
	}
}

func TestAVerifierIsRefusedInAFixedSentenceEach(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	other := k.parent()
	_, taken := mintToken(t)
	if text := parent.must("derive", `{"verifier":"`+taken+`"}`); !strings.Contains(text, `"handle":"p1"`) {
		t.Fatalf("derive: %s", text)
	}
	empty := verifierOf("")
	for _, c := range []struct {
		name, args, want string
		session          *psession
	}{
		{"none", `{}`, "", parent},
		{"empty text", `{"verifier":""}`, verifierMalformed, parent},
		{"short", `{"verifier":"abcd"}`, verifierMalformed, parent},
		{"long", `{"verifier":"` + taken + `0"}`, verifierMalformed, parent},
		{"upper case", `{"verifier":"` + strings.ToUpper(taken) + `"}`, verifierMalformed, parent},
		{"not hex", `{"verifier":"` + strings.Repeat("g", 64) + `"}`, verifierMalformed, parent},
		{"the hash of nothing", `{"verifier":"` + empty + `"}`, verifierEmpty, parent},
		{"one a child has", `{"verifier":"` + taken + `"}`, verifierTaken, parent},
		{"one a child of another session has", `{"verifier":"` + taken + `"}`, verifierTaken, other},
	} {
		text, isErr := c.session.do("derive", c.args)
		if c.want == "" {
			// The schema refuses a missing member before derive is called.
			if !isErr || !strings.Contains(text, "verifier") {
				t.Errorf("%s: %q, %v", c.name, text, isErr)
			}
			continue
		}
		if !isErr || text != c.want {
			t.Errorf("%s: %q, %v, want %q", c.name, text, isErr, c.want)
		}
		if strings.Contains(text, taken) || strings.Contains(text, empty) {
			t.Errorf("%s: the refusal echoes the verifier: %q", c.name, text)
		}
	}
	// Nothing was derived by a refusal: the next handle is p2.
	_, fresh := mintToken(t)
	if text := parent.must("derive", `{"verifier":"`+fresh+`"}`); !strings.Contains(text, `"handle":"p2"`) {
		t.Errorf("after the refusals: %s", text)
	}
}

func TestUnknownBearersAreDelayedAndCappedOnEveryMethod(t *testing.T) {
	for _, c := range []struct {
		name, method, body string
	}{
		{"GET", http.MethodGet, ""},
		{"POST initialize", http.MethodPost, initBody},
		{"DELETE", http.MethodDelete, ""},
		{"the probe path", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := newHTTPKit(t, HTTPOptions{}, nil)
			k.h.wrongDelay = wrongSecretDelay
			var mu sync.Mutex
			var waits []time.Duration
			entered := make(chan struct{}, 2*maxWrongPending)
			release := make(chan struct{})
			k.h.sleep = func(ctx context.Context, d time.Duration) {
				mu.Lock()
				waits = append(waits, d)
				mu.Unlock()
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			type answer struct {
				code int
				body string
			}
			answers := make(chan answer, maxWrongPending)
			for range maxWrongPending {
				go func() {
					code, body, _ := k.rawRequest(c.method, "unknown", "", c.body)
					answers <- answer{code, body}
				}()
			}
			for range maxWrongPending {
				select {
				case <-entered:
				case <-time.After(10 * time.Second):
					t.Fatal("the unknown bearers did not all wait")
				}
			}
			// The ninth is refused at once, without waiting.
			code, body, _ := k.rawRequest(c.method, "unknown", "", c.body)
			if code != http.StatusTooManyRequests || body != tooManyWrong+"\n" {
				t.Errorf("the ninth: %d %q, want 429 and the fixed body", code, body)
			}
			// A valid bearer is never stalled by them.
			if c.method == http.MethodPost && c.body == initBody {
				if code, _ := k.post(authed(nil)); code != http.StatusOK {
					t.Errorf("the listener's token while eight wait: %d", code)
				}
			}
			close(release)
			for range maxWrongPending {
				a := <-answers
				if a.code != http.StatusUnauthorized || a.body != "" {
					t.Errorf("a waiting request answered %d %q, want a bare 401", a.code, a.body)
				}
			}
			mu.Lock()
			if len(waits) != maxWrongPending {
				t.Errorf("%d waits, want %d (the 429 does not wait)", len(waits), maxWrongPending)
			}
			for _, d := range waits {
				if d != time.Second {
					t.Errorf("waited %v, want 1s", d)
				}
			}
			mu.Unlock()
			// Answered, the cap is free again.
			if code, _, _ := k.rawRequest(c.method, "unknown", "", c.body); code != http.StatusUnauthorized {
				t.Errorf("after they were answered: %d, want 401", code)
			}
		})
	}
}

func TestDerivesResultHoldsNoCredentialNoHashAndNoPath(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	k.srv.SetConnect(&ConnectInfo{URL: "http://127.0.0.1:1/"})
	parent := k.parent()
	token, verifier := mintToken(t)
	text := parent.must("derive", `{"verifier":"`+verifier+`"}`)
	var d DeriveResult
	if err := json.Unmarshal([]byte(text), &d); err != nil || d.Handle != "p1" {
		t.Fatalf("derive: %q, %v", text, err)
	}
	marshaled, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{"the tool's text": text, "the marshaled result": string(marshaled)} {
		for what, bad := range map[string]string{
			"the token": token, "its verifier": verifier, "the listener's token": testToken,
			"a secret member": `"secret"`, "a token member": `"token`, "a token file": "token_file",
			"a file path": "/tmp", "a path": ".sock",
		} {
			if strings.Contains(got, bad) {
				t.Errorf("%s holds %s: %s", name, what, got)
			}
		}
	}
	if d.Connect == nil || d.Connect.URL != "http://127.0.0.1:1/" {
		t.Errorf("connect: %+v", d.Connect)
	}
	// What the parent's session was told, and the child's, holds neither the token nor its hash.
	child := k.mustDial(token)
	child.must("status", `{}`)
	for _, s := range []*psession{parent, child} {
		k.noLeak(s, []string{token, verifier}, false)
	}
}

// What a browser sends is refused at once, before the bearer is looked at: a request with a
// foreign Host, an Origin or a cross-site Sec-Fetch-Site and no or an unknown bearer is not
// delayed and takes no slot, so a page cannot fill the eight slots an unknown bearer waits in.
func TestABrowsersRequestIsRefusedAtOnceAndTakesNoDelayedSlot(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	k.h.wrongDelay = wrongSecretDelay
	entered := make(chan struct{}, 32)
	release := make(chan struct{})
	k.h.sleep = func(ctx context.Context, _ time.Duration) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	bad := []map[string]string{
		{"Host": "evil.example"},
		{"Origin": "http://evil.example"},
		{"Sec-Fetch-Site": "cross-site"},
		{"Host": "evil.example", "Authorization": "Bearer unknown"},
		{"Origin": "http://evil.example", "Authorization": "Bearer unknown"},
	}
	for range 3 { // more than the cap in all
		for _, hdr := range bad {
			if code, _ := k.post(hdr); code != http.StatusForbidden {
				t.Errorf("%v: %d, want 403", hdr, code)
			}
		}
	}
	if len(entered) != 0 {
		t.Errorf("%d of them were delayed", len(entered))
	}
	// An unknown bearer still gets its delayed 401, not a 429: no slot was taken.
	answered := make(chan int, 1)
	go func() {
		code, _, _ := k.rawRequest(http.MethodGet, "unknown", "", "")
		answered <- code
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the unknown bearer was not delayed")
	}
	close(release)
	if code := <-answered; code != http.StatusUnauthorized {
		t.Errorf("an unknown bearer after the browsers': %d, want 401", code)
	}
}

// deriveOver derives over the remote r with a minted token.
func (k *peerKit) deriveOver(r *connect.Remote) derivedPlace {
	k.t.Helper()
	p := &psession{cli: cli{t: k.t, r: r}}
	return k.derive(p)
}

// mkdirTmp makes a directory at path: a file name taken, so a write to it fails.
func mkdirTmp(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}
