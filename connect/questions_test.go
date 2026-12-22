package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// asker is a tool set whose tools ask their caller before they run, and
// keeps what they were answered.
type asker struct {
	mu   sync.Mutex
	saw  []string // the actions and contents the tools were answered, in order
	ran  atomic.Int32
	sent atomic.Int32 // the tools/call requests askingServer's server received
}

func (a *asker) answered() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.saw)
}

// ask asks the elicitor in ctx one form question and records its answer. An
// ask that fails, as one does whose session ended, records nothing.
func (a *asker) ask(ctx context.Context) (agenttool.Answer, error) {
	e, ok := agenttool.ElicitorFrom(ctx)
	if !ok {
		return agenttool.Answer{}, errors.New("nobody to ask")
	}
	got, err := e(ctx, agenttool.Elicitation{Message: "Which?", Schema: json.RawMessage(`{"type":"object","properties":{"pick":{"type":"string"}}}`)})
	if err != nil {
		return got, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.saw = append(a.saw, strings.TrimSpace(string(got.Action)+" "+string(got.Content)))
	return got, nil
}

// asking is a tool that asks and answers with what it was told.
func (a *asker) asking(name, schema string, opts ...agenttool.Option) agenttool.Tool {
	return agenttool.NewFunc(name, "Ask the user.", json.RawMessage(schema), func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		got, err := a.ask(ctx)
		if err != nil {
			return agenttool.Result{}, err
		}
		a.ran.Add(1)
		return agenttool.Text(name + " was told " + string(got.Action) + " " + string(got.Content)), nil
	}, opts...)
}

const (
	strictSchema = `{"type":"object","properties":{"target":{"type":"string"}},"required":["target"],"additionalProperties":false}`
	// ownSchema is a strict tool's with an argument of its own of the name
	// mcpclient takes.
	ownSchema = `{"type":"object","properties":{"mcp_continue":{"type":"string"}},"required":["mcp_continue"],"additionalProperties":false}`
)

// set is "ask", which is not strict, "strictask", which is, "own", a strict
// tool with its own mcp_continue, and the standard write tool behind a
// question, under the name it has.
func (a *asker) set() toolset.Builder {
	return func(env toolset.Env) (toolset.Set, error) {
		standard, err := toolset.Standard()(env)
		if err != nil {
			return toolset.Set{}, err
		}
		var write agenttool.Tool
		for _, t := range standard.Tools {
			if t.Name() == "write" {
				inner := t
				write = agenttool.Wrap(inner, func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
					got, err := a.ask(ctx)
					if err != nil {
						return agenttool.Result{}, err
					}
					if got.Action != agenttool.ActionAccept {
						return agenttool.Text("not written"), nil
					}
					return inner.Execute(ctx, c)
				})
			}
		}
		return toolset.Set{
			ID:      acmeSet,
			Version: "1",
			Tools: []agenttool.Tool{
				a.asking("ask", `{"type":"object","properties":{"target":{"type":"string"}}}`),
				a.asking("strictask", strictSchema, agenttool.WithStrict()),
				a.asking("own", ownSchema, agenttool.WithStrict()),
				write,
			},
		}, nil
	}
}

// askingServer serves a's set over a fresh directory, counting the calls it
// is sent.
func askingServer(t *testing.T, a *asker) (*offer.Server, string) {
	t.Helper()
	dir := t.TempDir()
	srv := serverOver(t, dir, testDescriptor, a.set())
	srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if method == "tools/call" {
				a.sent.Add(1)
			}
			return next(ctx, method, req)
		}
	})
	return srv, dir
}

// askingRemote is a client of srv with o.
func askingRemote(t *testing.T, srv connector, o ConnectOptions) *Remote {
	t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	o.Name, o.Version = "workspace-mcp", "test"
	r, err := Connect(context.Background(), ct, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); ss.Close() })
	return r
}

// noElicitor is ctx with an elicitor that must not be asked.
func noElicitor(t *testing.T, ctx context.Context) context.Context {
	return agenttool.ContextWithElicitor(ctx, func(_ context.Context, q agenttool.Elicitation) (agenttool.Answer, error) {
		t.Errorf("the elicitor in ctx was asked %q", q.Message)
		return agenttool.Answer{Action: agenttool.ActionCancel}, nil
	})
}

