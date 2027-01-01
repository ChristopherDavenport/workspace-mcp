package connect

// serve --holds with --servers: the holder has the variables the servers name as
// secrets, gives each to its server alone, and says when a later serve has
// another value.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// AsTestServer, set in a declared server's variables, makes the test binary an
// MCP server whose one tool says what it was given (main_test.go).
const AsTestServer = "WSMCP_TEST_SERVER"

// The variables the server "named" names: one whose name looks like a
// credential's, which a holder would not keep of itself, and one whose does
// not, which its commands would get.
const (
	HeldToken = "WSMCP_HELD_TOKEN"
	HeldPlain = "WSMCP_HELD"
)

// Digests is what the server says of the values it has.
func Digests(token, plain string) string {
	return fmt.Sprintf("token=%x plain=%x", sha256.Sum256([]byte(token)), sha256.Sum256([]byte(plain)))
}

const (
	tokenOne, tokenTwo = "token-one-0123456789", "token-two-0123456789"
	plainOne           = "plain-one-0123456789"
)

// values is the environment of a serve that has the two variables.
func values(token, plain string) []string {
	return []string{HeldToken + "=" + token, HeldPlain + "=" + plain}
}

// namedServers is a --servers file, outside any served directory: "named" with
// the two variables as its secrets, and "other" with none.
func namedServers(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	must(t, err)
	env := map[string]string{AsTestServer: "1"}
	body, err := json.Marshal(map[string]any{"servers": []map[string]any{
		{"name": "named", "command": self, "env": env, "secrets": []string{HeldToken, HeldPlain}},
		{"name": "other", "command": self, "env": env},
	}})
	must(t, err)
	file := filepath.Join(t.TempDir(), "servers.json")
	must(t, os.WriteFile(file, body, 0o600))
	return file
}

// gave starts the server name over r, as a client does, and says what it was
// given.
func gave(t *testing.T, r *Remote, name string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	var log syncBuffer
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "test"}, nil)
	cs, err := c.Connect(ctx, mcpworkspace.ServerTransport(r, name, &log), nil)
	if err != nil {
		t.Fatalf("%s: %v (%s)", name, err, log.String())
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "given"})
	if err != nil || len(res.Content) != 1 {
		t.Fatalf("%s: %+v %v (%s)", name, res, err, log.String())
	}
	return res.Content[0].(*sdk.TextContent).Text
}

// The server a serve --holds declares is given what it names, before and after
// the connection is joined again; no command, process or other server is, and
// no other credential reaches the holder.
func TestAHolderGivesAServerWhatItNamesAndNothingElseDoes(t *testing.T) {
	holders(t)
	dir := realDir(t)
	p := &programs{}
	env := append(values(tokenOne, plainOne), "WSMCP_ELSE_TOKEN=else-0123456789")
	r, err := dialHeld(t, p.serve(dir, env, "--processes", "--servers="+namedServers(t)), "work")
	must(t, err)
	holder := holderOf(t, r)
	check := func(when string) {
		t.Helper()
		if got, want := gave(t, r, "named"), Digests(tokenOne, plainOne); got != want {
			t.Errorf("%s, the server that names them has %q, want %q", when, got, want)
		}
		if got, want := gave(t, r, "other"), Digests("", ""); got != want {
			t.Errorf("%s, another server has %q, want neither", when, got)
		}
		res, err := r.Exec(context.Background(), workspace.Command{Args: []string{"env"}})
		must(t, err)
		for what, out := range map[string]string{"a command": ran(t, r, "env"), "a process": string(res.Stdout)} {
			if !strings.Contains(out, "PATH=") {
				t.Errorf("%s, %s has no PATH: %q", when, what, out)
			}
			for _, not := range []string{HeldPlain, tokenOne, plainOne, "else-0123456789"} {
				if strings.Contains(out, not) {
					t.Errorf("%s, %s sees %s", when, what, not)
				}
			}
		}
	}
	check("at first")
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(holder) + "/environ")
		must(t, err)
		has := strings.Split(string(b), "\x00")
		for _, want := range values(tokenOne, plainOne) {
			if !slices.Contains(has, want) {
				t.Errorf("the holder has no %s", want)
			}
		}
		if strings.Contains(string(b), "else-0123456789") {
			t.Error("the holder has a credential no server names")
		}
	}

	h := &holding{t: t, dir: dir}
	task, _ := h.start(r, "job")
	must(t, syscall.Kill(-p.started()[0], syscall.SIGKILL))
	until(t, "the Remote connects again", func() bool { return len(p.started()) == 2 && !down(r) })
	check("after joining again")
	if got := holderOf(t, r); got != holder {
		t.Errorf("another holder, %d, not %d", got, holder)
	}
	h.end("job")
	succeeded(t, task, "job-ended")
	if said := p.said.String(); strings.Contains(said, "differs") {
		t.Errorf("the same values, and it says %q", said)
	}
	must(t, r.End(context.Background()))
}

