package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/ChristopherDavenport/agentecosystem/checks"
	"github.com/ChristopherDavenport/agentecosystem/project"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	lang "github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/place"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// imageDigest is an image's digest as a container workspace's ref names it
// (agentworkspace RFC 0001 §12).
var imageDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// kinds are the workspace kinds --kind takes.
var kinds = []string{workspace.KindLocal, workspace.KindContainer, workspace.KindRemote}

// parseServe is serve's flags, checked and turned into the directory and the options the
// server takes; code is -1 to go on, or the exit status of a usage error or of -h.
func parseServe(args []string, std Stdio, o Options) (dir string, so serveOptions, code int) {
	name := o.name() + " serve"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(std.Err)
	dirFlag := fs.String("dir", ".", "the directory the tools act in")
	processes := fs.Bool("processes", false, "serve the process methods, so that a client may start a process")
	maxRead := fs.Int64("max-read", 0, "the most bytes of a file that read scans, edit rewrites and bash's analyzer reads (0 is the tools' default); a call's output is bounded separately")
	placeFile := fs.String("place", "", "a JSON file of the made part of the place statement (the place's isolation, network, files, secrets, limits and made notes or ecosystems); the server serves it, and a made part that is not valid is refused")
	placeJSON := fs.String("place-json", "", "the made part of the place statement, as inline JSON, checked as --place's file is; not with --place")
	observe := fs.Bool("observe", false, "add the place's declared ecosystems (for a local directory) and the toolchains on its path to the statement the server serves")
	kind := fs.String("kind", workspace.KindLocal, "the workspace's kind as the session records it: "+strings.Join(kinds, ", "))
	ref := fs.String("ref", "", "the workspace's ref as the session records it: with --kind container the digest of the container's image (sha256:<64 hex>), required; with --kind remote the default is this machine's host name; refused with --kind local, which has none")
	host := fs.String("host", "", "the machine the workspace is on, as the session records it: a host name or ssh alias, never user@, since it lands in session files a program may publish; the default for --kind local is this machine's host name, and for another kind none")
	instance := fs.String("instance", "", "the file system's instance as the session records it: a container's ID, set when a restart gives a new file system")
	project := fs.String("project", "", "the project's identity where --ref is not it, such as a box's name beside its image's digest; the default is the ref")
	serversFile := fs.String("servers", "", "a JSON file declaring MCP servers a client may start, each run in --dir ({\"servers\":[{\"name\",\"description\",\"command\",\"args\",\"env\"}]}); needs --processes; outside --dir, owned by this user and writable by no other; each command an absolute path or a bare name, of a program outside --dir; no secrets, since the client can run commands here")
	languageServers := fs.String("language-servers", "", "the language servers a query or language_server start may start, as a comma list of ecosystems ("+strings.Join(languageNames(), ", ")+") or all; empty offers no language tools. A language server runs the project's code to analyse it, so naming an ecosystem here is the consent to start its server; nothing starts one but a query or language_server start; needs a workspace that starts processes")
	checksFile := fs.String("checks", "", "a JSON file naming checks the model may run in place ({\"checks\":{name:{plan,description}},\"check_kept_runs\":N,\"check_clip_bytes\":N}, the box config's shape): read once at start from this machine, outside --dir; each runs its plan's commands in --dir through the workspace, so its result says definitive:false; restore, remove, baseline and refuse_writes are refused. The file and its commands are out of reach of the file tools, not of bash, which runs as the same user on this machine; one serve process shares its check state across all its sessions")
	projectFile := fs.String("project-file", "off", "on or off (the default): read workspace.md files in --dir at start: the checks they declare (run in place as you, over files this session can write: never definitive, and the first line of each check's claim is check:project:<hash of the file>, so a harness can ask before running a changed file) and their text, which is shown with the place statement as the project's. Off by default because a served directory has no one to ask: turning it on is the consent to run the commands a workspace.md names. Services a workspace.md names are never started here. Your --checks and the shipped ecosystem checks win over a project's check of the same name")
	ecoChecks := fs.String("ecosystem-checks", "", "the ecosystems (go, rust, typescript, python, or all; a comma list) whose checks to derive from the projects in --dir, with no config: go-test and go-vet for a Go module. They run in place, through the workspace, on this machine as you, over files the session can write: nothing is restored and a pass is not definitive. Off by default. --checks entries of the same name replace them")
	languageMax := fs.Int("language-servers-max", 0, "the most language servers that run at once (0 is the library's default, 4): a start past it stops the one idle longest, and says so")
	var passEnv []string
	fs.Func("pass-env", "a variable to pass to the tools' processes although it looks like a credential (repeat for each); it reaches every command the model runs, so it is for what is not secret", func(v string) error {
		if v == "" || strings.ContainsFunc(v, func(r rune) bool { return r == '=' || r == ',' || unicode.IsSpace(r) }) {
			return errors.New("not a variable name")
		}
		passEnv = append(passEnv, v)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", serveOptions{}, 0
		}
		return "", serveOptions{}, 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(std.Err, "%s: unexpected argument %q\n", name, fs.Arg(0))
		return "", serveOptions{}, 2
	}
	if *maxRead < 0 {
		fmt.Fprintf(std.Err, "%s: --max-read %d is negative\n", name, *maxRead)
		return "", serveOptions{}, 2
	}
	if !slices.Contains(kinds, *kind) {
		fmt.Fprintf(std.Err, "%s: --kind %q: want one of %s\n", name, *kind, strings.Join(kinds, ", "))
		return "", serveOptions{}, 2
	}
	for _, f := range []struct{ flag, value string }{{"--ref", *ref}, {"--instance", *instance}, {"--project", *project}} {
		if hasControl(f.value) {
			fmt.Fprintf(std.Err, "%s: %s %q: want no control character, since it lands in session files a program may publish\n", name, f.flag, f.value)
			return "", serveOptions{}, 2
		}
	}
	if *kind == workspace.KindLocal && *ref != "" {
		fmt.Fprintf(std.Err, "%s: --ref %q: a local workspace has no ref; --ref goes with --kind container or remote\n", name, *ref)
		return "", serveOptions{}, 2
	}
	if *kind == workspace.KindContainer && !imageDigest.MatchString(*ref) {
		// A container's ref is its image's digest, and the container and
		// the machine are never in it.
		got := "none"
		if *ref != "" {
			got = fmt.Sprintf("%q", *ref)
		}
		fmt.Fprintf(std.Err, "%s: --kind container needs --ref, the digest of the container's image (sha256:<64 hex>, as docker inspect -f '{{.Image}}' <container> prints it), not %s; the container's ID goes in --instance, and a name that outlives the container in --project\n", name, got)
		return "", serveOptions{}, 2
	}
	if hasControl(*host) || strings.ContainsFunc(*host, func(r rune) bool { return r == '@' || unicode.IsSpace(r) }) {
		fmt.Fprintf(std.Err, "%s: --host %q: want a host name or ssh alias, with no @, white space or control character, since it lands in session files a program may publish\n", name, *host)
		return "", serveOptions{}, 2
	}
	if *kind == workspace.KindRemote && *ref == "" {
		if h, err := os.Hostname(); err == nil {
			*ref = h
		}
	}
	if *placeFile != "" && *placeJSON != "" {
		fmt.Fprintf(std.Err, "%s: --place and --place-json both give the made part; give one\n", name)
		return "", serveOptions{}, 2
	}
	var made *workspace.Place
	if *placeJSON != "" {
		p, err := parsePlace([]byte(*placeJSON))
		if err != nil {
			fmt.Fprintf(std.Err, "%s: --place-json: %v\n", name, err)
			return "", serveOptions{}, 2
		}
		made = p
	}
	if *placeFile != "" {
		if in, err := within(*placeFile, *dirFlag); err != nil || in {
			if err == nil {
				err = errors.New("the made part must be outside the served directory, where the tools cannot rewrite it")
			}
			fmt.Fprintf(std.Err, "%s: --place %s: %v\n", name, *placeFile, err)
			return "", serveOptions{}, 2
		}
		p, err := loadPlace(*placeFile)
		if err != nil {
			fmt.Fprintf(std.Err, "%s: --place %s: %v\n", name, *placeFile, err)
			return "", serveOptions{}, 2
		}
		made = p
	}
	// One environment for the tools' processes and for looking up the declared
	// servers' commands.
	env := tools.DefaultEnv(passEnv)
	var servers []handshake.DeclaredServer
	var programs []string
	if *serversFile != "" {
		if !*processes {
			fmt.Fprintf(std.Err, "%s: --servers needs --processes, through which a client starts a server\n", name)
			return "", serveOptions{}, 2
		}
		s, err := loadServers(*serversFile, *dirFlag)
		if err == nil {
			programs, err = resolveCommands(s, env, *dirFlag)
		}
		if err != nil {
			fmt.Fprintf(std.Err, "%s: --servers %s: %v\n", name, *serversFile, err)
			return "", serveOptions{}, 2
		}
		servers = s
	}
	if *languageMax < 0 {
		fmt.Fprintf(std.Err, "%s: --language-servers-max %d is negative\n", name, *languageMax)
		return "", serveOptions{}, 2
	}
	checks := o.Checks
	checkKept, checkClip := o.CheckKeptRuns, o.CheckClipBytes
	if *checksFile != "" {
		if in, err := within(*checksFile, *dirFlag); err != nil || in {
			if err == nil {
				err = errors.New("it must be outside the served directory, where the tools could rewrite it")
			}
			fmt.Fprintf(std.Err, "%s: --checks %s: %v\n", name, *checksFile, err)
			return "", serveOptions{}, 2
		}
		f, err := loadChecks(*checksFile)
		if err != nil {
			fmt.Fprintf(std.Err, "%s: --checks %s: %v\n", name, *checksFile, err)
			return "", serveOptions{}, 2
		}
		merged := map[string]check.Check{}
		for n, c := range o.Checks {
			merged[n] = c
		}
		for n, c := range f.Checks {
			if _, dup := merged[n]; dup {
				fmt.Fprintf(std.Err, "%s: --checks %s: the check %q is also given by the program's own options\n", name, *checksFile, n)
				return "", serveOptions{}, 2
			}
			merged[n] = c
		}
		checks = merged
		if f.CheckKeptRuns > 0 {
			checkKept = f.CheckKeptRuns
		}
		if f.CheckClipBytes > 0 {
			checkClip = f.CheckClipBytes
		}
	}
	ecosystem := o.EcosystemChecks
	if *ecoChecks != "" {
		for _, n := range strings.Split(*ecoChecks, ",") {
			n = strings.TrimSpace(n)
			if _, ok := ecosystemShipped()[n]; !ok && n != "all" {
				fmt.Fprintf(std.Err, "%s: --ecosystem-checks: no checks are shipped for %q: want all or one of %s\n", name, n, strings.Join(slices.Sorted(maps.Keys(ecosystemShipped())), ", "))
				return "", serveOptions{}, 2
			}
			ecosystem = append(ecosystem, n)
		}
	}
	if len(checks) > 0 {
		if err := check.ValidateInPlace(checks); err != nil {
			fmt.Fprintf(std.Err, "%s: checks: %v\n", name, err)
			return "", serveOptions{}, 2
		}
		if checkKept < 0 || checkClip < 0 {
			fmt.Fprintf(std.Err, "%s: checks: check_kept_runs and check_clip_bytes are not negative\n", name)
			return "", serveOptions{}, 2
		}
	}
	if *projectFile != "on" && *projectFile != "off" {
		fmt.Fprintf(std.Err, "%s: --project-file %q: want on or off\n", name, *projectFile)
		return "", serveOptions{}, 2
	}
	var language []string
	if *languageServers != "" {
		l, err := lang.Resolve(strings.Split(*languageServers, ","))
		if err != nil {
			fmt.Fprintf(std.Err, "%s: --language-servers: %v\n", name, err)
			return "", serveOptions{}, 2
		}
		language = l
	}
	return *dirFlag, serveOptions{
		processes: *processes, maxRead: *maxRead, place: made, observe: *observe, env: env,
		kind: *kind, ref: *ref, host: *host, instance: *instance, project: *project,
		servers: servers, programs: programs, language: language, languageMax: *languageMax,
		checks: checks, ecosystem: ecosystem, projectFile: *projectFile == "on", checkKept: checkKept, checkClip: checkClip, checkState: o.CheckStateDir, stderr: std.Err,
	}, -1
}

