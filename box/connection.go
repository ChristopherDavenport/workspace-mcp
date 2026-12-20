package box

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
)

// errConnPlace is the refusal of make, drop and sweep on a connection that was
// opened for a derived place (ConnectDerived, or the listener's place token).
var errConnPlace = errors.New("this connection was opened for a place")

// ErrSecret is ConnectDerived's error for a token that opens nothing: unknown, held
// by another connection, gone or expired. It says no more than that.
var ErrSecret = errors.New(secretOpens)

// ConnectInfo says where this server listens, for a harness that opens a peer's
// place: a URL (over TCP) or a socket path. It holds no credential and no path to one.
type ConnectInfo struct {
	URL    string `json:"url,omitempty"`
	Socket string `json:"socket,omitempty"`
}

// ConnectDerived serves one session over t for the derived place whose verifier is
// the SHA-256 of token (as derive was given it), opened before any tool call: the
// session is for that place and refuses make, derive, drop and sweep. A token that
// opens nothing (unknown, in use, gone) is ErrSecret. The token is a Go argument
// only: no tool call carries it, and nothing here keeps it.
func (s *Server) ConnectDerived(ctx context.Context, t sdk.Transport, token string) (*sdk.ServerSession, error) {
	c, err := s.newConn(true)
	if err != nil {
		return nil, err
	}
	if err := c.redeem(ctx, sha256.Sum256([]byte(token))); err != nil {
		c.Release()
		return nil, err
	}
	ss, err := c.MCP().Connect(ctx, t, nil)
	if err != nil {
		c.Release()
		return nil, err
	}
	if err := c.Attach(); err != nil {
		return nil, err
	}
	return ss, nil
}

// SetConnect sets what derive tells of where the server listens; nil says nothing.
func (s *Server) SetConnect(c *ConnectInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c == nil {
		s.connect = nil
		return
	}
	cp := *c
	s.connect = &cp
}

// connectInfo is a copy of what SetConnect set, or nil.
func (s *Server) connectInfo() *ConnectInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connect == nil {
		return nil
	}
	cp := *s.connect
	return &cp
}

// Conn is one session of a server, made for a connection the server does not
// read itself: an HTTP handler's. NewConn makes it; the caller serves MCP from MCP()
// (the SDK connects it), then calls Attach once the SDK started the session, or
// Release when it did not. The session's place is settled when it ends, as a
// Connect's is, and Server.Close waits for that.
type Conn struct {
	s    *Server
	sess *session
	srv  *offer.Server
	mcp  *sdk.Server

	once  sync.Once
	ended chan struct{}

	mu      sync.Mutex
	ss      *sdk.ServerSession // the SDK's session, once attached
	leaving bool               // the session is being reaped idle: a parent's place is left, not settled
}

// NewConn is a new session, with no place yet. It counts as a session until it is
// attached and ends, or is released.
func (s *Server) NewConn() (*Conn, error) { return s.newConn(false) }

// newConn is NewConn; child says a place token is to open a derived place in it, so its tools
// list without the place argument.
func (s *Server) newConn(child bool) (*Conn, error) {
	sess, srv, err := s.offeringFor(child)
	if err != nil {
		return nil, err
	}
	mcp, err := srv.MCPServer()
	if err != nil {
		srv.Close()
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		srv.Close()
		return nil, errClosed
	}
	s.ends.Add(1)
	s.mu.Unlock()
	return &Conn{s: s, sess: sess, srv: srv, mcp: mcp, ended: make(chan struct{})}, nil
}

// MCP is the MCP server of the session: to be connected once.
func (c *Conn) MCP() *sdk.Server { return c.mcp }

// Ended is closed once the session has ended and its place is settled.
func (c *Conn) Ended() <-chan struct{} { return c.ended }

// redeem opens the derived place whose verifier is sum, before any tool call: the
// session is then for that place, and refuses make, derive, drop and sweep. A token
// that opens nothing is ErrSecret. The token itself is never held here: the listener
// and ConnectDerived hash it and pass the hash.
func (c *Conn) redeem(ctx context.Context, sum [sha256.Size]byte) error {
	if err := c.s.beginMake(); err != nil {
		return err
	}
	defer c.s.ends.Done()
	_, err := c.sess.openDerived(ctx, sum)
	if err != nil {
		if err.Error() == secretOpens {
			return ErrSecret
		}
		return err
	}
	c.sess.mu.Lock()
	c.sess.connPlace = true
	c.sess.mu.Unlock()
	return nil
}

// Attach takes the session the SDK started on MCP(), and serves it until it
// ends. With none (the initialize failed) it releases the session.
func (c *Conn) Attach() error {
	var ss *sdk.ServerSession
	for x := range c.mcp.Sessions() {
		ss = x
	}
	if ss == nil {
		c.Release()
		return errors.New("box: the connection started no session")
	}
	c.s.mu.Lock()
	closed := c.s.closed
	if !closed {
		c.s.served[ss] = true
	}
	c.s.mu.Unlock()
	c.mu.Lock()
	c.ss = ss
	c.mu.Unlock()
	if closed {
		_ = ss.Close()
	}
	go func() {
		_ = ss.Wait()
		c.s.mu.Lock()
		delete(c.s.served, ss)
		c.s.mu.Unlock()
		c.finish()
	}()
	return nil
}

// Release ends a session that was never attached: its place, if redeem opened one,
// is settled as a session's end settles it.
func (c *Conn) Release() { c.finish() }

// finish settles the session once.
func (c *Conn) finish() {
	c.once.Do(func() {
		defer close(c.ended)
		defer c.s.ends.Done()
		c.mu.Lock()
		leaving := c.leaving
		c.mu.Unlock()
		var endErr error
		if leaving {
			endErr = c.sess.endLeaving()
		} else {
			endErr = c.sess.end()
		}
		c.s.record(errors.Join(endErr, c.srv.Close()))
	})
}

// Active says how much work the session still has running: the tasks its tools
// and the place's offering run for it, and the processes started through it that
// have not ended. An HTTP handler does not count a session with some as idle.
func (c *Conn) Active() int { return c.sess.active() }

// Reap ends the session because it has been idle for the server's bound, and
// does not wait for the end. A session that was opened for a derived place (a
// peer's) ends as any end of it does: its place rests. A persistent place
// is left, not settled (found again by the next make); a throwaway place ends as
// a hang-up ends it, its work returned. A session not attached yet is not reaped.
func (c *Conn) Reap() {
	c.mu.Lock()
	ss := c.ss
	if ss != nil {
		c.leaving = true
	}
	c.mu.Unlock()
	if ss != nil {
		_ = ss.Close()
	}
}
