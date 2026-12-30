package redact

import (
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentredact/secrets"
)

// sink keeps each write by itself. It is read once the writer has passed on
// what it has (passed, flush).
type sink struct{ writes []string }

func (s *sink) Write(p []byte) (int, error) {
	s.writes = append(s.writes, string(p))
	return len(p), nil
}

func (s *sink) String() string { return strings.Join(s.writes, "") }

// passed waits until w has written all that it does not hold.
func passed(w *writer) {
	w.mu.Lock()
	busy := w.busy
	w.mu.Unlock()
	if busy != nil {
		<-busy
	}
}

const pem = "-----BEGIN KEY-----\nMIIEvQIBADANBgkqhkiG\r\n9w0BAQEFAASCBKcwggSj\nab==\n-----END KEY-----\n"

// account is a service account's file as a cloud writes it: the key is one line, with its
// newlines escaped.
const account = `{
  "type": "service_account",
  "private_key": "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG\n-----END PRIVATE KEY-----\n",
  "client_email": "robot@example.iam.gserviceaccount.com"
}
`

// A PEM block's BEGIN and END lines are no secret, and every server that reads a key
// prints them; its other lines are redacted, and of a JSON file the lines as it has them.
func TestPEMArmourIsNoPart(t *testing.T) {
	const body = "MIIEvQIBADANBgkqhkiG"
	const oneLine = `-----BEGIN KEY-----\n` + body + `\n-----END KEY-----`
	for _, tc := range []struct{ name, value, in, want string }{
		{"a key's armour", pem, "-----BEGIN KEY-----\n-----END KEY-----\n", "-----BEGIN KEY-----\n-----END KEY-----\n"},
		{"a key's lines", pem, "> " + body + "\n", "> [REDACTED S]\n"},
		{"armour with space around it", " -----BEGIN KEY-----\r\n" + body, "-----BEGIN KEY-----\n", "-----BEGIN KEY-----\n"},
		{"a key escaped into one line", oneLine, "is " + oneLine + ".", "is [REDACTED S]."},
		{"an account's line", account, `"type": "service_account",`, "[REDACTED S]"},
		{"a word of a line", account, "no service_account here", "no service_account here"},
		{"an account's key line", account, strings.Split(account, "\n")[2], "[REDACTED S]"},
		{"the armour of the key in it", account, "-----BEGIN PRIVATE KEY-----\n", "-----BEGIN PRIVATE KEY-----\n"},
		{"a secret where the label stands", "-----BEGIN hunter2-----\n" + body, "-----BEGIN hunter2-----\n", "[REDACTED S]\n"},
		{"the whole of it", account, account + ".", "[REDACTED S]."},
	} {
		var out sink
		w := newWriter(map[string]string{"S": tc.value}, &out)
		io.WriteString(w, tc.in)
		w.flush()
		if got := out.String(); got != tc.want {
			t.Errorf("%s: passed on %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Without secrets nothing waits for a newline: a prompt is passed on as it is
// written. Only a character cut in two waits, for its other half.
func TestAWriterWithoutSecretsHoldsNothing(t *testing.T) {
	var out sink
	w := newWriter(nil, &out)
	for _, s := range []string{"Open https://example.com/\x1b", "10%\r", "20%\r", "caf\xc3", "\xa9: "} {
		io.WriteString(w, s)
		passed(w)
	}
	if want := []string{"Open https://example.com/", "10%", "20%", "caf", "é: "}; !slices.Equal(out.writes, want) {
		t.Errorf("passed on %q, want %q", out.writes, want)
	}
	io.WriteString(w, "\xe2\x82")
	w.flush()
	if !strings.HasSuffix(out.String(), "\uFFFD") {
		t.Errorf("a character the server never finished: %q", out.String())
	}
}

// With secrets, only what may be the start of one waits.
func TestAWriterHoldsTheStartOfASecret(t *testing.T) {
	const key = "tok-12345678"
	for _, tc := range []struct {
		name        string
		values      map[string]string
		in          []string
		before, end string
	}{
		{"a prompt", map[string]string{"S": key}, []string{"Password: "}, "Password: ", "Password: "},
		{"a start", map[string]string{"S": key}, []string{"sent tok-123"}, "sent ", "sent tok-123"},
		{"a start that was none", map[string]string{"S": key}, []string{"sent tok-", "x"}, "sent tok-x", "sent tok-x"},
		{"a value cut in two", map[string]string{"S": key}, []string{"sent tok-123", "45678 ok"}, "sent [REDACTED S] ok", "sent [REDACTED S] ok"},
		{"a control character inside", map[string]string{"S": key}, []string{"tok-1\x1b", "\a2345678."}, "[REDACTED S].", "[REDACTED S]."},
		{"an escaped spelling cut inside an escape", map[string]string{"S": "pa\"ss/é\U0001F600word"}, []string{`"pa\`, `"ss\/\u00`, `e9\ud83d\ude00wor`, `d"`}, `"[REDACTED S]"`, `"[REDACTED S]"`},
		{"one's end the start of another", map[string]string{"A": "abcdefgh-a", "B": "aXYZ1234"}, []string{"= abcdefgh-a"}, "= [REDACTED A]", "= [REDACTED A]"},
		{"a value inside a longer one's start", map[string]string{"A": "abcdefgh", "B": "abcdefghijkl"}, []string{"abcdefghij"}, "", "[REDACTED A]ij"},
		{"the lines of a value", map[string]string{"S": pem}, []string{"> MIIEvQIBADANBgkqhkiG <\n"}, "> [REDACTED S] <\n", "> [REDACTED S] <\n"},
		{"a value with white space around it", map[string]string{"S": " \tpadded-secret-1 "}, []string{"no padded-secret-1."}, "no [REDACTED S].", "no [REDACTED S]."},
		{"an indented line of a value", map[string]string{"S": "{\n  \"key\": \"abcd\"\r\n}"}, []string{`at "key": "abcd".`}, "at [REDACTED S].", "at [REDACTED S]."},
		{"a value of several lines", map[string]string{"S": pem}, []string{"key " + pem + "."}, "key [REDACTED S].", "key [REDACTED S]."},
	} {
		var out sink
		w := newWriter(tc.values, &out)
		for _, s := range tc.in {
			io.WriteString(w, s)
		}
		passed(w)
		if got := out.String(); got != tc.before {
			t.Errorf("%s: passed on %q, want %q", tc.name, got, tc.before)
		}
		w.flush()
		if got := out.String(); got != tc.end {
			t.Errorf("%s: at the end %q, want %q", tc.name, got, tc.end)
		}
	}
}

// However the text is cut into writes, what comes out is the same, and no write
// holds a part of a value: for every spelling the filter knows.
func TestAWriterIsTheSameHoweverItIsCut(t *testing.T) {
	const value = "s3c/\"r<é\u2028\U0001F600\tet-value"
	plain, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	text := "a " + value + " b " + string(plain) + " c s3c/\"r<x\n"
	values := map[string]string{"S": value}
	whole := secrets.New(values).String(text)
	if strings.Count(whole, "[REDACTED S]") != 2 {
		t.Fatalf("the filter gives %q", whole)
	}
	for size := 1; size <= len(text); size++ {
		var out sink
		w := newWriter(values, &out)
		for b := []byte(text); len(b) > 0; b = b[min(size, len(b)):] {
			w.Write(b[:min(size, len(b))])
		}
		w.flush()
		if out.String() != whole {
			t.Fatalf("in writes of %d: %q, want %q", size, out.String(), whole)
		}
	}
}

// What is held is never longer than a value, though a value's end begins it anew.
func TestAWriterHoldsNoMoreThanAValue(t *testing.T) {
	values := map[string]string{"S": "-----KEY-----\nMIIEvQIBADANBgkqhkiG\n-----KEY-----"}
	var out sink
	w := newWriter(values, &out)
	for range 1000 {
		io.WriteString(w, "-----KEY")
		if len(w.held) > len(values["S"]) {
			t.Fatalf("%d bytes held", len(w.held))
		}
	}
	w.flush()
	if strings.Contains(out.String(), "-----KEY-----") {
		t.Error("a line of the value passed")
	}
}

// stalled is a sink that takes nothing until it is let go.
type stalled struct {
	sink
	entered, let chan struct{}
}

func (s *stalled) Write(p []byte) (int, error) {
	if len(s.writes) == 0 {
		close(s.entered)
	}
	<-s.let
	return s.sink.Write(p)
}

// A sink that stalls holds up no Write, and the end for the grace alone. It is told
// what it missed once it goes on, and nothing after that.
func TestAWriterDoesNotWaitForAStalledSink(t *testing.T) {
	for name, more := range map[string]string{"at the end": "more\n", "too far behind": strings.Repeat("more\n", backlog/5+1)} {
		out := &stalled{entered: make(chan struct{}), let: make(chan struct{})}
		w := newWriter(nil, out)
		io.WriteString(w, "hello\n")
		<-out.entered
		start := time.Now()
		io.WriteString(w, more)
		if took := time.Since(start); took > grace/2 {
			t.Errorf("%s: a write took %v", name, took)
		}
		w.flush()
		w.flush()
		if took := time.Since(start); took > 2*grace {
			t.Errorf("%s: the ends took %v", name, took)
		}
		io.WriteString(w, "late\n")
		close(out.let)
		passed(w)
		if len(out.writes) != 2 || out.writes[0] != "hello\n" || !strings.HasPrefix(out.writes[1], "\nworkspace-mcp: standard error cut (") {
			t.Errorf("%s: the sink got %q", name, out.writes)
		}
	}
}

// A sink that fails is written to no more.
func TestAWriterStopsAtASinkThatFails(t *testing.T) {
	n := 0
	w := newWriter(nil, writerFunc(func([]byte) (int, error) { n++; return 0, io.ErrClosedPipe }))
	for range 3 {
		if _, err := io.WriteString(w, "x"); err != nil {
			t.Error(err)
		}
		passed(w)
	}
	if n != 1 {
		t.Errorf("%d writes", n)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestCheck(t *testing.T) {
	for v, want := range map[string]bool{
		"12345678": true, "1234567": false, "": false, pem: true,
		"1234\n5678\n9": false, "1234567\x1b": false,
		" 12345678 ": true, "   1234567   ": false,
		// Nothing but armour, and lines too short to be replaced.
		"-----BEGIN KEY-----\n-----END KEY-----\n": false, "-----BEGIN KEY-----\nab==\n-----END KEY-----": false,
		"-----BEGIN PGP PRIVATE KEY BLOCK-----": false, `-----BEGIN KEY-----\nMIIE\n-----END KEY-----`: true,
	} {
		if err := Check(v); (err == nil) != want {
			t.Errorf("%q: %v", v, err)
		}
	}
}