// Serve is the serve command: it parses its flags and serves the directory
// over standard input and output until the client hangs up or ctx ends. It
// returns the exit status: 0 for success, 1 for a failure to serve and 2
// for a usage error.
func Serve(ctx context.Context, args []string, std Stdio, o Options) int {
	dir, so, code := parseServe(args, std, o)
	if code >= 0 {
		return code
	}
	// The same framing as sdk.StdioTransport, over the streams given. Its
	// writer is not closed with the connection, so standard output stays
	// open for the process's end.
	t := &sdk.IOTransport{Reader: io.NopCloser(std.In), Writer: nopCloser{std.Out}}
	if err := serveDir(ctx, t, dir, o, so); err != nil {
		fmt.Fprintf(std.Err, "%s: %v\n", o.name(), err)
		return 1
	}
	return 0
}

// serveOptions are serve's flags that the server takes.
type serveOptions struct {
	processes bool
	maxRead   int64
	place     *workspace.Place // the made part of the place statement; nil is none
	observe   bool
	env       []string // what the tools' processes start with
	// What the session records of the workspace.
	kind, ref, host, instance, project string
	servers                            []handshake.DeclaredServer // nil is no declaration
	programs                           []string                   // what each server's command names
	language                           []string                   // the ecosystems whose language servers may start, resolved; none offers no language tools
	languageMax                        int                        // the most language servers running at once; 0 is the library's default
	checks                             map[string]check.Check     // the checks that run in place; none offers no check tools
	ecosystem                          []string                   // the ecosystems whose checks are derived from the served directory
	derived                            []check.Derived            // what was derived from the served directory
	projectFile                        bool                       // read the served directory's workspace.md files
	projectChecks                      []project.Named            // their checks, merged with the names above
	checkKept, checkClip               int                        // the kept runs and the clip of their results; 0 is the default
	checkState                         string                     // where the runs keep their output; "" is under the user's cache directory
	stderr                             io.Writer                  // where what a result does not show is logged
}

