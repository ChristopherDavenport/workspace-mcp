package unit

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDocker is a container.EnvDocker with no docker: it answers the commands
// a Starter and its egress give, records every call with the environment it
// was given, and runs each container's program as a function of this process.
type fakeDocker struct {
	mu       sync.Mutex
	calls    []fakeCall
	next     int
	boxes    map[string]*fakeBox // by id
	imageEnv []string
	// noImage fails that many image inspects, as for an image not pulled.
	noImage int
	// failImage fails every image inspect with this on standard error.
	failImage string
	// failCreate fails every create with this on standard error.
	failCreate string
	// failList fails every ps with this on standard error.
	failList string
	// program runs as the container's first process.
	program func(env map[string]string, stdin io.Reader, stdout, stderr io.Writer)
}

type fakeCall struct {
	args []string
	env  []string
}

type fakeBox struct {
	id, name  string
	env       map[string]string
	running   bool
	started   bool
	errText   string
	startedAt time.Time
	killed    chan struct{}
	killOnce  sync.Once
}

func (b *fakeBox) kill() { b.killOnce.Do(func() { close(b.killed) }) }

const testImageID = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// programPath is where the fake image holds its program.
const programPath = "/usr/local/bin/serve"

func newFake(t *testing.T) *fakeDocker {
	t.Helper()
	return &fakeDocker{
		boxes:    map[string]*fakeBox{},
		imageEnv: []string{"PATH=/usr/local/bin:/usr/bin", "OVER=image", "HOME=/root"},
		// The default program answers with its input, a line at a time, until
		// the input ends.
		program: func(_ map[string]string, stdin io.Reader, stdout, _ io.Writer) {
			io.Copy(stdout, stdin)
		},
	}
}

func (f *fakeDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return f.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

func (f *fakeDocker) recorded() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// callsOf is the calls whose first words are words.
func (f *fakeDocker) callsOf(words ...string) []fakeCall {
	var out []fakeCall
	for _, c := range f.recorded() {
		if len(c.args) >= len(words) && slices.Equal(c.args[:len(words)], words) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeDocker) find(ref string) *fakeBox {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.boxes[ref]; b != nil {
		return b
	}
	for _, b := range f.boxes {
		if b.name == ref {
			return b
		}
	}
	return nil
}

// count is the number of containers that exist.
func (f *fakeDocker) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.boxes)
}

func (f *fakeDocker) RunEnv(ctx context.Context, env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{args: slices.Clone(args), env: slices.Clone(env)})
	f.mu.Unlock()
	fail := func(msg string) (int, error) {
		io.WriteString(stderr, msg+"\n")
		return 1, nil
	}
	say := func(s string) (int, error) {
		io.WriteString(stdout, s+"\n")
		return 0, nil
	}
	switch args[0] {
	case "context":
		return say("unix:///var/run/docker.sock")
	case "version":
		return say("28.0.0")
	case "image":
		f.mu.Lock()
		missing := f.noImage > 0
		if missing {
			f.noImage--
		}
		f.mu.Unlock()
		if f.failImage != "" {
			return fail(f.failImage)
		}
		if missing {
			return fail("Error response from daemon: No such image: " + args[len(args)-1])
		}
		if slices.Contains(args, "{{.Id}}") {
			return say(testImageID)
		}
		b, _ := json.Marshal(f.imageEnv)
		return say(string(b))
	case "create":
		return f.create(env, args, stdout, stderr)
	case "cp":
		_, p, _ := strings.Cut(args[2], ":")
		if p != programPath {
			return fail("Error response from daemon: Could not find the file " + p + " in container")
		}
		tw := tar.NewWriter(stdout)
		tw.WriteHeader(&tar.Header{Name: "serve", Typeflag: tar.TypeReg, Mode: 0o755})
		return 0, nil
	case "start":
		return f.start(ctx, args, stdin, stdout, stderr)
	case "kill":
		if b := f.find(args[len(args)-1]); b != nil {
			b.kill()
			return 0, nil
		}
		return fail("Error response from daemon: No such container: " + args[len(args)-1])
	case "rm":
		ref := args[len(args)-1]
		b := f.find(ref)
		if b == nil {
			return fail("Error response from daemon: No such container: " + ref)
		}
		b.kill()
		f.mu.Lock()
		delete(f.boxes, b.id)
		f.mu.Unlock()
		return 0, nil
	case "ps":
		if f.failList != "" {
			return fail(f.failList)
		}
		return 0, nil
	case "volume":
		return 0, nil
	case "run":
		return say("sidecar")
	case "exec":
		return 0, nil
	case "inspect":
		return f.inspect(args, stdout, stderr)
	case "network":
		switch args[1] {
		case "inspect":
			if strings.Contains(strings.Join(args, " "), "enable_icc") {
				return say("false")
			}
			return say("isolated")
		case "ls", "create", "rm", "connect":
			return 0, nil
		}
	}
	return fail("fakeDocker: unknown command " + strings.Join(args, " "))
}

// create records a container: the variables its -e flags give, a bare name's
// value taken from the docker process's environment as docker takes it.
func (f *fakeDocker) create(env, args []string, stdout, stderr io.Writer) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCreate != "" {
		io.WriteString(stderr, f.failCreate+"\n")
		return 125, nil
	}
	b := &fakeBox{env: map[string]string{}, killed: make(chan struct{})}
	for i := 1; i < len(args)-1; i++ {
		switch args[i] {
		case "--name":
			b.name = args[i+1]
		case "-e":
			v := args[i+1]
			if name, value, ok := strings.Cut(v, "="); ok {
				b.env[name] = value
				continue
			}
			for _, e := range env {
				if name, value, _ := strings.Cut(e, "="); name == v {
					b.env[name] = value
				}
			}
		}
	}
	f.next++
	b.id = fmt.Sprintf("%064x", f.next)
	f.boxes[b.id] = b
	io.WriteString(stdout, b.id+"\n")
	return 0, nil
}

// start runs the program until it ends or the container is killed.
func (f *fakeDocker) start(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	b := f.find(args[len(args)-1])
	if b == nil {
		io.WriteString(stderr, "no such container\n")
		return 1, nil
	}
	f.mu.Lock()
	b.running, b.started, b.startedAt = true, true, time.Now().UTC()
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.program(b.env, stdin, stdout, stderr)
	}()
	code := 0
	select {
	case <-done:
	case <-b.killed:
		code = 137
	case <-ctx.Done():
		return -1, ctx.Err()
	}
	f.mu.Lock()
	b.running = false
	f.mu.Unlock()
	return code, nil
}

func (f *fakeDocker) inspect(args []string, stdout, stderr io.Writer) (int, error) {
	ref := args[len(args)-1]
	if strings.Contains(strings.Join(args, " "), "IPAddress") {
		io.WriteString(stdout, "10.9.0.2\n")
		return 0, nil
	}
	b := f.find(ref)
	if b == nil {
		io.WriteString(stderr, "Error response from daemon: No such container: "+ref+"\n")
		return 1, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	started := "0001-01-01T00:00:00Z"
	if b.started {
		started = b.startedAt.Format(time.RFC3339Nano)
	}
	state, _ := json.Marshal(map[string]any{"Running": b.running, "ExitCode": 0, "Error": b.errText, "StartedAt": started})
	stdout.Write(append(state, '\n'))
	return 0, nil
}
