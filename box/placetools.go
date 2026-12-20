package box

// The place argument for the box's own tools: check, check_status and check_output run in the
// embedded session's engine, and return hands that place's work over as the child's own return
// does. Every other tool of the box refuses a place key (its decoding names the key); the
// service tools say why.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/openresponses"

	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

type routeKind int

const (
	kindEngine  routeKind = iota // check, check_status, check_output
	kindReturn                   // return
	kindService                  // the service tools: refuse the key, with a reason
)

// placeSchema is a tool's schema with the optional place property.
func placeSchema(raw json.RawMessage) json.RawMessage {
	t := withPlaceProperty(bind.Tool{Definition: &openresponses.FunctionTool{Parameters: raw}})
	return t.Definition.Parameters
}

// routeSet wraps the tools of the builder's set that only names (all when none is named).
func (s *session) routeSet(b toolset.Builder, kind routeKind, only ...string) toolset.Builder {
	return func(env toolset.Env) (toolset.Set, error) {
		set, err := b(env)
		if err != nil {
			return set, err
		}
		tools := slices.Clone(set.Tools)
		for i, t := range tools {
			if len(only) == 0 || slices.Contains(only, t.Name()) {
				tools[i] = s.routed(t, kind)
			}
		}
		set.Tools = tools
		return set, nil
	}
}

// routing says whether this session's tools may name a derived place: the option is on and
// the session is a parent's.
func (s *session) routing() bool { return s.l.router != nil && !s.isChild() }

// placeOf reads the place argument of a call of a box tool, when this session routes.
func (s *session) placeOf(args json.RawMessage) (handle string, rest json.RawMessage, has bool, err error) {
	if !s.routing() {
		return "", args, false, nil
	}
	return splitPlaceArgs(args)
}

// errServicePlace is the refusal of a place key on a service tool.
func errServicePlace(key string) error {
	return fmt.Errorf("argument %q is not one this tool takes: the service tools act on this session's own place", key)
}

func placeKeyOf(args json.RawMessage) (string, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return "", false
	}
	for k := range m {
		if strings.EqualFold(k, placeKey) {
			return k, true
		}
	}
	return "", false
}

// target is the tool of the embedded session es that stands for t.
func (s *session) target(es *session, t agenttool.Tool, kind routeKind) (agenttool.Tool, error) {
	switch kind {
	case kindReturn:
		return es.returnTool(), nil
	default:
		if es.engine == nil {
			return nil, errors.New("this place has no checks")
		}
		for _, x := range es.engine.Set().Tools {
			if x.Name() == t.Name() {
				return x, nil
			}
		}
	}
	return nil, fmt.Errorf("no tool %s in that place", t.Name())
}

// routed is t that takes the place argument.
func (s *session) routed(t agenttool.Tool, kind routeKind) agenttool.Tool {
	params := t.Parameters()
	if kind != kindService {
		params = placeSchema(params)
	}
	opts := []agenttool.Option{agenttool.WithAnnotations(agenttool.AnnotationsOf(t))}
	if agenttool.IsSequential(t) {
		opts = append(opts, agenttool.WithSequential())
	}
	if agenttool.IsBarrier(t) {
		opts = append(opts, agenttool.WithBarrier())
	}
	if r := agenttool.ResourceOf(t); r != "" {
		opts = append(opts, agenttool.WithResource(r))
	}
	if kind == kindService {
		// The tool checks its own arguments, and says which key it refuses.
		opts = append(opts, agenttool.WithoutValidation())
	}
	if agenttool.IsFactual(t) {
		opts = append(opts, agenttool.WithFacts(func(ctx context.Context, args json.RawMessage) (agenttool.Facts, error) {
			if kind == kindService {
				if k, ok := placeKeyOf(args); ok {
					return agenttool.Facts{}, errServicePlace(k)
				}
				f, _, err := agenttool.FactsOf(ctx, t, args)
				return f, err
			}
			h, rest, has, err := s.placeOf(args)
			if err != nil {
				return agenttool.Facts{}, err
			}
			if !has {
				f, _, err := agenttool.FactsOf(ctx, t, args)
				return f, err
			}
			es, done, err := s.embedFor(ctx, h)
			if err != nil {
				return agenttool.Facts{}, s.cleanErr(err)
			}
			defer done()
			tt, err := s.target(es, t, kind)
			if err != nil {
				return agenttool.Facts{}, s.cleanErr(err)
			}
			f, _, err := agenttool.FactsOf(ctx, tt, rest)
			if err != nil {
				return f, s.cleanErr(err)
			}
			// The claim names the place by its handle, never its id.
			if m, merr := es.madePlace(); merr == nil && f.Calls != nil {
				f.Calls = slices.DeleteFunc(slices.Clone(f.Calls), func(c agenttool.FactCall) bool { return c.Text == "place:"+m.ID })
			}
			return withPlaceSubject(f, h, rest), nil
		}))
	}
	return agenttool.NewFunc(t.Name(), t.Description(), params, func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
		if kind == kindService {
			if k, ok := placeKeyOf(c.Args); ok {
				return agenttool.Result{}, errServicePlace(k)
			}
			return t.Execute(ctx, c)
		}
		h, rest, has, err := s.placeOf(c.Args)
		if err != nil {
			return agenttool.Result{}, err
		}
		if !has {
			return t.Execute(ctx, c)
		}
		es, done, err := s.embedFor(ctx, h)
		if err != nil {
			return failed(s.cleanErr(err), nil)
		}
		defer done()
		tt, err := s.target(es, t, kind)
		if err != nil {
			return failed(s.cleanErr(err), nil)
		}
		c.Args = rest
		res, err := tt.Execute(ctx, c)
		// Every routed result goes out as the parent's own: the child's place id is the
		// parent's handle in its text, its notes and the partial result beside an error.
		res, err = s.cleanEnd(res, err)
		if kind != kindReturn {
			return res, err
		}
		if res.Task != nil {
			// The work is handed over when the task ends: the entry goes then.
			go func() {
				<-res.Task.Done()
				s.dropIfOver(h)
			}()
		} else if err == nil {
			s.dropIfOver(h)
		}
		return res, err
	}, opts...)
}

// dropIfOver removes the table entry of a handle whose place is no longer open to work in: held,
// brought or gone.
func (s *session) dropIfOver(handle string) {
	reg := s.srv.peerReg
	b := s.book()
	reg.mu.Lock()
	c := b.children[handle]
	over := c == nil || c.state == peerGone || c.state == peerHeld || c.state == peerBrought
	reg.mu.Unlock()
	if over {
		s.dropEmbedded(handle)
	}
}
