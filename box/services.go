package box

// Machine 4, a service (agentworkspace's docs/proposals/behaviours.md): containers
// beside a made place, on an internal network with no route out, from plain data the
// PERSON wrote (a compose file, read by the host program: ServiceReader). The box
// reads the file at each make, sends the services to the maker and offers the set
// workspace-mcp/service over the maker's optional ServiceRunner. A service is never
// started by a tool: only make starts them, and a restart is the model's call.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// ServiceSetID and ServiceSetVersion identify the service set: services,
// service_logs and service_restart.
const (
	ServiceSetID      = "workspace-mcp/service"
	ServiceSetVersion = "1"
)

// The service set's tools' names.
const (
	toolServices       = "services"
	toolServiceLogs    = "service_logs"
	toolServiceRestart = "service_restart"
)

// The bounds of service_logs's tail_bytes.
const (
	defaultLogBytes = 16 << 10
	maxLogBytes     = 64 << 10
	maxLogCursor    = 256
)

// ServiceReader reads the services a make starts beside the place: the person's file
// as plain data, and notes about what the reading honoured or overrode. It is given
// the mode of the make, because a reader may refuse a file the agent could change in
// one mode. The text of its error reaches the model, so it names services and keys
// of the person's file and never a host path.
type ServiceReader func(ctx context.Context, mode workspace.MakeMode) ([]workspace.Service, []string, error)

// ProjectServices is what a ProjectServiceReader found: the SHA-256 (hex) of the person's root
// workspace.md as read from disk ("" when there is none or it cannot be read), and, when it
// names a services file, the services that file declares, read the same way, with the reader's notes.
type ProjectServices struct {
	Hash     string
	File     string
	Services []workspace.Service
	Notes    []string
}

// ProjectServiceReader reads the person's own root workspace.md, from their directory as it
// is at the make and without following a link, and the services file it names. The host
// program supplies it, since box reads no file of the host. A file the reader refuses is an
// error whose text names the file and never a host path.
type ProjectServiceReader func(ctx context.Context) (ProjectServices, error)

// Services is what a box offers of services. The set is offered only when Read is set
// and the maker is a workspace.ServiceRunner.
type Services struct {
	// Read reads the services at each make. nil offers none.
	Read ServiceReader
	// Project reads the services a project's own root workspace.md names, for a make in clone mode
	// when Read is nil (the person's own file wins). nil reads none. The caps still bound them.
	Project ProjectServiceReader
	// Caps are the maker's caps for the services, which a make checks the services
	// against first, so that an image outside the program's list is named to the model.
	Caps workspace.ServiceCaps
}

// serviceRunner is the maker's ServiceRunner, when it is one and the box offers services.
func (s *Server) serviceRunner() (workspace.ServiceRunner, bool) {
	if s.o.Services.Read == nil && s.o.Services.Project == nil {
		return nil, false
	}
	r, ok := s.o.Maker.(workspace.ServiceRunner)
	return r, ok
}

// safeError is an error whose text is ours and whose cause is the maker's, which
// errors.Is still reaches.
type safeError struct {
	msg string
	err error
}

func (e *safeError) Error() string { return e.msg }
func (e *safeError) Unwrap() error { return e.err }

// readServices reads and checks the services for a make of mode, and returns them with
// the reader's notes. A refusal is an error whose text is safe for the model.
func (s *session) readServices(ctx context.Context, mode workspace.MakeMode) ([]workspace.Service, []string, error) {
	cfg := s.srv.o.Services
	fromProject := cfg.Read == nil && cfg.Project != nil && !s.srv.o.ProjectFileOff && mode == workspace.ModeClone && len(s.srv.o.Request.From) == 0 && s.srv.o.Request.Workdir == ""
	if cfg.Read == nil && !fromProject {
		return nil, nil, nil
	}
	if _, ok := s.srv.o.Maker.(workspace.ServiceRunner); !ok {
		return nil, nil, errors.New("this server's maker cannot run services, though a services file is configured")
	}
	var (
		svcs  []workspace.Service
		notes []string
		err   error
	)
	if fromProject {
		var ps ProjectServices
		if ps, err = cfg.Project(ctx); err != nil {
			return nil, nil, fmt.Errorf("the services file workspace.md names is refused: %w", err)
		}
		s.mu.Lock()
		s.preProject, s.preHash, s.preFile = true, ps.Hash, ps.File
		s.mu.Unlock()
		svcs = ps.Services
		for _, n := range ps.Notes {
			notes = append(notes, "workspace.md's services file: "+n)
		}
	} else if svcs, notes, err = cfg.Read(ctx, mode); err != nil {
		return nil, nil, fmt.Errorf("the services file is refused: %w", err)
	}
	if len(svcs) == 0 {
		return nil, notes, nil
	}
	anyImage := cfg.Caps
	anyImage.AnyImage = true
	if err := workspace.ValidateServices(svcs, anyImage); err != nil {
		if text, ok := check.ServiceSentences(err, nil, false); ok {
			return nil, nil, &safeError{"the services file is refused: " + text, err}
		}
		return nil, nil, fmt.Errorf("the services file is refused: %w", err)
	}
	if err := workspace.ValidateServices(svcs, cfg.Caps); err != nil {
		if text, ok := check.ServiceSentences(err, nil, false); ok {
			return nil, nil, &safeError{text, err}
		}
		return nil, nil, errors.New("the services are refused by this server's service caps")
	}
	return svcs, notes, nil
}

