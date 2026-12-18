package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// runBash runs one bash call, collecting the progress it reports: the
// windows of output as they arrive, before the final result.
func runBash(t *testing.T, dir, command string) (partial []string, result string, err error) {
	t.Helper()
	var mu sync.Mutex
	args, _ := json.Marshal(map[string]string{"command": command})
	b := Bash(newWS(t, dir))
	c := agenttool.Call{
		ID:   "call_1",
		Args: args,
		OnUpdate: func(r agenttool.Result) {
			mu.Lock()
			partial = append(partial, r.Output.String())
			mu.Unlock()
		},
	}
	res, err := b.Execute(context.Background(), c)
	mu.Lock()
	defer mu.Unlock()
	return partial, Text(res), err
}

func TestBashReportsItsOutputWhileItRuns(t *testing.T) {
	// The first line arrives long before the command ends, so it is
	// reported while the call runs and again in the final result; a
	// front sees the command working instead of silent for the second
	// it takes.
	partial, result, err := runBash(t, t.TempDir(), "echo one; sleep 1; echo two")
	if err != nil {
		t.Fatal(err)
	}
	if len(partial) == 0 {
		t.Fatal("no progress reported while the command ran")
	}
	if !strings.Contains(partial[0], "one") || strings.Contains(partial[0], "two") {
		t.Errorf("the first report is not the first output:\n%q", partial)
	}
	if !strings.Contains(result, "one") || !strings.Contains(result, "two") || !strings.Contains(result, "[exit 0]") {
		t.Errorf("the result is not the whole output:\n%q", result)
	}
}

func TestBashProgressIsWindowedAndBounded(t *testing.T) {
	// A command that prints for a while reports every progressEvery,
	// and no report holds more than progressBytes.
	var b strings.Builder
	for i := 0; i < 20; i++ {
		b.WriteString("echo line; sleep 0.05; ")
	}
	partial, _, err := runBash(t, t.TempDir(), strings.TrimSuffix(b.String(), "; "))
	if err != nil {
		t.Fatal(err)
	}
	if len(partial) < 2 {
		t.Errorf("got %d reports over a second of output, want the first and at least one more", len(partial))
	}
	for i, p := range partial {
		if len(p) > progressBytes {
			t.Errorf("report %d holds %d bytes, want at most %d", i, len(p), progressBytes)
		}
	}
	if !strings.Contains(partial[len(partial)-1], "line") {
		t.Errorf("the last report is not the command's output:\n%q", partial[len(partial)-1])
	}
}

// A workspace with no bash says so as the call's output, which the
// model reads and can act on (the file tools still work), rather than
// failing every call with exec's error (#143). No sh fallback: the
// analyzer and the stamp read bash's grammar.
func TestBashSaysWhenTheWorkspaceHasNoBash(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, result, err := runBash(t, t.TempDir(), "ls")
	if err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	if !strings.Contains(result, "this workspace has no bash") || !strings.Contains(result, "read, write and edit still work") {
		t.Errorf("the model is told %q", result)
	}
}

// A command that leaves a job running in the background with the
// output open ends the call after the workspace's wait with what it
// printed and a note that the job is still running, not with exec's
// WaitDelay error (#153, the bash half).
func TestBashSaysABackgroundJobHeldItsOutput(t *testing.T) {
	_, result, err := runBash(t, t.TempDir(), "sleep 5 & echo started")
	if err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	if !strings.Contains(result, "started") || !strings.Contains(result, "still holds its output") {
		t.Errorf("the model is told %q", result)
	}
}

// runBashWith is one bash call over dir built with opts.
func runBashWith(t *testing.T, dir, command string, opts ...BashOption) (string, error) {
	t.Helper()
	args, _ := json.Marshal(map[string]string{"command": command})
	res, err := Bash(newWS(t, dir), opts...).Execute(context.Background(), agenttool.Call{ID: "call_1", Args: args})
	return Text(res), err
}