func callWith(tool, args string) Call {
	return Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}}
}

// with is args, a JSON object, with the member name added.
func with(t *testing.T, args, name, value string) string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(args), &m); err != nil {
		t.Fatal(err)
	}
	m[name] = json.RawMessage(value)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var tokenRE = regexp.MustCompile(`"request":"([0-9a-f]+)"`)

// tokenOf is the token of the question res holds.
func tokenOf(t *testing.T, res agenttool.Result, err error) string {
	t.Helper()
	if err != nil || res.IsError {
		t.Fatalf("the call that asks: %q, %v", res.Output.String(), err)
	}
	out := res.Output.String()
	m := tokenRE.FindStringSubmatch(out)
	if m == nil || !strings.Contains(out, `question "`) || !strings.Contains(out, "  | ") || !strings.Contains(out, "Which?") {
		t.Fatalf("the result does not hold the question and a token: %q", out)
	}
	return m[1]
}

// answering is the value of mcp_continue that answers token's one question,
// whose key is the server's and is read from the result.
func answering(t *testing.T, res agenttool.Result, err error, answer string) string {
	t.Helper()
	token := tokenOf(t, res, err)
	m := regexp.MustCompile(`question ("(?:[^"\\]|\\.)*"):`).FindStringSubmatch(res.Output.String())
	if m == nil {
		t.Fatalf("no question key in %q", res.Output.String())
	}
	return `{"request":"` + token + `","answers":{` + m[1] + `:` + answer + `}}`
}

// With QuestionsAsResults a call whose tool asks completes with the question
// as its result and no elicitor is asked; the same arguments with
// mcp_continue answer it, and changed ones are refused with nothing sent.
func TestAQuestionIsTheCallsResult(t *testing.T) {
	for _, tc := range []struct {
		name, answer, saw string
	}{
		{"accept", `{"action":"accept","content":{"pick":"b"}}`, `accept {"pick":"b"}`},
		{"decline", `{"action":"decline"}`, "decline"},
		{"cancel", `{"action":"cancel"}`, "cancel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &asker{}
			srv, _ := askingServer(t, a)
			r := askingRemote(t, srv, ConnectOptions{QuestionsAsResults: true})
			ctx := noElicitor(t, context.Background())
			res, err := r.Call(ctx, callWith("ask", `{"target":"db"}`))
			answer := answering(t, res, err, tc.answer)
			if got := a.answered(); len(got) != 0 || a.sent.Load() != 1 {
				t.Fatalf("before the answer the tool saw %q, with %d calls sent", got, a.sent.Load())
			}

			_, err = r.Call(ctx, callWith("ask", with(t, `{"target":"prod"}`, mcpclient.ContinueArgument, answer)))
			if err == nil || !strings.Contains(err.Error(), "must be the same as the first call's") {
				t.Errorf("changed arguments: %v", err)
			}
			if got := a.answered(); len(got) != 0 || a.sent.Load() != 1 {
				t.Errorf("after changed arguments the tool saw %q, with %d calls sent; want nothing sent", got, a.sent.Load())
			}

			res, err = r.Call(ctx, callWith("ask", with(t, `{"target":"db"}`, mcpclient.ContinueArgument, answer)))
			action, _, _ := strings.Cut(tc.saw, " ")
			if err != nil || !strings.Contains(res.Output.String(), "ask was told "+action) {
				t.Fatalf("the answer: %q, %v", res.Output.String(), err)
			}
			if got := a.answered(); !slices.Equal(got, []string{tc.saw}) {
				t.Errorf("the tool saw %q, want %q", got, tc.saw)
			}
		})
	}
}