// serviceMakeError is what the model is told of a make that had services and failed.
// The maker's own words are never shown (they may name host paths, images and
// containers): a known sentinel gets a sentence of ours, and anything else one fixed
// sentence with a reference, under which the full text goes to OnError. The maker does
// not tell apart, by type, a service that did not become ready, an image missing from
// the host and the cap on services the maker holds, so the sentence names them as the
// usual causes and does not say which it was.
func (s *session) serviceMakeError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return &safeError{"the make was cancelled; nothing of it is kept", err}
	case errors.Is(err, context.DeadlineExceeded):
		return &safeError{"the time allowed for the make ran out; nothing of it is kept", err}
	case errors.Is(err, workspace.ErrModeUnsupported):
		return &safeError{"the maker does not support the mode asked for", err}
	case errors.Is(err, workspace.ErrTooManyPlaces):
		return &safeError{"the maker already holds as many places as its cap allows; end one (sweep removes places a crashed run left) and call make again", err}
	}
	if text, ok := check.ServiceSentences(err, nil, false); ok {
		return &safeError{text + "; nothing of the make is kept", err}
	}
	ref := check.NewRef()
	if s.srv.o.OnError != nil {
		s.srv.o.OnError(ref, err)
	}
	return &safeError{"the place could not be made with its services (reference " + ref + "); the details are in the server's log, which the person can read. The usual causes are a service that did not become ready, an image the person has not pulled on the host, and the cap on services the maker holds at once; nothing of the make is kept", err}
}

// serviceNotes are the statement's notes for the services file's reading.
func (s *session) serviceNotes() []workspace.Note {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []workspace.Note
	for _, n := range s.svcNotes {
		out = append(out, workspace.Note{Source: workspace.SourceMade, Text: n})
	}
	return out
}

// serviceSet is the session's service set.
func (s *session) serviceSet() toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{
			ID:       ServiceSetID,
			Version:  ServiceSetVersion,
			Tools:    []agenttool.Tool{s.servicesTool(), s.serviceLogsTool(), s.serviceRestartTool()},
			ReadOnly: []string{toolServices, toolServiceLogs},
		}, nil
	}
}

