package tools

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
)

// The stamp is the field a harness sets on a call the policy allowed
// without asking, which the tool checks when it runs. The argument
// structs decode it as stampArg, and the harness names the field its
// schema and its calls use with WithStamp (default: stamp). A call's
// field is moved to stampArg before a tool decodes it (Files.canonical),
// and the schema names it as the harness does (stampSchema).
const (
	stampArg         = "stamp"
	defaultStampDesc = "Set by the harness; leave it out"
)

// stampField is the name and the description of the stamp field.
type stampField struct{ field, desc string }

// FilesOption configures NewFiles.
type FilesOption func(*Files)

// WithStamp names the field the harness sets on a call the policy
// allowed without asking, and the description its schema gives it. The
// default is "stamp", "Set by the harness; leave it out". A harness that
// names it differently (for example "tool_stamp") passes it here, for every tool
// built over the same Files. Its calls then carry that field, and a
// "stamp" key from the model is dropped, so only the harness's field
// stamps a call. field must not be empty.
func WithStamp(field, description string) FilesOption {
	if field == "" {
		panic("tools.WithStamp: the stamp field is empty")
	}
	return func(f *Files) { f.stamp = stampField{field: field, desc: description} }
}

// stampName is the key of the stamp on f's calls: the harness's field, or
// stampArg. It is nil-safe, for the tools that have no Files.
func (f *Files) stampName() string {
	if f == nil || f.stamp.field == "" {
		return stampArg
	}
	return f.stamp.field
}

// stampDescription is the description the schema gives the stamp field.
func (f *Files) stampDescription() string {
	if f == nil || f.stamp.field == "" {
		return defaultStampDesc
	}
	return f.stamp.desc
}

// canonical is args with the harness's stamp field moved to stampArg, the
// key a tool's argument struct decodes. A stampArg the model wrote is
// dropped when the harness names its field otherwise, so only the
// harness's field can stamp a call. Arguments that are not an object, and
// every call when the field is stampArg, are returned as they are.
func (f *Files) canonical(args json.RawMessage) json.RawMessage {
	name := f.stampName()
	if name == stampArg {
		return args
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil || m == nil {
		return args
	}
	v, own := m[name]
	_, model := m[stampArg]
	if !own && !model {
		return args
	}
	delete(m, stampArg)
	delete(m, name)
	if own {
		m[stampArg] = v
	}
	out, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return out
}

// stampSchema is the schema option of a tool over Args. With the default
// field and description it is the reflected schema, so the tool checks
// its arguments as before. Otherwise the schema names the stamp field as
// the harness does. WithParameters replaces the reflected schema, and
// with it the check of the arguments against it: a tool with a named
// stamp field decodes its arguments without that check.
func stampSchema[Args any](f *Files) agenttool.Option {
	if f.stampName() == stampArg && f.stampDescription() == defaultStampDesc {
		return agenttool.WithParameters(nil)
	}
	s, err := agenttool.SchemaFor[Args]()
	if err != nil {
		panic(err)
	}
	return agenttool.WithParameters(renameStamp(s, f.stampName(), f.stampDescription()))
}

// newTool is agenttool.New over Args, its schema named for f's stamp
// field (stampSchema).
func newTool[Args, Out any](f *Files, name, description string, fn func(context.Context, Args) (Out, error), opts ...agenttool.Option) agenttool.Tool {
	return agenttool.New(name, description, fn, append(opts, stampSchema[Args](f))...)
}

// renameStamp is schema with its stamp property named field and described
// as desc. The schema is an object whose properties are the fields.
func renameStamp(schema json.RawMessage, field, desc string) json.RawMessage {
	var top map[string]json.RawMessage
	must(json.Unmarshal(schema, &top))
	var props map[string]json.RawMessage
	must(json.Unmarshal(top["properties"], &props))
	if p, ok := props[stampArg]; ok {
		var prop map[string]json.RawMessage
		must(json.Unmarshal(p, &prop))
		d, err := json.Marshal(desc)
		must(err)
		prop["description"] = d
		np, err := json.Marshal(prop)
		must(err)
		delete(props, stampArg)
		props[field] = np
	}
	pj, err := json.Marshal(props)
	must(err)
	top["properties"] = pj
	if raw, ok := top["required"]; ok {
		var req []string
		must(json.Unmarshal(raw, &req))
		for i, r := range req {
			if r == stampArg {
				req[i] = field
			}
		}
		rj, err := json.Marshal(req)
		must(err)
		top["required"] = rj
	}
	out, err := json.Marshal(top)
	must(err)
	return out
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

var stampKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return k
}()

func stampOf(rendered string) string {
	mac := hmac.New(sha256.New, stampKey)
	mac.Write([]byte(rendered))
	return hex.EncodeToString(mac.Sum(nil))
}

// errTouched is what a file tool's call gets when what it touches is no
// longer what the policy decided on: a path that led to one file when
// the call was allowed leads to another now.
var errTouched = errors.New("what this call touches changed since it was allowed (a path leads somewhere else now); ask again")

// factsStamp signs the facts a call of the tool name was decided on,
// under the same key as bash's plans: the tool's name and each call it
// amounts to, in order, its tool and its arguments. A question's text is
// left out; it says nothing about what is touched. The "facts" prefix
// keeps it from ever equalling a plan's stamp.
func factsStamp(name string, calls []agenttool.FactCall) string {
	return stampOf(factsText(name, calls))
}

// factsText is what factsStamp signs. No part holds a NUL (a tool's
// name, JSON arguments), so the parts it joins are read back one way.
func factsText(name string, calls []agenttool.FactCall) string {
	var b strings.Builder
	b.WriteString("facts\x00")
	b.WriteString(name)
	for _, c := range calls {
		b.WriteString("\x00")
		b.WriteString(c.Tool)
		b.WriteString("\x00")
		b.Write(c.Args)
	}
	return b.String()
}

// planStamp signs an auto-allowed bash line: the plan it runs
// (rendered) and the facts the policy decided it on (calls, what each
// stage reads with the links on its way followed), so the line runs
// only while both are what was allowed. A plan alone is text, and the
// same text reads .env once notes.txt is a link to it. The "plan"
// prefix keeps it from equalling a facts stamp; a rendered plan holds
// no NUL (parsePlan refuses control bytes).
func planStamp(rendered string, calls []agenttool.FactCall) string {
	return stampOf("plan\x00" + rendered + "\x00" + factsText("bash", calls))
}

// stampOfCheck is the stamp of an auto-allowed line's analysis c: its
// plan and the calls its claim gives (parsedCalls), from c alone.
func stampOfCheck(c *Check) string { return planStamp(c.Render(), parsedCalls(c)) }

// lineStamp signs a line outside the safe subset that writes through a
// redirect, for when the policy lets it run, by a rule or by a person's
// yes: the line as given and the calls its claim gave (bashCalls), what
// each redirect writes with the links on its way followed. The line then
// runs as typed only while its redirects lead where they led, so a
// target that became a link to .env after the yes is refused as a file
// tool's path is. The "line" prefix keeps it from equalling a plan's or
// a file tool's stamp, and the line's length before it keeps the line
// and the calls read back one way, whatever bytes the line holds.
func lineStamp(command string, calls []agenttool.FactCall) string {
	return stampOf("line\x00" + strconv.Itoa(len(command)) + "\x00" + command + "\x00" + factsText("bash", calls))
}

// withStamp is args with the stamp field set to stamp, replacing any the
// model supplied. field is the harness's stamp field (Files.stampName).
func withStamp(field string, args json.RawMessage, stamp string) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, err
	}
	s, _ := json.Marshal(stamp)
	m[field] = s
	return json.Marshal(m)
}

