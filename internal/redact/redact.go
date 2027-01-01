// Package redact offers MCP servers whose output is kept free of what it
// must not hold: the secrets a server was given, in what it writes, and in
// its standard error the characters that act on a terminal. It is the one
// implementation behind package servers, whose servers run in a workspace of
// this machine, and package unit, whose servers run in containers.
package redact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentredact/secrets"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// Offering is a workspace.Offering that redacts a secret-holding server's
// standard output and standard error of the values it was given, and cleans
// every server's standard error (clean.Text).
//
// The redaction is a backstop, not a guarantee: each value, and each line of
// one that has several (parts), is replaced by "[REDACTED NAME]" in every spelling a
// JSON encoder writes it in, and a value the server encodes otherwise passes.
type Offering struct {
	*workspace.Offering
	ws      workspace.Starter
	servers map[string]workspace.OfferedServer
}

// Offer is ws offering list, as workspace.Offer has it.
func Offer(ws workspace.Starter, list []workspace.OfferedServer) (*Offering, error) {
	o, err := workspace.Offer(ws, list, workspace.WithOutputFilter(filter))
	if err != nil {
		return nil, err
	}
	of := &Offering{Offering: o, ws: ws, servers: map[string]workspace.OfferedServer{}}
	for _, s := range list {
		of.servers[s.Name] = s
	}
	return of, nil
}

// StartServer starts the server called name. What it writes to standard error
// reaches stderr as it comes, but for an end that may be the start of a secret,
// which waits for what follows, or for the server's end. A stderr that stalls holds
// up neither the server nor its end: one more than a megabyte behind, or two
// seconds at the end, is cut, and told so once it takes writes again. An error has no
// value of a secret in its text.
func (o *Offering) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	s, ok := o.servers[name]
	if !ok || stderr == nil {
		p, err := o.Offering.StartServer(ctx, name, stderr)
		return p, Error(err, valuesOf(s))
	}
	// The offering's filter reads a line at a time, which standard error need
	// not have: it goes around it, to a writer that cuts as it can.
	w := newWriter(valuesOf(s), stderr)
	one, err := workspace.Offer(errorTo{o.ws, w}, []workspace.OfferedServer{s}, workspace.WithOutputFilter(filter))
	if err != nil {
		return nil, err
	}
	p, err := one.StartServer(ctx, name, nil)
	if err != nil {
		w.flush()
		return nil, Error(err, valuesOf(s))
	}
	return &flushed{Process: p, w: w}, nil
}

// Error is err with values, by the secrets' names, out of its text. When there
// were any, errors.Is still reaches err, and nothing reaches its text.
func Error(err error, values map[string]string) error {
	if err == nil {
		return nil
	}
	msg := redactor(values).String(err.Error())
	if msg == err.Error() {
		return err
	}
	return redactedError{msg, err}
}

type redactedError struct {
	msg string
	err error
}

func (e redactedError) Error() string        { return e.msg }
func (e redactedError) Is(target error) bool { return errors.Is(e.err, target) }

// errorTo is a workspace whose processes write their standard error to w.
type errorTo struct {
	workspace.Starter
	w io.Writer
}

func (e errorTo) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	cmd.Stream = e.w
	return e.Starter.Start(ctx, cmd)
}

func filter(_ string, values map[string]string, r io.Reader) io.Reader {
	return redactor(values).Reader(r, nil)
}

// valuesOf is the value of each secret of s, by name.
func valuesOf(s workspace.OfferedServer) map[string]string {
	values := map[string]string{}
	for _, name := range s.Secrets {
		for _, kv := range s.Command.Env {
			if v, ok := strings.CutPrefix(kv, name+"="); ok {
				values[name] = v
			}
		}
	}
	return values
}

// Env is each of names with the value lookup gives it, as "NAME=value": what a
// server that names them as secrets is given. A name that is not set, or whose
// value cannot be redacted (Check), is an error that names it, and no value.
func Env(names []string, lookup func(string) (string, bool)) ([]string, error) {
	var env []string
	for _, name := range names {
		value, _ := lookup(name)
		if value == "" {
			return nil, fmt.Errorf("%s is not set", name)
		}
		if err := Check(value); err != nil {
			return nil, fmt.Errorf("%s %w", name, err)
		}
		env = append(env, name+"="+value)
	}
	return env, nil
}

// New replaces every part (parts) of each of values, by the secrets' names, as
// an offered server's output is redacted: for a program that holds a secret
// itself.
func New(values map[string]string) *secrets.Redactor { return redactor(values) }

// redactor replaces every part (parts) of each of values.
func redactor(values map[string]string) *secrets.Redactor {
	named := map[string]string{}
	for name, v := range values {
		for i, p := range parts(v) {
			// A key of its own for each, after the name and a byte no name has.
			named[name+"\x00"+strconv.Itoa(i)] = p
		}
	}
	return secrets.New(named, secrets.WithPlaceholder(func(key string) string {
		name, _, _ := strings.Cut(key, "\x00")
		return "[REDACTED " + name + "]"
	}))
}

// flushed is a started server whose writer is flushed once it has ended.
type flushed struct {
	workspace.Process
	w *writer
}

func (p *flushed) Wait() (int, error) {
	status, err := p.Process.Wait()
	p.w.flush()
	return status, err
}

func (p *flushed) Close() error {
	err := p.Process.Close()
	p.w.flush()
	return err
}