// Over streamable HTTP the session's protocol is before 2026-07-28, so a
// server asks in the middle of the call, which a result cannot answer: with
// QuestionsAsResults the question is answered cancel, and no elicitor is
// asked. The result says what was asked when the question can be tied to the
// call, which is when no other call is in flight.
func TestOverHTTPAQuestionIsCancelled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other bool // another call is in flight
		says  bool
	}{{"the only call", false, true}, {"beside another call", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			a := &asker{}
			started, release := make(chan struct{}), make(chan struct{})
			set := func(toolset.Env) (toolset.Set, error) {
				return toolset.Set{ID: acmeSet, Version: "1", Tools: []agenttool.Tool{
					a.asking("ask", `{"type":"object"}`),
					agenttool.NewFunc("hold", "Wait.", json.RawMessage(`{"type":"object"}`), func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
						close(started)
						// Over HTTP a session's close waits for this call, which
						// nothing cancels, so the test releases it.
						select {
						case <-release:
						case <-ctx.Done():
						}
						return agenttool.Text("held"), nil
					}),
				}}, nil
			}
			srv := serverOver(t, t.TempDir(), testDescriptor, set)
			done := make(chan struct{})
			ts := httptest.NewServer(offer.Handler(srv, done))
			t.Cleanup(func() {
				close(done)
				ts.CloseClientConnections()
				ts.Close()
			})
			r, err := Connect(context.Background(), HTTPTransport(ts.URL), ConnectOptions{Name: "workspace-mcp", Version: "test", QuestionsAsResults: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { r.Close() })
			if tc.other {
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					r.Call(context.Background(), callWith("hold", `{}`))
				}()
				t.Cleanup(func() { close(release); <-ended })
				woken(t, started)
			}
			res, err := r.Call(noElicitor(t, context.Background()), callWith("ask", `{}`))
			out := res.Output.String()
			if err != nil || tokenRE.MatchString(out) || !strings.Contains(out, "ask was told cancel") {
				t.Errorf("ask = %q, %v", out, err)
			}
			if says := strings.Contains(out, "could not be answered in it") && strings.Contains(out, "Which?"); says != tc.says {
				t.Errorf("the result says what was asked: %v, want %v: %q", says, tc.says, out)
			}
			if got := a.answered(); !slices.Equal(got, []string{"cancel"}) {
				t.Errorf("the tool saw %q, want cancel", got)
			}
		})
	}
}

// Without the option the elicitor in ctx is asked, and the definitions are
// the server's own: no mcp_continue, and strict where the server's are.
// With it every tool gets mcp_continue and no longer is strict, but one with
// an argument of its own of that name, which keeps its definition.
func TestQuestionsAndDefinitions(t *testing.T) {
	a := &asker{}
	srv, _ := askingServer(t, a)
	env := toolEnv(t)
	local, err := InProcess(env, a.set())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	server, err := local.Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		on   bool
	}{{"off", false}, {"on", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := askingRemote(t, srv, ConnectOptions{QuestionsAsResults: tc.on})
			got, err := r.Tools(context.Background())
			if err != nil || len(got) != len(server) {
				t.Fatalf("%d tools, %v; want %d", len(got), err, len(server))
			}
			strict := map[string]bool{}
			for i, tl := range got {
				name := tl.Name()
				strict[name] = tl.Definition.Strict != nil && *tl.Definition.Strict
				want, have := jsonOf(t, server[i].Definition), jsonOf(t, tl.Definition)
				if !tc.on || name == "own" {
					if !reflect.DeepEqual(have, want) {
						t.Errorf("%s: definition %v, want the server's %v", name, have, want)
					}
					continue
				}
				params := have.(map[string]any)["parameters"].(map[string]any)
				props := params["properties"].(map[string]any)
				if props[mcpclient.ContinueArgument] == nil {
					t.Errorf("%s has no %s: %v", name, mcpclient.ContinueArgument, have)
				}
				delete(props, mcpclient.ContinueArgument)
				delete(have.(map[string]any), "strict")
				delete(want.(map[string]any), "strict")
				if !reflect.DeepEqual(have, want) {
					t.Errorf("%s: definition but for %s is %v, want %v", name, mcpclient.ContinueArgument, have, want)
				}
			}
			want := map[string]bool{"ask": false, "strictask": !tc.on, "own": true, "write": false}
			for _, tl := range server {
				if tl.Name() == "write" {
					want["write"] = !tc.on && tl.Definition.Strict != nil && *tl.Definition.Strict
				}
			}
			if !reflect.DeepEqual(strict, want) {
				t.Errorf("strict %v, want %v", strict, want)
			}
			if tc.on {
				return
			}
			var asked int
			ctx := agenttool.ContextWithElicitor(context.Background(), func(context.Context, agenttool.Elicitation) (agenttool.Answer, error) {
				asked++
				return agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`{"pick":"b"}`)}, nil
			})
			res, err := r.Call(ctx, callWith("ask", `{}`))
			if err != nil || asked != 1 || !strings.Contains(res.Output.String(), `ask was told accept {"pick":"b"}`) {
				t.Errorf("ask = %q, %v; the elicitor was asked %d times", res.Output.String(), err, asked)
			}
		})
	}
}