// While the holder has a hold, a serve with a renewed value is taken and told
// the variable's name: the hold and what it keeps stay, and the server goes on
// with the old value until the holder ends.
func TestARenewedValueIsTakenWhileTheHolderHasAHold(t *testing.T) {
	cache := holders(t)
	dir := realDir(t)
	p := &programs{}
	file := namedServers(t)
	serve := func(env []string) Dialer { return p.serve(dir, env, "--processes", "--servers="+file) }
	one, err := dialHeld(t, serve(values(tokenOne, plainOne)), "work")
	must(t, err)
	holder := holderOf(t, one)
	h := &holding{t: t, dir: dir}
	task, command := h.start(one, "job")
	// The client leaves, and the task ends while it is away: nothing runs.
	must(t, one.Close())
	h.end("job")
	until(t, "the command ends", func() bool { return dead(command) })
	time.Sleep(300 * time.Millisecond) // and the holder has seen it

	// told is what dialing id with env made the programs say.
	told := func(env []string, id string) (*Remote, string) {
		t.Helper()
		before := len(p.said.String())
		r, err := dialHeld(t, serve(env), id)
		must(t, err)
		if got := holderOf(t, r); got != holder {
			t.Fatalf("another holder, %d, not %d", got, holder)
		}
		return r, p.said.String()[before:]
	}
	again, said := told(values(tokenTwo, plainOne), "work")
	if hold, ok := again.Hold(); !ok || !hold.Found {
		t.Errorf("the hold: %+v %v, want the one there was", hold, ok)
	}
	want := "serve: " + HeldToken + " differs from what the holder of this workspace (process " + strconv.Itoa(holder) + ") was started with; its server keeps the old value until the holder ends\n"
	if !strings.HasSuffix(said, want) || strings.Count(said, "differs") != 1 {
		t.Errorf("it says %q, want once %q", said, want)
	}
	found, err := resumeBackground(again, task)
	must(t, err)
	succeeded(t, found, "job-ended")
	if got, want := gave(t, again, "named"), Digests(tokenOne, plainOne); got != want {
		t.Errorf("the server has %q, want the values of the holder's start %q", got, want)
	}
	// A variable the serve lacks is no difference.
	lacking, said := told([]string{HeldToken + "=" + tokenOne}, "lacking")
	if strings.Contains(said, "holder of this workspace") {
		t.Errorf("without a variable, it says %q", said)
	}
	same, said := told(values(tokenOne, plainOne), "same")
	if strings.Contains(said, "holder of this workspace") {
		t.Errorf("the same values, and it says %q", said)
	}

	logs, err := filepath.Glob(filepath.Join(cache, "workspace-mcp", "hold", "*.log"))
	must(t, err)
	all := p.said.String()
	for _, path := range logs {
		b, err := os.ReadFile(path)
		must(t, err)
		all += string(b)
	}
	for _, value := range []string{tokenOne, tokenTwo, plainOne} {
		if strings.Contains(all, value) {
			t.Errorf("%s is in what was said or logged:\n%s", value, all)
		}
	}

	for _, r := range []*Remote{again, lacking, same} {
		must(t, r.End(context.Background()))
	}
	until(t, "the holder ends with its last hold", func() bool { return dead(holder) })
	next, err := dialHeld(t, serve(values(tokenTwo, plainOne)), "work")
	must(t, err)
	if got, want := gave(t, next, "named"), Digests(tokenTwo, plainOne); got != want {
		t.Errorf("the next holder's server has %q, want %q", got, want)
	}
	must(t, next.End(context.Background()))
}