// hasControl reports whether v holds a control character, which nothing a
// session records of the workspace may.
func hasControl(v string) bool { return strings.ContainsFunc(v, unicode.IsControl) }

// descriptor is what the session records of the served workspace, whose own
// descriptor is local. A local one keeps the machine's host name where --host
// names none; another kind has only what the flags say.
func (so serveOptions) descriptor(local workspace.Descriptor) workspace.Descriptor {
	d := workspace.Descriptor{Kind: so.kind, Ref: so.ref, Host: so.host, Instance: so.instance, Root: local.Root}
	if d.Kind == workspace.KindLocal && d.Host == "" {
		d.Host = local.Host
	}
	return d
}

// within reports whether the file at path lies in dir, either as the path is
// written (made absolute and clean) or as both resolve: the served directory's
// tools could rewrite a made part there for the next start. So a link inside dir
// to a file outside it is within, as a link outside dir to a file inside it is.
func within(path, dir string) (bool, error) {
	pa, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	da, err := filepath.Abs(dir)
	if err != nil {
		return false, err
	}
	if lies(pa, da) {
		return true, nil
	}
	f, err := resolve(path)
	if err != nil {
		return false, err
	}
	d, err := resolve(dir)
	if err != nil {
		return false, err
	}
	return lies(f, d), nil
}

