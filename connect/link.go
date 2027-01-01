package connect

// A connection the Remote can cut. The SDK closes a session only once the calls
// in flight are answered, its KeepAlive's close included, so an executor that
// is alive and says nothing is never let go of through it. Cutting fails the
// connection's reads at once, which ends those calls, and closes the transport
// beside.

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	// silentEvery is how often a Remote that asked for a hold pings an executor
	// where ConnectOptions.KeepAlive says nothing. A var for the tests.
	silentEvery = 15 * time.Second
	// silentWait is how long it waits for a ping's answer before the connection
	// counts as lost: long, since cutting it fails the calls in flight, and an
	// executor may be slow under what it builds. A var for the tests.
	silentWait = time.Minute
	// closeWait bounds what closing a Remote waits for its connection before
	// cutting it. A var for the tests.
	closeWait = 10 * time.Second
)

var errLinkCut = errors.New("the executor answers nothing")

// link is a transport whose connections can be cut. Not over HTTP, whose
// connection the SDK tells apart by its type.
type link struct {
	t     sdk.Transport
	dead  chan struct{} // closed by cut
	once  sync.Once
	heard atomic.Int64 // the messages read

	mu    sync.Mutex
	conns []*linkConn
}

func newLink(t sdk.Transport) *link { return &link{t: t, dead: make(chan struct{})} }

func (l *link) Connect(ctx context.Context) (sdk.Connection, error) {
	c, err := l.t.Connect(ctx)
	if err != nil {
		return nil, err
	}
	lc := &linkConn{Connection: c, l: l, in: make(chan linkRead), closed: make(chan struct{}), done: make(chan struct{})}
	l.mu.Lock()
	l.conns = append(l.conns, lc)
	l.mu.Unlock()
	go lc.pump()
	return lc, nil
}

// cut gives up on the connection, once, and does not wait for its transport to
// close.
func (l *link) cut() {
	l.once.Do(func() {
		close(l.dead)
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, c := range l.conns {
			go func() { _ = c.Close() }()
		}
	})
}

type linkRead struct {
	msg jsonrpc.Message
	err error
}

// linkConn reads and closes beside the SDK, so that both can end when the
// transport's do not.
type linkConn struct {
	sdk.Connection
	l      *link
	in     chan linkRead
	closed chan struct{}
	done   chan struct{} // the transport's close has returned
	once   sync.Once
	err    error // the transport's close's, once done
}

func (c *linkConn) pump() {
	for {
		msg, err := c.Connection.Read(context.Background())
		select {
		case c.in <- linkRead{msg, err}:
		case <-c.l.dead:
			return
		case <-c.closed:
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *linkConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case r := <-c.in:
		if r.err == nil {
			c.l.heard.Add(1)
		}
		return r.msg, r.err
	case <-c.l.dead:
		return nil, errLinkCut
	case <-c.closed:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close closes the transport, and waits for that unless the link is cut.
func (c *linkConn) Close() error {
	c.once.Do(func() {
		close(c.closed)
		go func() {
			defer close(c.done)
			c.err = c.Connection.Close()
		}()
	})
	select {
	case <-c.done:
		return c.err
	case <-c.l.dead:
		return nil
	}
}

// watchSilence pings cn's executor every so often, calls in flight or not, and
// cuts the connection when a ping gets no answer within silentWait and nothing
// else was heard meanwhile either: a holder that is alive and silent, or a link that takes
// what is written and brings nothing back.
func (cn *conn) watchSilence(every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-cn.gone:
			return
		case <-cn.closing:
			return
		case <-tick.C:
		}
		heard := cn.link.heard.Load()
		err := cn.ping(silentWait)
		var answered *jsonrpc.Error
		if err == nil || errors.As(err, &answered) || cn.link.heard.Load() != heard {
			continue
		}
		select {
		case <-cn.closing:
		default:
			cn.cut()
		}
		return
	}
}

// ping pings cn's executor, and gives up on the answer after wait even where
// the link takes no more writes, which the SDK's ping would wait for.
func (cn *conn) ping(wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	answer := make(chan error, 1)
	go func() { answer <- cn.c.Session().Ping(ctx, nil) }()
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
