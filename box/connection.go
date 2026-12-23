package box

import (
	"errors"
	"sync"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
)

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
	leaving bool               // the session is being reaped idle: a persistent place is left, not settled
}

// NewConn is a new session, with no place yet. It counts as a session until it is
// attached and ends, or is released.
func (s *Server) NewConn() (*Conn, error) {
	sess, srv, err := s.offering()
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

// Release ends a session that was never attached: a place it got is settled as a
// session's end settles it.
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
// does not wait for the end. A persistent place is left, not settled (found again
// by the next make); a derived or reopened place rests; a throwaway place ends as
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
