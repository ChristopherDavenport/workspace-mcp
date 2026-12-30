package box

import (
	"context"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/maker"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// toolFetch is the fetch tool's name, which a client calls it by.
const toolFetch = "fetch"

// fetchArgs are fetch's arguments: maker's FetchArgs without the id. The place
// is the session's own, so a call's id is refused (unnamedKeys), not read.
type fetchArgs struct {
	Ecosystem string   `json:"ecosystem" desc:"The ecosystem, from the maker's config"`
	Dir       string   `json:"dir,omitempty" desc:"The directory the dependencies are added in, relative to the location; empty is the location itself"`
	Add       []string `json:"add,omitempty" desc:"The packages to add, as the ecosystem names them"`
	Stamp     string   `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// fetchSet is the session's fetch set, built once for the session's offering.
// Nothing in it is read-only.
func (s *session) fetchSet() toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{
			ID:      FetchSetID,
			Version: FetchSetVersion,
			Tools:   []agenttool.Tool{s.fetchTool()},
		}, nil
	}
}

// fetchTool is the fetch tool: maker's fetch over the session's live place.
// Its dir and request are checked before the place is looked at, and the
// place is looked at before the maker is called, so a fetch before make, or
// after return or abandon, never reaches the maker.
func (s *session) fetchTool() agenttool.Tool {
	return tool(toolFetch,
		"Bring an ecosystem's dependencies through the fetch proxy into this session's place, usually one with no network (or whose network does not allow the registries). The request names only the ecosystem, the directory (relative to the location) and the packages to add; the maker decides what runs and where it reaches.",
		func(ctx context.Context, a fetchArgs) (agenttool.Result, error) {
			if err := maker.CheckDir(a.Dir); err != nil {
				return failed(err, nil)
			}
			req := workspace.FetchRequest{Ecosystem: a.Ecosystem, Dir: a.Dir, Add: a.Add}
			if err := req.Check(); err != nil {
				return failed(err, nil)
			}
			m, err := s.livePlace()
			if err != nil {
				return failed(err, nil)
			}
			return s.asTask(ctx, func(tctx context.Context) (agenttool.Result, error) {
				r, err := s.srv.o.Maker.Fetch(tctx, m.ID, req)
				s.srv.nameRefused(&r, req.Ecosystem)
				return done(r, err)
			}, runningAs(toolFetch))
		},
		s.fetchClaim)
}

// fetchClaim claims a fetch as the place it names, place:<id>, when the place
// is live, and the ecosystem, the directory and each package it adds. A call
// whose dir fails maker.CheckDir names nothing the policy can decide on.
func (s *session) fetchClaim(a fetchArgs) agenttool.Facts {
	if maker.CheckDir(a.Dir) != nil {
		return noSubjects()
	}
	dir := a.Dir
	if dir == "" {
		dir = "."
	}
	var calls []agenttool.FactCall
	if m, err := s.livePlace(); err == nil {
		calls = append(calls, subject("place:"+m.ID))
	}
	calls = append(calls, subject("ecosystem:"+a.Ecosystem), subject("dir:"+dir))
	for _, p := range a.Add {
		calls = append(calls, subject("package:"+p))
	}
	return agenttool.Facts{Calls: calls}
}