// A serve with a variable that the holder was started without is taken and told
// that the server which names it does not start.
func TestAHolderStartedWithoutAValueSaysSo(t *testing.T) {
	holders(t)
	dir := realDir(t)
	p := &programs{}
	file := namedServers(t)
	serve := func(env []string) Dialer { return p.serve(dir, env, "--processes", "--servers="+file) }
	first, err := dialHeld(t, serve([]string{HeldPlain + "=" + plainOne}), "work")
	must(t, err)
	holder := holderOf(t, first)
	before := len(p.said.String())
	next, err := dialHeld(t, serve(values(tokenOne, plainOne)), "next")
	must(t, err)
	if got := holderOf(t, next); got != holder {
		t.Fatalf("another holder, %d, not %d", got, holder)
	}
	want := "serve: the holder of this workspace (process " + strconv.Itoa(holder) + ") was started without " + HeldToken + ", so the server that names it does not start until the holder ends\n"
	if said := p.said.String()[before:]; !strings.HasSuffix(said, want) {
		t.Errorf("it says %q, want %q", said, want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	var log syncBuffer
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "test"}, nil)
	if cs, err := c.Connect(ctx, mcpworkspace.ServerTransport(next, "named", &log), nil); err == nil {
		cs.Close()
		t.Error("the server started without its variable")
	}
	must(t, first.End(context.Background()))
	must(t, next.End(context.Background()))
}

// With no connection and no hold there, a holder still takes a serve that lacks
// a variable or has another value, and its server works for the next one.
func TestAHolderWithNoHoldTakesAServeOfOtherValues(t *testing.T) {
	cache := holders(t)
	dir := realDir(t)
	p := &programs{}
	file := namedServers(t)
	serve := func(env []string) Dialer { return p.serve(dir, env, "--processes", "--servers="+file) }
	// Such a holder stays a second after its last connection, which is how long
	// a program under -race waits before it exits unless told not to. A try in
	// which the holder had ended before the next serve came is made again.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	until(t, "one holder takes them all", func() bool {
		until(t, "no holder runs", func() bool { return len(running(cache)) == 0 })
		first, err := dialHeld(t, serve(values(tokenOne, plainOne)), "")
		must(t, err)
		holder := holderOf(t, first)
		must(t, first.Close())
		for _, next := range []struct {
			env  []string
			says string
		}{
			{nil, ""},
			{values(tokenTwo, plainOne), HeldToken + " differs"},
			{values(tokenOne, plainOne), ""},
		} {
			before := len(p.said.String())
			r, err := dialHeld(t, serve(next.env), "")
			must(t, err)
			if holderOf(t, r) != holder {
				must(t, r.Close())
				return false
			}
			said := p.said.String()[before:]
			if next.says == "" && strings.Contains(said, "holder of this workspace") || !strings.Contains(said, next.says) {
				t.Errorf("it says %q, want %q", said, next.says)
			}
			if got, want := gave(t, r, "named"), Digests(tokenOne, plainOne); got != want {
				t.Errorf("the server has %q, want %q", got, want)
			}
			must(t, r.Close())
		}
		return true
	})
}