// WithOneShot adds the rule that a call's processes end with it to the
// description and replaces the note that a process left running keeps
// running. Without it, both say what a call's processes do where the
// workspace outlives the call.
func TestBashOneShotChangesTheDescriptionAndTheNote(t *testing.T) {
	const rule = "anything it leaves running, including a job started with `&`, is killed"
	const escape = "use setsid or nohup to escape that"
	plain := Bash(newWS(t, t.TempDir())).Description()
	oneShot := Bash(newWS(t, t.TempDir()), WithOneShot()).Description()
	if strings.Contains(plain, rule) || strings.Contains(plain, "end when the call returns") || strings.Contains(plain, escape) {
		t.Errorf("the default description says the processes end with the call: %q", plain)
	}
	if !strings.HasPrefix(oneShot, plain+" ") || !strings.Contains(oneShot, rule) || !strings.Contains(oneShot, escape) {
		t.Errorf("the one-shot description is %q, want the default's sentences, the rule and the setsid or nohup warning", oneShot)
	}

	const held = "sleep 5 & echo started"
	note, err := runBashWith(t, t.TempDir(), held)
	if err != nil {
		t.Fatalf("the default call failed: %v", err)
	}
	if !strings.Contains(note, "started") || !strings.Contains(note, "keeps running after this call") || strings.Contains(note, "end when the call returns") {
		t.Errorf("the default note is %q", note)
	}
	note, err = runBashWith(t, t.TempDir(), held, WithOneShot())
	if err != nil {
		t.Fatalf("the one-shot call failed: %v", err)
	}
	if !strings.Contains(note, "started") || !strings.Contains(note, "this call's processes end when the call returns") || !strings.Contains(note, rule) || !strings.Contains(note, escape) || strings.Contains(note, "keeps running after this call") {
		t.Errorf("the one-shot note is %q", note)
	}
}

// runBashIn is runBash in ws.
func runBashIn(t *testing.T, ws workspace.Workspace, command string) (string, error) {
	t.Helper()
	args, _ := json.Marshal(map[string]string{"command": command})
	res, err := Bash(NewFiles(ws)).Execute(context.Background(), agenttool.Call{ID: "call_1", Args: args})
	return Text(res), err
}

// A workspace's refusals are kinds every backend gives and every wire
// carries (agentworkspace v0.0.12): a missing bash is fs.ErrNotExist
// and a command cut short, whatever its status, ErrCutShort with the
// status. So bash says the same to the model on this machine and over
// a served workspace, and a background job's note gives the command's
// own exit code, not 0.
func TestBashSaysTheSameOverAWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(*testing.T, workspace.Workspace) workspace.Workspace
	}{
		{"local", func(_ *testing.T, ws workspace.Workspace) workspace.Workspace { return ws }},
		{"served", served},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, err := workspace.NewLocal(t.TempDir(), []string{"PATH=" + t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { local.Close() })
			result, err := runBashIn(t, tc.wrap(t, local), "ls")
			if err != nil {
				t.Fatalf("no bash: the call failed: %v", err)
			}
			if result != noBashOutput {
				t.Errorf("no bash: the model is told %q", result)
			}

			local, err = workspace.NewLocal(t.TempDir(), DefaultEnv(nil))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { local.Close() })
			result, err = runBashIn(t, tc.wrap(t, local), "sleep 5 & echo started; exit 3")
			if err != nil {
				t.Fatalf("cut short: the call failed: %v", err)
			}
			if !strings.Contains(result, "started") || !strings.Contains(result, "[exit 3; ") || !strings.Contains(result, "still holds its output") {
				t.Errorf("cut short: the model is told %q", result)
			}
		})
	}
}

// A command that exits non-zero or is killed by its timeout is an error
// result, with the text a good end has; exit 0 is not, and neither is a
// call that failed outright (those are Go errors, unchanged). A command
// that left a job running is judged by its own status.
func TestBashFlagsAFailedCommandAndLeavesItsTextAlone(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		timeout       int
		want          string // in the text
		isError       bool
		goErr         bool
	}{
		{name: "exit 0", command: "echo hi", want: "hi\n[exit 0]"},
		{name: "exit 1", command: "echo hi; exit 1", want: "hi\n[exit 1]", isError: true},
		{name: "exit 3", command: "exit 3", want: "[exit 3]", isError: true},
		{name: "killed by a signal", command: "kill -9 $$", want: "[exit -1]", isError: true},
		{name: "timeout", command: "sleep 30", timeout: 1, want: "[killed after 1s]", isError: true},
		{name: "left a job running, exit 0", command: "sleep 5 & echo started", want: "[exit 0; a process it left running"},
		{name: "left a job running, exit 3", command: "sleep 5 & echo started; exit 3", want: "[exit 3; a process it left running", isError: true},
		{name: "no command", command: " ", goErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := map[string]any{"command": tc.command}
			if tc.timeout > 0 {
				m["timeout_seconds"] = tc.timeout
			}
			args, _ := json.Marshal(m)
			res, err := Bash(newWS(t, t.TempDir())).Execute(context.Background(), agenttool.Call{ID: "c", Args: args})
			if (err != nil) != tc.goErr {
				t.Fatalf("err = %v, want error %v", err, tc.goErr)
			}
			if tc.goErr {
				return
			}
			if text := Text(res); !strings.Contains(text, tc.want) || strings.HasPrefix(text, "Error") {
				t.Errorf("text %q, want it to hold %q and no Error prefix", text, tc.want)
			}
			if res.IsError != tc.isError {
				t.Errorf("IsError = %v, want %v", res.IsError, tc.isError)
			}
		})
	}
}
