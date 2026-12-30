package redact

import (
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

// MinSecretBytes is the shortest line of a value that is replaced by itself. A
// shorter one would be found inside the server's own messages.
const MinSecretBytes = 8

// armourLine is a PEM block's first or last line. Its label is of
// capitals, digits and spaces, as PEM's are: any other text there may be a secret.
// So a block written into one line, its newlines escaped, is not one either.
var armourLine = regexp.MustCompile(`^-----(BEGIN|END) [A-Z0-9 ]+-----$`)

// lines are the lines of value that may be replaced by themselves: all but a PEM
// block's first and last, which are no secret and which every server that reads a
// key prints.
func lines(value string) []string {
	return slices.DeleteFunc(strings.Split(value, "\n"), func(l string) bool {
		return armourLine.MatchString(strings.TrimSpace(clean.Text(l)))
	})
}

// parts are what is replaced of a secret's value: the value, and, for what is
// read a line at a time, each of its lines (lines) that is long enough; each also
// as it is once cleaned, and without the white space around it, which a program
// that quotes it (docker, in an error) leaves out. A line is a line as the value
// has it: of a JSON file, such as a service account's, that is its whole lines,
// not the strings written in them, so a key that stands there in one line, its
// newlines escaped, is not found as the lines a server that decoded it would
// print. Nor could every short string of it be: a value with a line "required"
// would have that word rewritten wherever the server writes it.
func parts(value string) []string {
	out := []string{value}
	for _, line := range append([]string{value}, lines(value)...) {
		line = strings.TrimSuffix(line, "\r")
		cleaned := clean.Text(line)
		for _, p := range []string{line, cleaned, strings.TrimSpace(line), strings.TrimSpace(cleaned)} {
			if len(p) >= MinSecretBytes && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// Check is why value cannot be a secret: it has no line (lines) long enough to be
// replaced, the white space around one not counted. The error follows the
// secret's name.
func Check(value string) error {
	if slices.ContainsFunc(lines(value), func(l string) bool {
		return len(strings.TrimSpace(clean.Text(l))) >= MinSecretBytes
	}) {
		return nil
	}
	return fmt.Errorf("is shorter than %d bytes, or has no line that long: too short to redact without breaking the server's own messages", MinSecretBytes)
}

// backlog is how much of a server's standard error may wait for a sink that
// takes none, and grace how long the server's end waits for it.
const (
	backlog = 1 << 20
	grace   = 2 * time.Second
)

// writer passes on what it is given, cleaned and then redacted: a control
// character inside a value ("SEC\aRET") would carry it past a redaction of the
// raw text, to be joined up by whatever cleans it later. Of a value that starts
// inside another the rest passes.
//
// A Write never waits for out, which may stall: it would hold the server's end.
type writer struct {
	parts [256][]part // by the byte a spelling of theirs begins with
	out   io.Writer

	mu    sync.Mutex
	cut   []byte // the start of a character the last write ended inside
	held  string // cleaned; empty, or the start of a secret
	queue []byte // redacted, for out
	over  bool   // nothing more is passed on
	// busy is closed, and nil again, once out has the whole queue.
	busy  chan struct{}
	until time.Time // how long an end waits
}

// part is what is replaced of the secret name.
type part struct {
	name string
	text spelled
}

func newWriter(values map[string]string, out io.Writer) *writer {
	w := &writer{out: out}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		for _, p := range parts(values[name]) {
			if p == "" {
				continue
			}
			text, seen := spell(p), ""
			for _, form := range text[0] {
				if b := form[0]; strings.IndexByte(seen, b) < 0 {
					seen += form[:1]
					w.parts[b] = append(w.parts[b], part{name, text})
				}
			}
		}
	}
	return w
}

func (w *writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	buf := append(w.cut, p...)
	n := len(buf) - clean.Partial(buf)
	w.cut = slices.Clone(buf[n:])
	w.held += clean.Text(string(buf[:n]))
	w.pass(w.redacted(false))
	return len(p), nil
}

// flush passes on everything held, and waits until out has it all, or stalls
// past the grace: what waits then is dropped.
func (w *writer) flush() {
	w.mu.Lock()
	w.held += clean.Text(string(w.cut))
	w.cut = nil
	w.pass(w.redacted(true))
	busy := w.busy
	if w.until.IsZero() {
		w.until = time.Now().Add(grace)
	}
	wait := time.NewTimer(time.Until(w.until))
	w.mu.Unlock()
	defer wait.Stop()
	if busy == nil {
		return
	}
	select {
	case <-busy:
	case <-wait.C:
		w.mu.Lock()
		defer w.mu.Unlock()
		w.stop("what reads it stalled")
	}
}

// pass queues text for out. w.mu is held.
func (w *writer) pass(text string) {
	switch {
	case text == "" || w.over:
		return
	case len(w.queue)+len(text) > backlog:
		w.stop("what reads it fell more than a megabyte behind")
	default:
		w.queue = append(w.queue, text...)
	}
	if w.busy == nil {
		w.busy = make(chan struct{})
		go w.drain()
	}
}

// stop drops what is queued, and passes on nothing more but why. w.mu is held.
func (w *writer) stop(why string) {
	if !w.over {
		w.over = true
		w.queue = []byte("\nworkspace-mcp: standard error cut (" + why + ")\n")
	}
}

// drain writes the queue to out until it is empty.
func (w *writer) drain() {
	for {
		w.mu.Lock()
		text := w.queue
		w.queue = nil
		if len(text) == 0 {
			close(w.busy)
			w.busy = nil
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
		if _, err := w.out.Write(text); err != nil {
			w.mu.Lock()
			w.over, w.queue = true, nil
			w.mu.Unlock()
		}
	}
}

// redacted takes from what is held all that can be passed on, redacted: up to
// what may be the start of a secret, or, at the end, all.
func (w *writer) redacted(end bool) string {
	var out strings.Builder
	i := 0
	for i < len(w.held) {
		name, n, more := w.secret(w.held[i:])
		if more && !end {
			break
		}
		if n > 0 {
			out.WriteString("[REDACTED " + name + "]")
			i += n
			continue
		}
		out.WriteByte(w.held[i])
		i++
	}
	w.held = w.held[i:]
	return out.String()
}

// secret is the longest secret s begins with: its name and its length there, 0
// for none, and whether s ends inside one that may be longer.
func (w *writer) secret(s string) (name string, n int, more bool) {
	for _, p := range w.parts[s[0]] {
		end, inside := p.text.begins(s)
		if end > n {
			name, n = p.name, end
		}
		more = more || inside
	}
	return name, n, more
}

// spelled is a text as a server may write it: the ways each character of it may
// be written, itself or as JSON encoders escape it.
type spelled [][]string

func spell(text string) spelled {
	var out spelled
	for _, r := range text {
		forms := []string{string(r)}
		if i := strings.IndexRune("\"\\/\b\f\n\r\t", r); i >= 0 {
			forms = append(forms, `\`+`"\/bfnrt`[i:i+1])
		}
		if a, b := utf16.EncodeRune(r); r > 0xFFFF {
			forms = append(forms, fmt.Sprintf(`\u%04x\u%04x`, a, b))
		} else {
			forms = append(forms, fmt.Sprintf(`\u%04x`, r))
		}
		out = append(out, forms)
	}
	return out
}

// begins says where in s the text ends that s begins with, 0 when it does not
// begin with it, and whether s ends inside it.
func (t spelled) begins(s string) (end int, part bool) {
	at := []int{0} // where the characters so far may end
	for _, forms := range t {
		// Every spelling but a character's own begins with a backslash.
		if i := at[0]; len(at) == 1 && i < len(s) && s[i] != '\\' {
			if !strings.HasPrefix(s[i:], forms[0]) {
				return 0, part || strings.HasPrefix(forms[0], s[i:])
			}
			at[0] += len(forms[0])
			continue
		}
		var next []int
		for _, i := range at {
			for _, f := range forms {
				switch {
				case strings.HasPrefix(s[i:], f):
					if !slices.Contains(next, i+len(f)) {
						next = append(next, i+len(f))
					}
				case strings.HasPrefix(f, s[i:]):
					part = true
				}
			}
		}
		if at = next; len(at) == 0 {
			return 0, part
		}
	}
	return slices.Max(at), part
}
