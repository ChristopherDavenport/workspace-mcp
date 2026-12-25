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

// StampField is the name of the field a harness sets on a call the policy
// allowed without asking, which the tool checks when it runs. Every
// argument struct here declares it as "stamp", described "Set by the
// harness; leave it out", so the schema the model is offered names it
// and agenttool checks the arguments against it. A harness that needs the
// name takes it from here.
const StampField = "stamp"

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

// ErrTouched is what a file tool's call gets when what it touches is no
// longer what the policy decided on: a path that led to one file when
// the call was allowed leads to another now.
var ErrTouched = errors.New("what this call touches changed since it was allowed (a path leads somewhere else now); ask again")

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

// Sign is the stamp of text under this process's key, for a tool of another
// package whose stamp holds more than CheckFile reads. The prefix keeps it from
// equalling a stamp of this package's.
func Sign(text string) string { return stampOf("sign\x00" + text) }

// WithStamp is args, a JSON object, with the stamp field set to stamp, replacing
// any the model supplied.
func WithStamp(args json.RawMessage, stamp string) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, err
	}
	s, _ := json.Marshal(stamp)
	m[StampField] = s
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
	if err := exactKeys(args, "command", StampField); err != nil {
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
	out, err = stampWith(an.Check(ctx, cmd), "", args)
	if err != nil || out == nil {
		return args, false, err
	}
	return out, true, nil
}

// stampWith is StampArgs given the analysis of the call's command: the
// arguments with the stamp of c's plan and facts when c is Auto
// (stampOfCheck), else with line when it is not empty (a lineStamp),
// else with a stamp the model supplied taken off; nil when they would
// not change.
func stampWith(c *Check, line string, args json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, err
	}
	_, had := m[StampField]
	delete(m, StampField)
	switch {
	case c.Auto:
		s, _ := json.Marshal(stampOfCheck(c))
		m[StampField] = s
	case line != "":
		s, _ := json.Marshal(line)
		m[StampField] = s
	case !had:
		return nil, nil
	}
	return json.Marshal(m)
}
