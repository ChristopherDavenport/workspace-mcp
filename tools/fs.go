package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/openresponses"
)

const (
	defaultReadLines = 2000
	maxReadBytes     = 100 << 10
)

// ReadArgs are the arguments of the read tool.
type ReadArgs struct {
	Path   string `json:"path" desc:"File path, relative to the workspace root or absolute inside it"`
	Offset int    `json:"offset,omitempty" desc:"1-based line to start at (default 1)"`
	Limit  int    `json:"limit,omitempty" desc:"Maximum lines to return (default 2000)"`
	Tail   int    `json:"tail,omitempty" desc:"Return the last tail lines of the file instead (at most 2000); not with offset or limit"`
	// Stamp is the stamp of the facts the policy decided this call on
	// (the harness sets it); the tool runs only if they still hold.
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// DefaultMaxRead is the most bytes of one file read scans, and the
// largest file edit will rewrite.
const DefaultMaxRead = 2 << 20

// maxLineBytes bounds one line of read's output; the rest of a longer
// line is dropped, so a file of one huge line costs no more than this.
const maxLineBytes = 64 << 10

// ReadOption configures the read tool.
type ReadOption func(*readConfig)

type readConfig struct{ max int64 }

// WithMaxRead sets the most bytes one read call scans, which is also
// the largest file edit will rewrite. Zero or less is DefaultMaxRead.
func WithMaxRead(n int64) ReadOption { return func(c *readConfig) { c.max = n } }

func readCap(opts []ReadOption) int64 {
	c := readConfig{max: DefaultMaxRead}
	for _, o := range opts {
		o(&c)
	}
	if c.max <= 0 {
		c.max = DefaultMaxRead
	}
	return c.max
}

// Read returns a tool that reads a file with line numbers. It streams
// the file: memory is bounded by the output and one line, not by the
// file, and it scans at most the size cap, so a multi-gigabyte file
// costs what a small one does. Past the cap, use grep to find the
// line.
func Read(ws *Files, opts ...ReadOption) agenttool.Tool {
	return exactArgs[ReadArgs](readTool(ws, agenttool.WithFacts(pathFacts(ws, "read", "path", "")), opts...))
}

func readTool(ws *Files, claim agenttool.Option, opts ...ReadOption) agenttool.Tool {
	limitBytes := readCap(opts)
	desc := "Read a file. Returns numbered lines, at most limit lines (default 2000) or " + fmt.Sprint(maxReadBytes>>10) + " KiB in one call; tail returns the last lines instead. When it returns part of a file, a note at the end gives the lines returned, the file's line count and the offset to continue at. Use this, not cat, sed -n, head or tail in bash; to read several files, call read several times in one response. Only the first " + fmt.Sprint(limitBytes>>10) + " KiB of a file can be read; use grep to find a line in a larger one. An image (PNG, JPEG, GIF or WebP, up to " + fmt.Sprint(MaxImageBytes>>20) + " MiB) is returned as the image, for a model that takes images."
	if hasReadRoots(ws) {
		desc += " An absolute path under one of the workspace's read roots (such as a module cache) can be read too."
	}
	return agenttool.New("read", desc,
		func(_ context.Context, in ReadArgs) (agenttool.Result, error) {
			text := func(s string, err error) (agenttool.Result, error) {
				return agenttool.Result{Output: openresponses.FunctionCallOutputData{Text: s}}, err
			}
			if err := ws.checkTouched("read", "", in.Path, in.Stamp); err != nil {
				return text("", err)
			}
			ws, err := ws.forRead(in.Path)
			if err != nil {
				return text("", err)
			}
			if mt := ImageType(in.Path, nil); mt != "" {
				f, _, size, err := ws.openRegular(in.Path)
				if err != nil {
					return text("", err)
				}
				res, ok, err := readImage(f, in.Path, mt, size)
				f.Close()
				if ok || err != nil {
					return res, err
				}
				// Not the image its name says: read as text.
			}
			if in.Tail < 0 {
				return text("", errors.New("tail must not be negative"))
			}
			if in.Tail > 0 && (in.Offset > 0 || in.Limit > 0) {
				return text("", errors.New("tail returns the last lines of the file; leave out offset and limit with it"))
			}
			f, _, size, err := ws.openRegular(in.Path)
			if err != nil {
				return text("", err)
			}
			defer f.Close()
			if in.Tail > 0 {
				if size > limitBytes {
					return text(fmt.Sprintf("(tail reads the last lines, but read scans only the first %d bytes of this %d-byte file; use grep to find a line)", limitBytes, size), nil)
				}
				return text(readTail(bufio.NewReaderSize(f, 64<<10), min(in.Tail, defaultReadLines)), nil)
			}
			start := max(in.Offset, 1)
			limit := in.Limit
			if limit <= 0 {
				limit = defaultReadLines
			}
			br := bufio.NewReaderSize(io.LimitReader(f, limitBytes), 64<<10)
			var b strings.Builder
			n, shown := 0, 0 // lines seen, lines shown
			full := false
			for {
				line, ok := readLine(br)
				if !ok {
					break
				}
				n++
				if n < start {
					continue
				}
				if shown >= limit || b.Len() >= maxReadBytes {
					full = true
					continue // count the rest
				}
				fmt.Fprintf(&b, "%6d\t%s\n", n, line)
				shown++
			}
			capped := size > limitBytes
			switch {
			case shown == 0 && !capped:
				return text(fmt.Sprintf("(file has %d lines; offset %d is past the end)", n, start), nil)
			case shown == 0:
				return text(fmt.Sprintf("(offset %d is beyond the first %d bytes of this %d-byte file, which is all read will scan; use grep to find a line)", start, limitBytes, size), nil)
			}
			// Part of the file: the lines shown and how many it has, or
			// has in what read scanned.
			of := fmt.Sprint(n)
			if capped {
				of = fmt.Sprintf("the first %d", n)
			}
			switch {
			case full:
				fmt.Fprintf(&b, "... (%s of %s; use offset=%d)\n", lineSpan(start, start+shown-1), of, start+shown)
			case start > 1:
				fmt.Fprintf(&b, "... (%s of %s)\n", lineSpan(start, start+shown-1), of)
			}
			if capped {
				fmt.Fprintf(&b, "... (stopped after the first %d of %d bytes; use grep to find a line later in the file)\n", limitBytes, size)
			}
			return text(truncate(b.String(), maxReadBytes+maxLineBytes), nil)
		}, claim)
}

// lineSpan names lines from to to: "lines 3-6", or "line 3".
func lineSpan(from, to int) string {
	if from == to {
		return fmt.Sprintf("line %d", from)
	}
	return fmt.Sprintf("lines %d-%d", from, to)
}

// readTail is the last n lines br holds, numbered, as many of them as
// fit in read's output, and a note of the lines shown and the file's
// count when that is not the whole file. It holds only those lines.
func readTail(br *bufio.Reader, n int) string {
	var held []string // numbered lines, the last ones read
	bytes, total := 0, 0
	for {
		line, ok := readLine(br)
		if !ok {
			break
		}
		total++
		l := fmt.Sprintf("%6d\t%s\n", total, line)
		held = append(held, l)
		bytes += len(l)
		for len(held) > n || len(held) > 1 && bytes > maxReadBytes {
			bytes -= len(held[0])
			held = held[1:]
		}
	}
	if total == 0 {
		return "(file has 0 lines)"
	}
	out := strings.Join(held, "")
	if first := total - len(held) + 1; first > 1 {
		out += fmt.Sprintf("... (%s of %d)\n", lineSpan(first, total), total)
	}
	return truncate(out, maxReadBytes+maxLineBytes)
}

// MaxImageBytes is the largest image read returns as one: about what a
// provider takes in one image.
const MaxImageBytes = 5 << 20

// imageMagic are the image types read returns as images, by extension,
// each with the bytes its data starts with.
var imageMagic = map[string]struct {
	mediaType string
	magic     func([]byte) bool
}{
	".png":  {"image/png", func(b []byte) bool { return bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) }},
	".jpg":  {"image/jpeg", func(b []byte) bool { return bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}) }},
	".jpeg": {"image/jpeg", func(b []byte) bool { return bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}) }},
	".gif": {"image/gif", func(b []byte) bool {
		return bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a"))
	}},
	".webp": {"image/webp", func(b []byte) bool { return len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP" }},
}

// ImageType is the media type of an image file named name, by its
// extension, any case; with data, only when data starts as that type
// does. "" for a name that is no image read returns, or data that is
// not the image its name says.
func ImageType(name string, data []byte) string {
	t, ok := imageMagic[strings.ToLower(path.Ext(name))]
	if !ok || data != nil && !t.magic(data) {
		return ""
	}
	return t.mediaType
}

// ImageURL is data as a data URL of media type mt.
func ImageURL(mt string, data []byte) string {
	return "data:" + mt + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// readImage is read's result for the image file f, named name, of size
// bytes and media type mt by its name: the image, with a line saying
// what it is, as an image part. ok is false when its bytes are not of
// that type, to be read as text. One over MaxImageBytes is said, not
// sent.
func readImage(f io.Reader, name, mt string, size int64) (agenttool.Result, bool, error) {
	if size > MaxImageBytes {
		return agenttool.Result{Output: openresponses.FunctionCallOutputData{Text: fmt.Sprintf("(%s is a %d-byte image; read returns an image of at most %d bytes)", name, size, MaxImageBytes)}}, true, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxImageBytes+1))
	if err != nil {
		return agenttool.Result{}, false, err
	}
	if len(data) > MaxImageBytes {
		return agenttool.Result{Output: openresponses.FunctionCallOutputData{Text: fmt.Sprintf("(%s is an image of more than %d bytes, which is all read returns)", name, MaxImageBytes)}}, true, nil
	}
	if ImageType(name, data) == "" {
		return agenttool.Result{}, false, nil
	}
	return agenttool.Result{Output: openresponses.FunctionCallOutputData{Parts: openresponses.Contents{
		&openresponses.InputText{Text: fmt.Sprintf("%s: %s, %d bytes", name, mt, len(data))},
		&openresponses.InputImage{ImageURL: ImageURL(mt, data)},
	}}}, true, nil
}

// readLine reads one line without its newline, keeping at most
// maxLineBytes of it; ok is false at the end of the input.
func readLine(br *bufio.Reader) (string, bool) {
	var line []byte
	got := false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			got = true
			if room := maxLineBytes - len(line); room > 0 {
				line = append(line, chunk[:min(room, len(chunk))]...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if !got {
			return "", false
		}
		s := strings.TrimRight(string(line), "\r\n")
		if len(line) >= maxLineBytes {
			s += "... [line truncated]"
		}
		return s, true
	}
}

// WriteArgs are the arguments of the write tool.
type WriteArgs struct {
	Path    string `json:"path" desc:"File path, relative to the workspace root or absolute inside it"`
	Content string `json:"content" desc:"Full file content"`
	// Stamp is the stamp of the facts the policy decided this call on
	// (the harness sets it); the tool runs only if they still hold.
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// Write returns a tool that creates or replaces a file. It is a barrier
// (agenttool.Barrier): a call after it in the same response, whichever tool's,
// sees the file as written.
func Write(ws *Files) agenttool.Tool {
	return exactArgs[WriteArgs](writeTool(ws, agenttool.WithFacts(pathFacts(ws, "write", "path", ""))))
}

func writeTool(ws *Files, claim agenttool.Option) agenttool.Tool {
	return agenttool.New("write", "Create or overwrite a file with the given content. Parent directories are created.",
		func(_ context.Context, in WriteArgs) (string, error) {
			if err := ws.checkTouched("write", "", in.Path, in.Stamp); err != nil {
				return "", err
			}
			ws.writes.Lock()
			defer ws.writes.Unlock()
			rel, err := ws.writeFile(in.Path, []byte(in.Content), true)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("wrote %d bytes to %s", len(in.Content), rel), nil
		}, agenttool.WithBarrier(), claim)
}

// EditArgs are the arguments of the edit tool.
type EditArgs struct {
	Path string `json:"path" desc:"File path, relative to the workspace root or absolute inside it"`
	Old  string `json:"old_string" desc:"Exact text to find"`
	New  string `json:"new_string" desc:"Replacement text"`
	// Stamp is the stamp of the facts the policy decided this call on
	// (the harness sets it); the tool runs only if they still hold.
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// Edit returns a tool that replaces one exact occurrence of a string. It is a
// barrier, as Write's is.
func Edit(ws *Files, opts ...ReadOption) agenttool.Tool {
	return exactArgs[EditArgs](editTool(ws, agenttool.WithFacts(pathFacts(ws, "edit", "path", "")), opts...))
}

func editTool(ws *Files, claim agenttool.Option, opts ...ReadOption) agenttool.Tool {
	limitBytes := readCap(opts)
	return agenttool.New("edit", "Replace old_string with new_string in a file. old_string must appear exactly once; include enough surrounding lines to make it unique. Returns the changed lines with "+fmt.Sprint(editContext)+" lines around them, numbered as read numbers them, so there is no need to read the file again to check the edit.",
		func(_ context.Context, in EditArgs) (string, error) {
			if err := ws.checkTouched("edit", "", in.Path, in.Stamp); err != nil {
				return "", err
			}
			if in.Old == "" {
				return "", errors.New("old_string must not be empty")
			}
			ws.writes.Lock()
			defer ws.writes.Unlock()
			data, err := ws.readFileMax(in.Path, limitBytes)
			if err != nil {
				return "", err
			}
			src := string(data)
			switch n := strings.Count(src, in.Old); n {
			case 0:
				return "", errors.New("old_string not found in file")
			case 1:
			default:
				return "", fmt.Errorf("old_string matches %d times; add context to make it unique", n)
			}
			at := strings.Index(src, in.Old)
			out := src[:at] + in.New + src[at+len(in.Old):]
			rel, err := ws.writeFile(in.Path, []byte(out), false)
			if err != nil {
				return "", err
			}
			return editedLines(rel, out, at, len(in.New)), nil
		}, agenttool.WithBarrier(), claim)
}

// editContext is how many lines edit shows before and after the lines
// it changed, and editMaxLines how many lines it shows in all.
const (
	editContext  = 3
	editMaxLines = 40
)

// editedLines is edit's result for the file rel, now src, whose bytes
// at..at+n are the new text: a line naming the file and the lines the
// new text is on, then those lines with editContext lines around them,
// numbered as read numbers them, at most editMaxLines of them.
func editedLines(rel, src string, at, n int) string {
	first := strings.Count(src[:at], "\n") + 1
	last := first
	if n > 0 {
		last = first + strings.Count(strings.TrimSuffix(src[at:at+n], "\n"), "\n")
	}
	lines := strings.Split(strings.TrimSuffix(src, "\n"), "\n")
	if src == "" {
		lines = nil
	}
	var b strings.Builder
	switch {
	case n == 0:
		fmt.Fprintf(&b, "edited %s: removed text at line %d\n", rel, first)
	case first == last:
		fmt.Fprintf(&b, "edited %s: line %d\n", rel, first)
	default:
		fmt.Fprintf(&b, "edited %s: lines %d-%d\n", rel, first, last)
	}
	from, to := max(first-editContext, 1), min(last+editContext, len(lines))
	cut := to - from + 1 - editMaxLines
	if cut > 0 {
		to -= cut
	}
	for i := from; i <= to; i++ {
		line := lines[i-1]
		if len(line) > maxLineBytes {
			line = line[:maxLineBytes] + "... [line truncated]"
		}
		fmt.Fprintf(&b, "%6d\t%s\n", i, line)
	}
	if cut > 0 {
		fmt.Fprintf(&b, "... (%d more lines not shown; read from offset=%d to see them)\n", cut, to+1)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
