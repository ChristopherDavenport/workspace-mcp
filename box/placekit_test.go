package box

import (
	"context"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// peerCheck is the fake that derives places and can also run plans and name trees, through a
// checkMaker over the same directory.
type peerCheck struct {
	*placesFake
	cm *checkMaker
	// ranOver is the place id of each plan run, guarded by cm.cmu.
	ranOver []string
}

func (m *peerCheck) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	made, err := m.placesFake.Make(ctx, req)
	made.Workdir = ""
	made.Descriptor.Root = m.dir
	return made, err
}

func (m *peerCheck) Run(ctx context.Context, from string, plan workspace.Plan) (workspace.RunResult, error) {
	m.cm.cmu.Lock()
	m.ranOver = append(m.ranOver, from)
	m.cm.cmu.Unlock()
	return m.cm.Run(ctx, from, plan)
}

func (m *peerCheck) Tree(ctx context.Context, id string) ([]workspace.RepoTree, error) {
	return m.cm.Tree(ctx, id)
}

// withChecks gives o's places fake the maker's plan running, puts files in the made place and
// derives the checks of its projects.
func withChecks(t *testing.T, o *Options, files map[string]string) *peerCheck {
	t.Helper()
	pf := o.Maker.(*placesFake)
	cm := &checkMaker{fakeMaker: pf.fakeMaker, t: t, root: t.TempDir(), sem: make(chan struct{}, 1), trees: []workspace.RepoTree{{Path: ".", Tree: "tree-one"}}}
	writeTree(t, pf.dir, files)
	pc := &peerCheck{placesFake: pf, cm: cm}
	o.Maker = pc
	o.KeptRuns = 8
	o.EcosystemChecks = EcosystemChecks{Enabled: []string{"all"}}
	return pc
}

func goModule() map[string]string { return map[string]string{"go.mod": "module m\n"} }

func goModuleWithTests() map[string]string {
	return map[string]string{
		"go.mod":    "module m\n",
		"a_test.go": "package m\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n\nfunc TestB(t *testing.T) {}\n",
	}
}

func textsOf(ts []workspace.ProjectText) []string {
	var out []string
	for _, p := range ts {
		out = append(out, p.Path+" "+p.Text)
	}
	return out
}
