package tools

// Helpers the cross-workspace tests share: a workspace served over
// agentworkspace's remote, and through its tunnel, each behind one static
// token, and a workspace whose file system cannot tell a link from what it
// leads to. The helpers use the agentworkspace packages alone; a test that
// needs a stand-in container is its own file.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/remote"
	"github.com/ChristopherDavenport/agentworkspace/tunnel"
)

// served is ws as agentworkspace's remote serves it, dialed over HTTP
// behind a bearer token whose principal may read, write and run, as a
// harness's workspace command serves a directory and dials it: every
// stat, read, write and process crosses the wire on its own, and the
// tools and the policy's checks run on this side.
func served(t *testing.T, ws workspace.Workspace) workspace.Workspace {
	t.Helper()
	h, err := remote.NewHandler(ws, remote.WithAuthenticator(func(r *http.Request) (remote.Principal, error) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			return remote.Principal{}, remote.ErrUnauthenticated
		}
		return remote.Principal{Name: "test", Scopes: []remote.Scope{remote.ScopeRead, remote.ScopeWrite, remote.ScopeExec}}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { h.Close() })
	c, err := remote.Dial(t.Context(), srv.URL, remote.WithHTTPClient(bearerClient("tok")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// tunneled is ws served through agentworkspace's tunnel, as a harness's
// `workspace -connect` serves a directory and a session's workspace.hub
// takes it: a Hub in a test server, enrolling one token as "test", and
// tunnel.Serve dialling it with every scope; the client is the Hub's
// Workspace, remote's over the tunnel.
func tunneled(t *testing.T, ws workspace.Workspace) workspace.Workspace {
	t.Helper()
	const token = "the-tunnel-token-of-at-least-32-bytes"
	hub, err := tunnel.NewHub(tunnel.WithEnrollment(func(r *http.Request) (string, error) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			return "", errors.New("no such token")
		}
		return "test", nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(hub)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { hub.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- tunnel.Serve(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), ws,
			tunnel.WithScopes(remote.ScopeRead, remote.ScopeWrite, remote.ScopeExec),
			tunnel.WithHeader(func(context.Context) (http.Header, error) {
				return http.Header{"Authorization": {"Bearer " + token}}, nil
			}))
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Error("tunnel.Serve did not stop")
		}
	})
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	defer wcancel()
	c, err := hub.Workspace(wctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// bearerClient is an HTTP client that sends token as its bearer token.
func bearerClient(token string) *http.Client {
	return &http.Client{Transport: bearerTransport{token}}
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// noLinks is a workspace whose FS cannot tell a link from what it leads
// to, as an FS over a plain file API may not.
type noLinks struct{ *workspace.Local }

func (n noLinks) FS() fs.FS { return struct{ fs.FS }{n.Local.FS()} }

// stampedBy is the arguments a call of t runs with once the policy
// allowed it: the rewrite its facts claim gives args, which carries the
// stamp.
func stampedBy(t *testing.T, tl agenttool.Tool, args string) string {
	t.Helper()
	f, ok, err := agenttool.FactsOf(context.Background(), tl, json.RawMessage(args))
	if err != nil || !ok || !strings.Contains(string(f.Rewrite), "stamp") {
		t.Fatalf("%s %s not stamped: %+v %v", tl.Name(), args, f, err)
	}
	return string(f.Rewrite)
}