func jsonOf(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// RefuseQuestions answers a question decline before the model sees it.
func TestARefusedQuestionIsDeclined(t *testing.T) {
	a := &asker{}
	srv, _ := askingServer(t, a)
	var asked []string
	r := askingRemote(t, srv, ConnectOptions{QuestionsAsResults: true, RefuseQuestions: func(_ context.Context, q agenttool.Elicitation) bool {
		asked = append(asked, q.Message)
		return true
	}})
	res, err := r.Call(noElicitor(t, context.Background()), callWith("ask", `{}`))
	out := res.Output.String()
	if err != nil || !strings.Contains(out, "refused by this harness") || !strings.Contains(out, "ask was told decline") || tokenRE.MatchString(out) {
		t.Errorf("ask = %q, %v", out, err)
	}
	if got := a.answered(); !slices.Equal(got, []string{"decline"}) || !slices.Equal(asked, []string{"Which?"}) {
		t.Errorf("the tool saw %q, the predicate %q", got, asked)
	}
}

// RefuseQuestions without QuestionsAsResults is an error before anything is
// dialed.
func TestRefuseQuestionsAloneIsAnError(t *testing.T) {
	o := ConnectOptions{Name: "workspace-mcp", Version: "test", RefuseQuestions: func(context.Context, agenttool.Elicitation) bool { return true }}
	for _, tc := range []struct {
		name string
		open func(t *testing.T) error
	}{
		{"Connect", func(t *testing.T) error {
			_, ct := sdk.NewInMemoryTransports() // nothing serves it: a client that tried would wait
			_, err := Connect(context.Background(), ct, o)
			return err
		}},
		{"Dial", func(t *testing.T) error {
			_, err := Dial(context.Background(), func(context.Context) (sdk.Transport, error) {
				t.Error("dialed")
				return nil, errors.New("dialed")
			}, o)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.open(t)
			if err == nil || !strings.Contains(err.Error(), "RefuseQuestions is set without QuestionsAsResults") || errors.Is(err, errNotExecutor) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// The facts of a call that carries mcp_continue are those of the call without
// it, read one at a time or in a batch: the rewrite keeps the argument, and
// the stamped call that carries it runs.
func TestTheFactsOfAnAnsweringCall(t *testing.T) {
	a := &asker{}
	srv, dir := askingServer(t, a)
	r := askingRemote(t, srv, ConnectOptions{QuestionsAsResults: true})
	ctx := noElicitor(t, context.Background())
	const args = `{"path":"out.txt","content":"written\n"}`

	first, err := r.Facts(ctx, callWith("write", args))
	if err != nil || !strings.Contains(string(first.Rewrite), `"stamp"`) {
		t.Fatalf("facts: %+v, %v", first, err)
	}
	res, err := r.Call(ctx, callWith("write", string(first.Rewrite)))
	answer := answering(t, res, err, `{"action":"accept"}`)
	if _, err := os.Stat(filepath.Join(dir, "out.txt")); err == nil {
		t.Fatal("written before the answer")
	}

	answeringArgs := with(t, args, mcpclient.ContinueArgument, answer)
	plainCall, continued := callWith("write", args), callWith("write", answeringArgs)
	one, err := r.Facts(ctx, continued)
	if err != nil {
		t.Fatal(err)
	}
	batch, errs, err := r.BatchFacts(ctx, []Call{plainCall, continued})
	if err != nil || errs[0] != nil || errs[1] != nil {
		t.Fatal(err, errs)
	}
	for name, got := range map[string]agenttool.Facts{"Facts": one, "BatchFacts": batch[1]} {
		want := batch[0]
		var rewrite map[string]any
		if err := json.Unmarshal(got.Rewrite, &rewrite); err != nil || rewrite[mcpclient.ContinueArgument] == nil {
			t.Fatalf("%s: the rewrite %s does not keep %s: %v", name, got.Rewrite, mcpclient.ContinueArgument, err)
		}
		delete(rewrite, mcpclient.ContinueArgument)
		if !reflect.DeepEqual(any(rewrite), jsonOf(t, want.Rewrite)) {
			t.Errorf("%s: rewrite but for %s %v, want %s", name, mcpclient.ContinueArgument, rewrite, want.Rewrite)
		}
		got.Rewrite, want.Rewrite = nil, nil
		if !reflect.DeepEqual(got, want) || len(got.Calls) == 0 {
			t.Errorf("%s: facts %+v, want those without it %+v", name, got, want)
		}
	}

	res, err = r.Call(ctx, callWith("write", string(one.Rewrite)))
	if err != nil {
		t.Fatalf("the stamped answering call: %q, %v", res.Output.String(), err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "out.txt")); err != nil || string(b) != "written\n" {
		t.Errorf("out.txt = %q, %v; the call answered %q", b, err, res.Output.String())
	}
}

// A call that runs as a task asks nobody with QuestionsAsResults: its
// question is answered cancel and the task's message says so.
func TestATasksQuestionIsCancelled(t *testing.T) {
	a := &asker{}
	asTask := func(toolset.Env) (toolset.Set, error) {
		tl := agenttool.NewFunc("later", "Ask from a task.", json.RawMessage(`{"type":"object"}`), func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTaskFunc(ctx, func(ctx context.Context) (agenttool.Result, error) {
				got, err := a.ask(ctx)
				if err != nil {
					return agenttool.Result{}, err
				}
				return agenttool.Text("told " + string(got.Action)), nil
			}, func(agenttool.Task) agenttool.Result { return agenttool.Text("started") })
		})
		return toolset.Set{ID: acmeSet, Version: "1", Tools: []agenttool.Tool{tl}}, nil
	}
	srv := serverOver(t, t.TempDir(), testDescriptor, asTask)
	r := askingRemote(t, srv, ConnectOptions{QuestionsAsResults: true})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = agenttool.ContextWithTasks(noElicitor(t, ctx), &agenttool.LocalTasks{})
	res, err := r.Call(ctx, callWith("later", `{}`))
	if err != nil || res.Task == nil {
		t.Fatalf("later = %+v, %v; want a task", res, err)
	}
	select {
	case <-res.Task.Done():
	case <-ctx.Done():
		t.Fatal("the task did not end")
	}
	st, err := res.Task.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Message, "answered cancel") {
		t.Errorf("the task's message %q does not say its question was cancelled", st.Message)
	}
	if got := a.answered(); !slices.Equal(got, []string{"cancel"}) {
		t.Errorf("the tool saw %q, want cancel", got)
	}
}

// A question waiting when the connection is lost cannot be answered after
// it: the new connection has none waiting, and says so. The redial itself is
// accepted, since its definitions are the first connection's.
func TestAQuestionDoesNotOutliveItsConnection(t *testing.T) {
	a := &asker{}
	srv, _ := askingServer(t, a)
	b := &pipeBox{t: t, srvs: []connector{srv}}
	var w warned
	ctx := context.Background()
	r, err := Dial(ctx, b.dial, ConnectOptions{Name: "workspace-mcp", Version: "test", Warn: w.warn, QuestionsAsResults: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	res, err := r.Call(ctx, callWith("ask", `{}`))
	answer := answering(t, res, err, `{"action":"accept"}`)
	b.cut(0)
	waitLost(t, r)

	res, err = r.Call(ctx, callWith("ask", with(t, `{}`, mcpclient.ContinueArgument, answer)))
	if err == nil || !res.IsError || !strings.Contains(err.Error(), "that question is no longer waiting") || errors.Is(err, ErrChanged) || strings.Contains(err.Error(), "may or may not have run") {
		t.Errorf("answering after the redial: %+v, %v", res, err)
	}
	if n := b.dialed(); n != 2 {
		t.Errorf("%d dials, want 2", n)
	}
	if got := w.String(); !strings.Contains(got, "reconnected") {
		t.Errorf("warned %q", got)
	}
	if got := a.answered(); len(got) != 0 {
		t.Errorf("the tool saw %q", got)
	}
	res, err = r.Call(ctx, callWith("ask", `{}`))
	tokenOf(t, res, err)
}

// A call that answers a question and that mcpclient refuses is not sent, so
// it is returned as it is: the connection is not probed, and one that would
// fail the probe does not make it a call that may have run. So is the stop of
// a call the server kept asking.
func TestARefusedAnswerIsReturnedAsItIs(t *testing.T) {
	nag := func(a *asker) toolset.Builder {
		return func(toolset.Env) (toolset.Set, error) {
			return toolset.Set{ID: acmeSet, Version: "1", Tools: []agenttool.Tool{
				a.asking("ask", `{"type":"object","properties":{"target":{"type":"string"}}}`),
				agenttool.NewFunc("nag", "Ask for ever.", json.RawMessage(`{"type":"object"}`), func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
					for {
						got, err := a.ask(ctx)
						if err != nil || got.Action != agenttool.ActionAccept {
							return agenttool.Text("stopped"), err
						}
					}
				}),
			}}, nil
		}
	}
	for _, tc := range []struct {
		name, args, want string
	}{
		{"an unknown token", `{"mcp_continue":{"request":"0000","answers":{}}}`, "no longer waiting"},
		{"changed arguments", `{"target":"prod","mcp_continue":{"request":"%s","answers":{}}}`, "must be the same as the first call's"},
		{"bad answers", `{"mcp_continue":{"request":"%s","answers":{"nothing":{"action":"accept"}}}}`, "the answers were not sent"},
		{"asked too often", "", "the server kept asking for input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &asker{}
			srv := serverOver(t, t.TempDir(), testDescriptor, nag(a))
			var gone atomic.Bool
			var pings atomic.Int32
			srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
				return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
					if method == "ping" && gone.Load() {
						pings.Add(1)
						return nil, errors.New("gone")
					}
					return next(ctx, method, req)
				}
			})
			r := askingRemote(t, srv, ConnectOptions{QuestionsAsResults: true})
			ctx := noElicitor(t, context.Background())
			var res agenttool.Result
			var err error
			if tc.args == "" {
				res, err = r.Call(ctx, callWith("nag", `{}`))
				for i := 0; err == nil && i < 20; i++ {
					gone.Store(i >= 7) // the eighth answer is the one that is stopped
					res, err = r.Call(ctx, callWith("nag", with(t, `{}`, mcpclient.ContinueArgument, answering(t, res, err, `{"action":"accept"}`))))
				}
			} else {
				first, ferr := r.Call(ctx, callWith("ask", `{}`))
				args := tc.args
				if strings.Contains(args, "%s") {
					args = fmt.Sprintf(args, tokenOf(t, first, ferr))
				}
				gone.Store(true)
				res, err = r.Call(ctx, callWith("ask", args))
			}
			if err == nil || !res.IsError || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "may or may not have run") {
				t.Errorf("the refused call: %+v, %v", res, err)
			}
			if n := pings.Load(); n != 0 {
				t.Errorf("the connection was probed %d times", n)
			}
		})
	}
}

