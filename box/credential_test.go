package box

// The listener's token: what a request without it gets.

import (
	"context"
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
