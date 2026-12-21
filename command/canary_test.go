package command

// The listener's own output: what it prints on standard error and what it answers over HTTP
// (200, 401, 403, the probe path, a session's initialize, offering, tool list and statement), for
// a KNOWN listener token. The token's PATH is printed; its value, its hash and its base64 never.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

const canaryListenerToken = "CANARY-LISTENER-TOKEN-0d9c8b7a6f5e4d3c2b1a0f9e8d7c6b5a"

// seen records every byte a client reads back.
type seen struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (s *seen) add(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Write(p)
}

type recordingTransport struct{ s *seen }

func (r recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	r.s.add([]byte(resp.Status + "\n"))
	for k, v := range resp.Header {
		r.s.add([]byte(k + ": " + strings.Join(v, ",") + "\n"))
	}
	resp.Body = readRecorder{resp.Body, r.s}
	return resp, nil
}

type readRecorder struct {
	io.ReadCloser
	s *seen
}

func (r readRecorder) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.s.add(p[:n])
	return n, err
}

type authTransport struct {
	next   http.RoundTripper
	bearer string
}

func (a authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if a.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+a.bearer)
	}
	return a.next.RoundTrip(req)
}

func TestCanaryTheListenersOutputHoldsThePathOfTheTokenAndNeverTheToken(t *testing.T) {
	out, dir := shortDir(t), shortDir(t)
	tokenFile := filepath.Join(out, "token")
	if err := os.WriteFile(tokenFile, []byte(canaryListenerToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bs := bareServer(t)
	var stderr bytes.Buffer
	ln, err := startListener(bs, listenFlags{addr: "localhost:0", tokenFile: tokenFile, idle: time.Minute, maxSessions: 4}, dir, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	url := ln.Info().URL
	var got seen
	rec := recordingTransport{&got}
	client := func(bearer string) *http.Client {
		return &http.Client{Transport: authTransport{rec, bearer}}
	}
	do := func(method, bearer, body string, hdr map[string]string) {
		t.Helper()
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range hdr {
			if k == "Host" {
				req.Host = v
				continue
			}
			req.Header.Set(k, v)
		}
		resp, err := client(bearer).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`
	const probe = `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`
	for _, bearer := range []string{canaryListenerToken, "wrong", ""} {
		for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			do(m, bearer, initBody, nil)
		}
		do(http.MethodPost, bearer, probe, nil)
	}
	do(http.MethodPost, canaryListenerToken, initBody, map[string]string{"Host": "evil.example"})
	do(http.MethodPost, canaryListenerToken, initBody, map[string]string{"Origin": "http://evil.example"})
	do(http.MethodPost, canaryListenerToken, initBody, map[string]string{"Mcp-Session-Id": "no-such-session"})
	// A session: initialize, the offering, the tool list and the place's statement.
	r, err := connect.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint:   url,
		HTTPClient: client(canaryListenerToken),
	}, connect.ConnectOptions{Name: "canary", Version: "1", Sets: askHarness})
	if err != nil {
		t.Fatal(err)
	}
	r.Tools(context.Background())
	r.Close()

	sum := sha256.Sum256([]byte(canaryListenerToken))
	needles := map[string]string{
		"the token": canaryListenerToken, "its base64": base64.StdEncoding.EncodeToString([]byte(canaryListenerToken)),
		"its base64url": base64.RawURLEncoding.EncodeToString([]byte(canaryListenerToken)),
		"its hash":      hex.EncodeToString(sum[:]), "its HASH": strings.ToUpper(hex.EncodeToString(sum[:])),
		"its hash in base64": base64.StdEncoding.EncodeToString(sum[:]), "its hash in base64url": base64.RawURLEncoding.EncodeToString(sum[:]),
	}
	got.mu.Lock()
	defer got.mu.Unlock()
	if got.data.Len() == 0 {
		t.Fatal("the canary read nothing")
	}
	for what, n := range needles {
		if bytes.Contains(got.data.Bytes(), []byte(n)) {
			t.Errorf("%s is in what the listener answered", what)
		}
		if strings.Contains(stderr.String(), n) {
			t.Errorf("%s is on standard error: %q", what, stderr.String())
		}
	}
	// What is printed is the path.
	if !strings.Contains(stderr.String(), "token file "+tokenFile) {
		t.Errorf("standard error does not name the token file: %q", stderr.String())
	}
}