// An answering call in flight when the connection is lost may have run, and
// says so: the answers were sent.
func TestAnAnswerCutInFlightMayHaveRun(t *testing.T) {
	started := make(chan struct{})
	a := &asker{}
	set := func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{ID: acmeSet, Version: "1", Tools: []agenttool.Tool{
			agenttool.NewFunc("slowly", "Ask, then work.", json.RawMessage(`{"type":"object"}`), func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
				if _, err := a.ask(ctx); err != nil {
					return agenttool.Result{}, err
				}
				close(started)
				<-ctx.Done()
				return agenttool.Result{}, ctx.Err()
			}),
		}}, nil
	}
	b := &pipeBox{t: t, srvs: []connector{serverOver(t, t.TempDir(), testDescriptor, set)}}
	ctx := context.Background()
	r, err := Dial(ctx, b.dial, ConnectOptions{Name: "workspace-mcp", Version: "test", QuestionsAsResults: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	res, err := r.Call(ctx, callWith("slowly", `{}`))
	answer := answering(t, res, err, `{"action":"accept"}`)
	errc := make(chan error, 1)
	go func() {
		_, err := r.Call(ctx, callWith("slowly", with(t, `{}`, mcpclient.ContinueArgument, answer)))
		errc <- err
	}()
	woken(t, started)
	b.cut(0)
	select {
	case err := <-errc:
		if err == nil || !strings.Contains(err.Error(), "may or may not have run") {
			t.Errorf("the cut answering call: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cut call did not return")
	}
}