type serviceLogsArgs struct {
	Name      string `json:"name" desc:"The service's name, as services lists it"`
	TailBytes int    `json:"tail_bytes,omitempty" desc:"At most this many bytes of the end of the output; 16384 when absent, at most 65536"`
	Cursor    string `json:"cursor,omitempty" desc:"The next value an earlier read gave: only the output after it is returned"`
	Stamp     string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type serviceNameArgs struct {
	Name  string `json:"name" desc:"The service's name, as services lists it"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// serviceFacts claims sub and the place's subject, as the check tools do.
func (s *session) serviceFacts(sub string) agenttool.Facts {
	var calls []agenttool.FactCall
	if m, err := s.madePlace(); err == nil {
		calls = append(calls, subject("place:"+m.ID))
	}
	return agenttool.Facts{Calls: append(calls, subject("service:"+sub))}
}

func (s *session) servicesTool() agenttool.Tool {
	return tool(toolServices,
		"List the services that run beside this place, started when it was made: for each its name (the name you reach it by from the place), its state, the ports it documents, its image, how many times it was started, since when, its exit code and whether it ran out of memory, and the last output of its healthcheck. Services have no route out and are reached only by name from this place.",
		func(ctx context.Context, _ noArgs) (agenttool.Result, error) {
			return s.serviceCall(ctx, func(r workspace.ServiceRunner, id string) (any, error) {
				list, err := r.Services(ctx, id)
				if err != nil {
					return nil, err
				}
				return map[string]any{"services": cleanStatuses(list)}, nil
			})
		},
		func(noArgs) agenttool.Facts { return s.serviceFacts("status") })
}

func (s *session) serviceLogsTool() agenttool.Tool {
	return tool(toolServiceLogs,
		"Read a service's output (standard output and error, merged). It returns the end of what the service wrote, whether older output was left out, and a cursor: give it as cursor to read only what follows.",
		func(ctx context.Context, a serviceLogsArgs) (agenttool.Result, error) {
			if a.TailBytes < 0 {
				return failed(errors.New("tail_bytes is negative"), nil)
			}
			n := a.TailBytes
			if n == 0 {
				n = defaultLogBytes
			}
			n = min(n, maxLogBytes)
			if len(a.Cursor) > maxLogCursor {
				return failed(errors.New("the cursor is not one a read gave"), nil)
			}
			return s.serviceCall(ctx, func(r workspace.ServiceRunner, id string) (any, error) {
				l, err := r.ServiceLogs(ctx, id, a.Name, workspace.ServiceLogOptions{Since: a.Cursor, MaxBytes: n})
				if err != nil {
					return nil, err
				}
				return map[string]any{"text": clean.Text(clean.Range(l.Text)), "truncated": l.Truncated, "next": clean.Text(l.Next)}, nil
			}, a.Name)
		},
		func(a serviceLogsArgs) agenttool.Facts { return s.serviceFacts("logs:" + oneToken(a.Name)) })
}

func (s *session) serviceRestartTool() agenttool.Tool {
	return tool(toolServiceRestart,
		"Restart a service: it is ended and a new container started from the same image, EMPTY. Everything a service writes lives in memory, so what it held (a database's rows) is lost; services that depend on it are not restarted. The call returns when the service is ready again or has failed, within the maker's bound.",
		func(ctx context.Context, a serviceNameArgs) (agenttool.Result, error) {
			if _, err := s.livePlace(); err != nil {
				return failed(err, nil)
			}
			// As return does: a client that takes tasks gets one, and one that does not waits.
			return s.asTask(ctx, func(tctx context.Context) (agenttool.Result, error) {
				return s.serviceCall(tctx, func(r workspace.ServiceRunner, id string) (any, error) {
					st, err := r.RestartService(tctx, id, a.Name)
					if err != nil {
						return nil, err
					}
					text := "restarted empty: everything a service writes is in memory"
					if len(st.Dependents) > 0 {
						text += "; services that depend on it were not restarted: " + strings.Join(cleanAll(st.Dependents), ", ")
					}
					return map[string]any{"service": cleanStatuses([]workspace.ServiceStatus{st})[0], "note": text}, nil
				}, a.Name)
			}, runningAs(toolServiceRestart))
		},
		func(a serviceNameArgs) agenttool.Facts { return s.serviceFacts("restart:" + oneToken(a.Name)) })
}

// serviceCall runs f on the maker's runner for the session's live place and answers its
// value as JSON text, or the error as a sentence of ours: no place, no such service
// (with the names), starting, or a reference with the full text sent to OnError.
func (s *session) serviceCall(ctx context.Context, f func(workspace.ServiceRunner, string) (any, error), name ...string) (agenttool.Result, error) {
	m, err := s.livePlace()
	if err != nil {
		return failed(err, nil)
	}
	r, ok := s.srv.serviceRunner()
	if !ok {
		return failed(errors.New("this server's maker runs no services"), nil)
	}
	v, err := f(r, m.ID)
	if err == nil {
		return done(v, nil)
	}
	switch {
	case errors.Is(err, workspace.ErrNoService):
		msg := fmt.Sprintf("no service named %q", clean.Text(strings.Join(name, "")))
		if list, lerr := r.Services(ctx, m.ID); lerr == nil {
			var names []string
			for _, st := range list {
				names = append(names, clean.Text(st.Name))
			}
			if len(names) == 0 {
				msg += "; this place has no services"
			} else {
				msg += "; the services are: " + strings.Join(names, ", ")
			}
		}
		return failed(errors.New(msg), nil)
	case errors.Is(err, workspace.ErrServiceStarting):
		return failed(errors.New("the service is already starting; call services to see when it is ready"), nil)
	case errors.Is(err, context.Canceled):
		return failed(errors.New("the call was cancelled"), nil)
	case errors.Is(err, context.DeadlineExceeded):
		return failed(errors.New("the time allowed for the call ran out"), nil)
	}
	if text, ok := check.ServiceSentences(err, serviceNames(ctx, r, m.ID), true); ok {
		return failed(&safeError{text, err}, nil)
	}
	ref := check.NewRef()
	if s.srv.o.OnError != nil {
		s.srv.o.OnError(ref, err)
	}
	return failed(errors.New("the maker could not do that (reference "+ref+"); the details are in the server's log, which the person can read"), nil)
}

// cleanStatuses is list with the text a service chose cleaned of control characters.
func cleanStatuses(list []workspace.ServiceStatus) []workspace.ServiceStatus {
	out := slices.Clone(list)
	for i := range out {
		out[i].Health = clean.Text(out[i].Health)
		out[i].Name = clean.Text(out[i].Name)
		out[i].Image = clean.Text(out[i].Image)
		out[i].Address = clean.Text(out[i].Address)
		out[i].Dependents = cleanAll(out[i].Dependents)
	}
	return out
}

func cleanAll(in []string) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = clean.Text(v)
	}
	return out
}

// placeServiceNames are the names of the services the session's place was made with, and
// whether the place is made: before that, a check's services are not held to a list.
func (s *session) placeServiceNames() ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.made {
		return nil, false
	}
	var names []string
	for _, p := range s.m.Place.Services {
		names = append(names, p.Name)
	}
	return names, true
}

// serviceNames are the names of the services the place has, or nil when they cannot be read.
func serviceNames(ctx context.Context, r workspace.ServiceRunner, id string) []string {
	list, err := r.Services(ctx, id)
	if err != nil {
		return nil
	}
	var out []string
	for _, st := range list {
		out = append(out, st.Name)
	}
	return out
}

// oneToken is a service's name as it goes into a subject: letters and digits, at most 16.
func oneToken(h string) string {
	var b strings.Builder
	for _, r := range h {
		if b.Len() >= 16 {
			break
		}
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "none"
	}
	return b.String()
}