// lies reports whether the clean absolute path p is d or lies under it.
func lies(p, d string) bool {
	return p == d || strings.HasPrefix(p, strings.TrimSuffix(d, string(filepath.Separator))+string(filepath.Separator))
}

// resolve is path made absolute with its links resolved.
func resolve(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// loadPlace reads the made part of a place statement from the JSON file at
// path, as parsePlace takes it.
func loadPlace(path string) (*workspace.Place, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parsePlace(b)
}

// parsePlace is b, the JSON of the made part of a place statement. It is
// refused unless it is valid (workspace.Place.Validate) and passes
// place.CheckMade: every member and list item in it is made, since an observed
// or declared item is the place's own word, which the server finds for itself
// with --observe, so a made part that carries one is a mistake in the file.
// Members the statement's type does not know are ignored, as RFC 0001 §13 has a
// reader do.
func parsePlace(b []byte) (*workspace.Place, error) {
	var p workspace.Place
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("not a place statement: %w", err)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if err := place.CheckMade(p); err != nil {
		return nil, err
	}
	return &p, nil
}

// serveDir serves dir's tool sets over t until the client hangs up or ctx
// ends. When ctx ends, the server stops reading t, so the calls it is running
// are cancelled, and the processes the server started are ended first, as
// offer.ServeOptions.Done asks.
func assemble(ctx context.Context, dir string, o Options, so serveOptions) (*assembled, error) {
	local, err := workspace.NewLocal(dir, so.env)
	if err != nil {
		return nil, err
	}
	var (
		ws     workspace.Workspace = local
		digest string
	)
	if so.servers != nil {
		declared, err := declare(local, so.servers, so.programs)
		if err != nil {
			return nil, errors.Join(err, local.Close())
		}
		ws, digest = declared, handshake.ServersDigest(so.servers)
	}
	files := tools.NewFiles(ws)
	sets, err := o.sets(ws, files)
	if err != nil {
		return nil, errors.Join(err, ws.Close())
	}
	made := so.place
	// The language servers end before the workspace they run in does.
	var prov *lang.Provider
	if len(so.language) > 0 {
		prov, err = lang.New(lang.Options{Enabled: so.language, AllowStart: o.AllowStart, MaxRunning: so.languageMax})
		if err != nil {
			return nil, errors.Join(err, ws.Close())
		}
		if !prov.Offered(ws) {
			return nil, errors.Join(errors.New("--language-servers needs a workspace that starts processes, which this one does not"), ws.Close())
		}
		sets = append(sets, prov.Builder())
		made = withNotes(made, prov.Notes(ctx, ws))
	}
	var derived []check.Derived
	if len(so.ecosystem) > 0 {
		ds, rep, derr := check.DiscoverEcosystem(ctx, ws.FS(), check.EcosystemOptions{Enabled: so.ecosystem})
		switch {
		case derr != nil:
			made = withNotes(made, []workspace.Note{{Source: workspace.SourceMade, Text: "ecosystem checks: not derived: the directory could not be searched for projects"}})
		case len(ds) == 0:
			made = withNotes(made, []workspace.Note{{Source: workspace.SourceMade, Text: "ecosystem checks: no project of the enabled ecosystems (" + strings.Join(so.ecosystem, ", ") + ") was found"}})
		default:
			derived = ds
			if rep.DirsCut || rep.EntriesCut || rep.ChecksCut {
				made = withNotes(made, []workspace.Note{{Source: workspace.SourceMade, Text: "ecosystem checks: the search for projects stopped short, so a project may be missing"}})
			}
		}
	}
	if so.projectFile {
		files, notes, _ := check.ReadProject(ctx, ws.FS())
		for _, n := range notes {
			made = withNotes(made, []workspace.Note{{Source: workspace.SourceMade, Text: n}})
		}
		var dn, cn []string
		for _, d := range derived {
			dn = append(dn, d.Name)
		}
		for n := range so.checks {
			cn = append(cn, n)
		}
		var mnotes []string
		so.projectChecks, mnotes = project.Merge(files, dn, cn)
		for _, n := range mnotes {
			made = withNotes(made, []workspace.Note{{Source: workspace.SourceMade, Text: "workspace.md: " + strings.Join(strings.Fields(n), " ")}})
		}
		texts, leftOut := check.ProjectTexts(files)
		if len(texts) > 0 {
			var p workspace.Place
			if made != nil {
				p = *made
			}
			p.ProjectText = append(slices.Clone(p.ProjectText), texts...)
			made = &p
		}
		if leftOut > 0 {
			made = withNotes(made, []workspace.Note{{Source: workspace.SourceMade, Text: fmt.Sprintf("workspace.md: the text of %d more files is left out of this statement: read the files", leftOut)}})
		}
	}
	if len(so.checks) > 0 || len(derived) > 0 || len(so.projectChecks) > 0 {
		so.derived = derived
		eng, err := inPlaceChecks(dir, files, so)
		if err != nil {
			var perr error
			if prov != nil {
				perr = prov.Close()
			}
			return nil, errors.Join(err, perr, ws.Close())
		}
		sets = append(sets, func(toolset.Env) (toolset.Set, error) { return eng.Set(), nil })
		made = withNotes(made, eng.Notes())
	}
	env := toolset.Env{Workspace: ws, Files: files, MaxReadBytes: so.maxRead}
	srv, err := offer.NewServer(offer.ServeOptions{
		Name:         defaultName,
		Version:      o.version(),
		Descriptor:   so.descriptor(ws.Descriptor()),
		Project:      so.project,
		Done:         ctx.Done(),
		MaxReadBytes: so.maxRead,
		Processes:    so.processes,
		Place:        made,
		Observe:      so.observe,

		ServersDigest: digest,
	}, env, sets...)
	if err != nil {
		var perr error
		if prov != nil {
			perr = prov.Close()
		}
		return nil, errors.Join(err, perr, ws.Close())
	}
	return &assembled{srv: srv, prov: prov, ws: ws}, nil
}

// assembled is what serve offers for a directory and its options: the server of the sets, the
// language provider it started and the workspace, which end in that order.
type assembled struct {
	srv  *offer.Server
	prov *lang.Provider
	ws   workspace.Workspace
}

// close ends the sessions' tools, then the language servers, then the workspace.
func (a *assembled) close() error {
	err := a.srv.Close()
	if a.prov != nil {
		err = errors.Join(err, a.prov.Close())
	}
	return errors.Join(err, a.ws.Close())
}

// serveDir serves the directory over t until its client hangs up or ctx ends.
func serveDir(ctx context.Context, t sdk.Transport, dir string, o Options, so serveOptions) error {
	a, err := assemble(ctx, dir, o, so)
	if err != nil {
		return err
	}
	return errors.Join(a.srv.Run(ctx, t), a.close())
}

// withNotes is the made part with notes added, a copy: nil made is none.
func withNotes(made *workspace.Place, notes []workspace.Note) *workspace.Place {
	var p workspace.Place
	if made != nil {
		p = *made
	}
	p.Notes = append(slices.Clone(p.Notes), notes...)
	return &p
}

// languageNames are the ecosystems with a shipped language server.
func languageNames() []string {
	names, _ := lang.Resolve([]string{"all"})
	return names
}

// checksFile is the file --checks names: the box config's checks, kept runs and
// clip.
type checksFile struct {
	Checks         map[string]check.Check `json:"checks"`
	CheckKeptRuns  int                    `json:"check_kept_runs,omitempty"`
	CheckClipBytes int                    `json:"check_clip_bytes,omitempty"`
}

// loadChecks reads the file at path, from this machine, once: one JSON object
// with no unknown field and no data after it.
func loadChecks(path string) (checksFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return checksFile{}, err
	}
	var f checksFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return checksFile{}, fmt.Errorf("not a checks file: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return checksFile{}, errors.New("not a checks file: data after the object")
	}
	if len(f.Checks) == 0 {
		return checksFile{}, errors.New("the file names no check")
	}
	return f, nil
}

// inPlaceChecks is the checks of serve: the check engine over the served directory,
// whose runs keep their output outside it. package check builds it, words and all, so
// a harness that builds the set in process says the same.
func inPlaceChecks(dir string, files *tools.Files, so serveOptions) (*check.Engine, error) {
	return check.NewInPlaceEngine(files, so.checks, check.InPlaceOptions{
		Dir: dir, StateDir: so.checkState, KeptRuns: so.checkKept, ClipBytes: so.checkClip, Derived: so.derived, Project: so.projectChecks,
		OnError: func(ref string, err error) {
			if so.stderr != nil {
				fmt.Fprintf(so.stderr, "workspace-mcp: check %s: %v\n", ref, err)
			}
		},
	})
}

// ecosystemShipped are the ecosystems that have checks shipped.
func ecosystemShipped() map[string][]checks.Default { return checks.Shipped() }