// errChanged is what a call gets when it was allowed as a plan, on
// facts, that the command no longer analyses to.
var errChanged = errors.New("the command changed since it was allowed (a file, where a path leads or the repository's git configuration is different now); ask again")

// StampArgs is the policy's side of an auto-allowed bash call: when the
// command line analyses as Auto, the arguments come back carrying the
// stamp of the plan that was approved and of the facts it was approved
// on (planStamp), and the bash tool will run only that plan on those
// facts. Any other call comes back with a stamp the model supplied,
// which is not valid, removed. changed says the arguments differ.
// Arguments with a key that is command or the stamp field in another
// case are an error (exactKeys).
func StampArgs(ctx context.Context, an *Analyzer, args json.RawMessage) (out json.RawMessage, changed bool, err error) {
	field := an.Files.stampName()
	if err := exactKeys(args, "command", field); err != nil {
		return nil, false, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, false, err
	}
	var cmd string
	if raw, ok := m["command"]; ok {
		if err := json.Unmarshal(raw, &cmd); err != nil {
			return nil, false, err
		}
	}
	out, err = stampWith(field, an.Check(ctx, cmd), "", args)
	if err != nil || out == nil {
		return args, false, err
	}
	return out, true, nil
}

// stampWith is StampArgs given the analysis of the call's command: the
// arguments with the stamp of c's plan and facts when c is Auto
// (stampOfCheck), else with line when it is not empty (a lineStamp),
// else with a stamp the model supplied taken off; nil when they would
// not change. field is the harness's stamp field.
func stampWith(field string, c *Check, line string, args json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, err
	}
	_, had := m[field]
	delete(m, field)
	switch {
	case c.Auto:
		s, _ := json.Marshal(stampOfCheck(c))
		m[field] = s
	case line != "":
		s, _ := json.Marshal(line)
		m[field] = s
	case !had:
		return nil, nil
	}
	return json.Marshal(m)
}
