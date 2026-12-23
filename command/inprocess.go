package command

import (
	"context"
	"errors"
	"sync"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// Offered is serve's offering reached in this process: the executor of exactly what `serve`
// offers for the same options, over an in-memory MCP connection to the one server serve itself is
// built on (assemble), so that it answers every question of connect.Remote as a serve in another
// process does: Sets, Serves, Tools, Facts, Call, Place, the process and file methods, Descriptor,
// Project and the rest.
//
// What does not cross it, as it does not cross any MCP connection: values a caller puts in a call's
// context (but its deadline and cancellation do, and the elicitor and progress callbacks do), the Go
// type of an error a tool returned (it is its text, and for the places tools' refusals connect.Reason),
// and the typed details of a result beyond what the wire's records carry.
type Offered struct {
	*connect.Remote
	a      *assembled
	ss     *sdk.ServerSession
	cancel context.CancelFunc
	end    sync.Once
	err    error
	watch  chan struct{} // closed when the goroutine that ends the offering with its context has returned
}

// InProcess opens serve's offering for the options, as serve itself serves them (Serve builds the
// same ServeOptions from its flags and checks them with the same validate), and connects to it in
// process as a client that asks for the harness sets co.Sets names. A refusal of the options is the
// returned error, with its message. The harness binds sets by the IDs the offering gives
// (Remote.Sets), as it does for a box or an ssh remote; there is no local mode.
//
// ctx is the offering's lifetime as serve's is: when it ends, the processes the server started end
// (a running bash call is cancelled) and the offering is closed, as Close closes it.
func InProcess(ctx context.Context, so ServeOptions, o Options, co connect.ConnectOptions) (*Offered, error) {
	if so.Env == nil {
		return nil, errors.New("serve options: Env: give the tools' environment, e.g. tools.DefaultEnv(pass...)")
	}
	vso, err := so.validate(o)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	a, err := assemble(ctx, o, vso)
	if err != nil {
		cancel()
		return nil, err
	}
	st, ct := sdk.NewInMemoryTransports()
	// The session's own lifetime is the offering's: ending ctx closes it (below), and an initialize
	// that gets no answer is cancelled with the caller's ctx.
	ss, err := a.srv.Connect(context.WithoutCancel(ctx), st, nil)
	if err != nil {
		cancel()
		return nil, errors.Join(err, a.close())
	}
	if co.Name == "" {
		co.Name = o.name()
	}
	r, err := connect.Connect(ctx, ct, co)
	if err != nil {
		cancel()
		_ = ss.Close()
		_ = ss.Wait()
		return nil, errors.Join(err, a.close())
	}
	f := &Offered{Remote: r, a: a, ss: ss, cancel: cancel, watch: make(chan struct{})}
	go func() {
		defer close(f.watch)
		<-ctx.Done()
		f.shutdown()
	}()
	return f, nil
}

// shutdown ends the offering once: the connection, then the server's session, then what InProcess
// started, in serve's order (the sessions' tools, the language servers, the workspace).
func (f *Offered) shutdown() {
	f.end.Do(func() {
		f.cancel() // the processes the server started end with the context
		// The connection and the session end by our hand: what they say of ending (a call in flight
		// that was cut, "server is closing") is not an error of Close.
		_ = f.Remote.Close()
		_ = f.ss.Close()
		_ = f.ss.Wait()
		f.err = f.a.close()
	})
}

// Close ends the connection, then what InProcess started, and waits for all of it, so that
// nothing runs after it returns: a call in flight is cancelled, the processes end, the language
// servers and the workspace close. It may be called more than once and after the context ended;
// each call returns the first one's error.
func (f *Offered) Close() error {
	f.cancel()
	f.shutdown()
	<-f.watch
	return f.err
}
