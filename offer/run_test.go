package offer

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// runWait bounds each wait a Run test makes.
const runWait = 10 * time.Second

// TestRunEndsARunningCallWhenItsContextEnds: Run ends when its context does,
// without the client hanging up: the command a call started is ended with the
// session's requests, the session closes, and Run returns nil. It does so over
// an in-memory transport, which Run wraps, and over an IOTransport, which Run
// replaces with one of its own.
func TestRunEndsARunningCallWhenItsContextEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		pair func(*testing.T) (server, client sdk.Transport)
	}{
		{"in memory", inMemory},
		{"io streams", ioStreams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := limitServer(t, 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			st, ct := tc.pair(t)
			done := make(chan error, 1)
			go func() { done <- srv.Run(ctx, st) }()

			cctx, ccancel := context.WithTimeout(context.Background(), runWait)
			defer ccancel()
			r, err := connect.Connect(cctx, ct, connect.ConnectOptions{Name: "test", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			args, err := json.Marshal(map[string]string{"command": "echo $$ > pid; exec sleep 30"})
			if err != nil {
				t.Fatal(err)
			}
			call := make(chan error, 1)
			go func() {
				_, err := r.Call(cctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "b", Args: args}})
				call <- err
			}()
			pid := pidWritten(t, filepath.Join(dir, "pid"))
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Run after its context ended: %v, want nil", err)
				}
			case <-time.After(runWait):
				t.Fatal("Run did not end when its context did")
			}
			select {
			case <-call:
			case <-time.After(runWait):
				t.Error("the call did not return")
			}
			if !processEnded(pid) {
				t.Errorf("process %d still running after Run ended", pid)
			}
		})
	}
}

// TestRunRefusesABatchOfTheNewerProtocol: over the streams Run is given, the
// session learns the protocol version it negotiated, so after an initialize
// at 2025-06-18 a JSON-RPC batch ends the session with the SDK's refusal. A
// batch over an in-memory transport is not refused (see stopAt).
func TestRunRefusesABatchOfTheNewerProtocol(t *testing.T) {
	srv, _ := limitServer(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cr, sw := io.Pipe() // the client writes sw, the server reads cr
	sr, cw := io.Pipe() // the server writes cw, the client reads sr
	t.Cleanup(func() {
		for _, c := range []io.Closer{sw, cw, sr, cr} {
			c.Close()
		}
	})
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx, &sdk.IOTransport{Reader: cr, Writer: cw}) }()

	replies := bufio.NewReader(sr)
	write := func(line string) {
		t.Helper()
		if _, err := io.WriteString(sw, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	if reply := readWithin(t, replies); !strings.Contains(reply, `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("initialize reply %q does not negotiate 2025-06-18", reply)
	}
	write(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	write(`[{"jsonrpc":"2.0","id":2,"method":"ping"},{"jsonrpc":"2.0","id":3,"method":"ping"}]`)
	select {
	case err := <-done:
		const want = "JSON-RPC batching is not supported in 2025-06-18"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Run after a batch = %v, want the batch refused (%q)", err, want)
		}
	case <-time.After(runWait):
		t.Fatal("Run did not end at the batch")
	}
}

// inMemory is a pair of in-memory transports, the server's first.
func inMemory(*testing.T) (sdk.Transport, sdk.Transport) {
	return sdk.NewInMemoryTransports()
}

// ioStreams is a pair of IOTransports over two io.Pipes, the server's first.
func ioStreams(t *testing.T) (sdk.Transport, sdk.Transport) {
	cr, sw := io.Pipe() // the client writes sw, the server reads cr
	sr, cw := io.Pipe() // the server writes cw, the client reads sr
	t.Cleanup(func() {
		for _, c := range []io.Closer{sw, cw, sr, cr} {
			c.Close()
		}
	})
	return &sdk.IOTransport{Reader: cr, Writer: cw}, &sdk.IOTransport{Reader: sr, Writer: sw}
}

// readWithin reads one line from r, failing the test if none comes within
// runWait.
func readWithin(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	line := make(chan string, 1)
	go func() {
		s, _ := r.ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		return s
	case <-time.After(runWait):
		t.Fatal("no reply within the wait")
		return ""
	}
}

// pidWritten waits for the file at path to hold a process id, and returns it.
func pidWritten(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(runWait)
	for {
		if raw, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no process id in %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// processEnded waits for process pid to end, and reports whether it did
// within runWait. A command's wait reaps the process, so it is gone once it
// has ended.
func processEnded(pid int) bool {
	deadline := time.Now().Add(runWait)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}
