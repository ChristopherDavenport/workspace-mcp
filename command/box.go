package command

// The box command: <name> box serves a box (package box) over MCP on
// standard input and output. Each session the box serves makes one place over
// the location, through agentworkspace's docker maker, and the place's own
// serve is run in it, so the session's tools act in the place. At start it
// removes what the units of a box that died left behind (sweep.go).
//
// The place's network is the config's network: off (the default, no route
// out), allow (the hosts it names) or on (any host). An allow or on network
// goes through an egress proxy, which is this binary's hidden subcommand
// `box egress ARGS...`: a sidecar runs it, and it serves
// container.ProxyMain. The place's fetch goes through the same proxy, and its
// ecosystems are the shipped ones (with the hosts of fetch_allow), of which those of --dir and the projects
// below it are named. The egress subcommand is internal: a person does not run
// it, and its flags are ProxyMain's.

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ChristopherDavenport/agentecosystem/checks"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/checkout"
	"github.com/ChristopherDavenport/agentworkspace/container"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/box"
	lang "github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/place"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// offeringPath is the place's offering binary, which the maker mounts read-only
// in every place (checkout.DockerOptions.Offering).
const offeringPath = "/usr/local/bin/workspace-offer"

// boxSkill is the Agent Skill that teaches a client to drive a box, which
// export-skill writes.
//
//go:embed box_skill.md
var boxSkill string

// exportSkillName is the directory export-skill makes in DIR, and the skill's
// name in its front matter.
const exportSkillName = "workspace-mcp-box"

// exportBoxSkill is box export-skill DIR: it writes the box skill to
// DIR/workspace-mcp-box/SKILL.md, making that directory. DIR must exist. It
// returns 0 on success, 1 when the files cannot be written and 2 for a usage
// error.
func exportBoxSkill(args []string, stderr io.Writer, o Options) int {
	name := o.name() + " box export-skill"
	if len(args) != 1 {
		fmt.Fprintf(stderr, "%s: want one directory, DIR\n", name)
		return 2
	}
	dir := args[0]
	info, err := os.Stat(dir)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}
	if !info.IsDir() {
		fmt.Fprintf(stderr, "%s: %s is not a directory\n", name, dir)
		return 2
	}
	skill, err := o.skill()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	sub := filepath.Join(dir, exportSkillName)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(sub, "SKILL.md"), []byte(skill), 0o644); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}

// skillCommand is how the box skill says a client's configuration runs the
// server, up to its flags, for workspace-mcp.
const skillCommand = `{"command": "workspace-mcp", "args": ["box",`

// skill is the box skill with the command that runs this program's box: the
// words of its name, the first the command and the rest before box. Where the
// skill says "workspace-mcp box" in its text it says the program's name and
// box; the skill's own name stays.
func (o Options) skill() (string, error) {
	words := strings.Fields(o.name())
	if len(words) == 0 {
		return "", fmt.Errorf("the program's name %q has no words", o.Name)
	}
	quoted := make([]string, len(words))
	for i, w := range append(words[1:], "box") {
		b, err := json.Marshal(w)
		if err != nil {
			return "", err
		}
		quoted[i] = string(b)
	}
	command, err := json.Marshal(words[0])
	if err != nil {
		return "", err
	}
	line := fmt.Sprintf(`{"command": %s, "args": [%s,`, command, strings.Join(quoted, ", "))
	skill := strings.ReplaceAll(boxSkill, defaultName+" box", strings.Join(words, " ")+" box")
	return strings.Replace(skill, skillCommand, line, 1), nil
}

// boxConfig is the JSON file the box command reads with --config. Its fields
// are strict: an unknown field is refused.
type boxConfig struct {
	// Image is the container image every place runs. Required.
	Image string `json:"image"`
	// Runtime is the isolation runtime, runsc, kata or runc. "" is the maker's
	// default, runsc.
	Runtime string `json:"runtime,omitempty"`
	// Limits are the resource limits each place asks for. A zero field takes
	// the maker's default.
	Limits struct {
		CPUs        float64 `json:"cpus,omitempty"`
		MemoryBytes int64   `json:"memory_bytes,omitempty"`
		PIDs        int     `json:"pids,omitempty"`
	} `json:"limits,omitempty"`
	// StateDir holds each place's state (checkout.DockerOptions.StateDir). It
	// must be absolute when it is set.
	StateDir string `json:"state_dir,omitempty"`
	// LockDir holds the containers' locks (checkout.DockerOptions.LockDir).
	LockDir string `json:"lock_dir,omitempty"`
	// Allow is what a session's make may choose beyond the box's request. The
	// --allow-rw and --allow-persistent flags allow the same.
	Allow struct {
		RW         bool `json:"rw,omitempty"`
		Persistent bool `json:"persistent,omitempty"`
		// Groups lets a make or a derive put its place on a network it shares with the
		// places of other sessions of this server (box.Allow.Groups). It has no flag: only
		// --listen serves more than one session. A config that sets it is held to
		// openOwn's checks and may not be inside --dir.
		Groups bool `json:"groups,omitempty"`
	} `json:"allow,omitempty"`
	// Network is the place's network. Its internet is off (the default: no
	// route out), allow (the hosts in network.allow, through the egress proxy)
	// or on (any host, through the same proxy). Hosts are given with allow alone.
	Network struct {
		Internet string   `json:"internet,omitempty"`
		Allow    []string `json:"allow,omitempty"`
	} `json:"network,omitempty"`
	// FetchAllow are hosts, by ecosystem, that a fetch may reach beside those the
	// ecosystem ships with (place.Ecosystems). A config that gives any is held to
	// openOwn's checks and may not be inside --dir, so that no project widens it.
	FetchAllow map[string][]string `json:"fetch_allow,omitempty"`
	// Servers are the MCP servers the box offers apart from the place, each a
	// unit (package unit) in containers of its own. A config that declares any
	// is held to openOwn's checks and may not be inside --dir.
	Servers []boxServer `json:"servers,omitempty"`
	// Checks are the named checks the model may run (package box's Check): the
	// server's own plans, never read from the place.
	Checks map[string]box.Check `json:"checks,omitempty"`
	// EcosystemChecks says which ecosystems' checks the box derives from the place's projects:
	// a list of names (go, rust, typescript, python), "all" (the default when absent) or "off".
	EcosystemChecks ecoChecks `json:"ecosystem_checks,omitempty"`
	// ProjectFile is "on" (the default) or "off": whether a project's own file, workspace.md, is
	// read: the checks it declares, the compose file its services come from and its body of
	// context. In a place cloned from the person's directory the file is the one the pin holds;
	// where an agent could have written it (mode rw, resumed work) it is not in force.
	ProjectFile string `json:"project_file,omitempty"`
	// PeersMax is how many derived places the box's sessions hold at once (box.Options.MaxDerived);
	// zero is 4.
	PeersMax int `json:"peers_max,omitempty"`
	// GonePlaceArgument and GonePlaceIdleSeconds are the members place_argument and
	// place_idle_seconds, which a box no longer has: a derived place is reached through a
	// session of its own. They are still accepted when parsing, whatever their value,
	// do nothing, and the box says so once at start (goneMemberNote). To be removed, with the
	// note, in the release after.
	GonePlaceArgument    json.RawMessage `json:"place_argument,omitempty"`
	GonePlaceIdleSeconds json.RawMessage `json:"place_idle_seconds,omitempty"`
	// LanguageServers are the ecosystems whose language servers a session may
	// start in its place, as language.Resolve takes them (names, or "all"); none
	// offers no language tools. The file is the server's own, which the model
	// cannot write, so naming an ecosystem here is the consent to start its server
	// (as serve's --language-servers is).
	LanguageServers []string `json:"language_servers,omitempty"`
	// LanguageServersMax is the most language servers running at once in a place; 0
	// is the library's default.
	LanguageServersMax int `json:"language_servers_max,omitempty"`
	// CheckKeptRuns is how many runs' output the maker keeps for each place
	// (checkout's MaxKeptRuns); zero is checkout's default. The box reads the
	// maker's own number back (KeptRuns), so there is one.
	CheckKeptRuns int `json:"check_kept_runs,omitempty"`
	// CheckClipBytes is how much of the end of a command's output a check's
	// result carries; zero is 4096.
	CheckClipBytes int `json:"check_clip_bytes,omitempty"`
	// Services are the containers that run beside each place, from the person's compose
	// file (see ServicesConfig). The images they may run are listed here, and the maker
	// never pulls them. Absent offers none.
	Services *ServicesConfig `json:"services,omitempty"`
}

// The values of the config's network.internet.
const (
	internetOff   = "off"
	internetOn    = "on"
	internetAllow = "allow"
)

// boxFlags are the box command's flags that the options take.
type boxFlags struct {
	dir             string // the location, absolute and clean
	maxRead         int64  // the read limit asked of each place's offering; 0 is the default
	allowRW         bool
	allowPersistent bool
}

// loadBoxConfig reads the config at path: one JSON object, with no unknown
// field and no data after it, and with the image named. A config that says what only
// the person may (boxConfig.own) is read from a file openOwn takes: not a link, owned
// by this user and not writable by others.
func loadBoxConfig(path string) (boxConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return boxConfig{}, err
	}
	defer f.Close()
	cfg, err := decodeBoxConfig(f)
	if err != nil || cfg.own() == "" {
		return cfg, err
	}
	own, err := openOwn(path)
	if err != nil {
		return boxConfig{}, fmt.Errorf("it %s, so it must be a file of your own: %w", cfg.own(), err)
	}
	defer own.Close()
	return decodeBoxConfig(own)
}

// own says what in the config only a file of the person's own may say: servers, which
// get secrets, fetch_allow, which opens a host to what a fetch runs, and allow.groups,
// which opens one place to another. "" is nothing.
func (c boxConfig) own() string {
	switch {
	case len(c.Servers) > 0:
		return "declares servers"
	case len(c.FetchAllow) > 0:
		return "sets fetch_allow"
	case c.Allow.Groups:
		return "sets allow.groups"
	}
	return ""
}

// decodeBoxConfig is loadBoxConfig's reading of r.
func decodeBoxConfig(r io.Reader) (boxConfig, error) {
	var cfg boxConfig
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return boxConfig{}, fmt.Errorf("not a box config: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return boxConfig{}, errors.New("not a box config: data after the object")
	}
	if cfg.Image == "" {
		return boxConfig{}, errors.New("the config names no image")
	}
	if l := cfg.Limits; l.CPUs < 0 || l.MemoryBytes < 0 || l.PIDs < 0 {
		return boxConfig{}, fmt.Errorf("limits cpus %v, memory_bytes %d and pids %d are negative", l.CPUs, l.MemoryBytes, l.PIDs)
	}
	if err := checkNetwork(cfg.Network.Internet, cfg.Network.Allow); err != nil {
		return boxConfig{}, err
	}
	if _, err := place.Ecosystems(cfg.FetchAllow); err != nil {
		return boxConfig{}, fmt.Errorf("fetch_allow: %w", err)
	}
	if err := checkServers(cfg.Servers); err != nil {
		return boxConfig{}, err
	}
	if err := cfg.EcosystemChecks.check(); err != nil {
		return boxConfig{}, err
	}
	if err := checkProjectFile(cfg.ProjectFile); err != nil {
		return boxConfig{}, err
	}
	if cfg.PeersMax < 0 {
		return boxConfig{}, fmt.Errorf("peers_max %d is negative", cfg.PeersMax)
	}
	if cfg.LanguageServersMax < 0 {
		return boxConfig{}, fmt.Errorf("language_servers_max %d is negative", cfg.LanguageServersMax)
	}
	if len(cfg.LanguageServers) > 0 {
		names, err := lang.Resolve(cfg.LanguageServers)
		if err != nil {
			return boxConfig{}, fmt.Errorf("language_servers: %w", err)
		}
		cfg.LanguageServers = names
	}
	if cfg.CheckKeptRuns < 0 || cfg.CheckClipBytes < 0 {
		return boxConfig{}, fmt.Errorf("check_kept_runs %d and check_clip_bytes %d are negative", cfg.CheckKeptRuns, cfg.CheckClipBytes)
	}
	if err := cfg.Services.Check(); err != nil {
		return boxConfig{}, err
	}
	if err := box.CheckChecks(cfg.Checks); err != nil {
		return boxConfig{}, err
	}
	if cfg.Services == nil {
		for _, n := range slices.Sorted(maps.Keys(cfg.Checks)) {
			if len(cfg.Checks[n].Services) > 0 {
				return boxConfig{}, fmt.Errorf("check %q names services, but the config has no services member", n)
			}
		}
	}
	return cfg, nil
}

// checkNetwork refuses a network the place cannot have: an internet other than
// off, on or allow (or the empty default, off); allow with no host; hosts with
// an internet other than allow; and an empty host.
func checkNetwork(internet string, hosts []string) error {
	switch internet {
	case "", internetOff, internetOn, internetAllow:
	default:
		return fmt.Errorf("network.internet %q: want %s, %s or %s", internet, internetOff, internetOn, internetAllow)
	}
	if internet == internetAllow && len(hosts) == 0 {
		return errors.New("network.internet is allow, but network.allow names no host")
	}
	if internet != internetAllow && len(hosts) > 0 {
		return fmt.Errorf("network.allow names hosts, which need network.internet %q", internetAllow)
	}
	for _, h := range hosts {
		if h == "" {
			return errors.New("network.allow names an empty host")
		}
	}
	return nil
}

// boxNetwork is the place's network for cfg's internet and hosts, the networks
// the maker lists for it, and the egress sidecar an allow or on network goes
// through. Off, and no internet named, is a network with no route out and no
// sidecar.
func boxNetwork(cfg boxConfig, sidecar *container.ProxySidecar) (*workspace.PlaceNetwork, []string, *container.ProxySidecar, error) {
	none := string(container.NetworkNone)
	allow := string(container.NetworkAllow)
	switch cfg.Network.Internet {
	case "", internetOff:
		return &workspace.PlaceNetwork{Mode: none}, []string{none}, nil, nil
	case internetAllow:
		return &workspace.PlaceNetwork{Mode: allow, Hosts: slices.Clone(cfg.Network.Allow)}, []string{none, allow}, sidecar, nil
	case internetOn:
		return &workspace.PlaceNetwork{Mode: allow, Hosts: []string{"*"}}, []string{none, allow}, sidecar, nil
	}
	return nil, nil, nil, fmt.Errorf("network.internet %q: want %s, %s or %s", cfg.Network.Internet, internetOff, internetOn, internetAllow)
}

// boxPlan is the maker's options for cfg over dir, with self, this binary, as
// the place's offering and as the program of the egress sidecar and the fetch
// proxy, which it runs as o's words followed by box egress. It also returns the place's network and the ecosystems
// of dir and the projects below it (place.Declared), which the request names. It
// reads dir, to detect the ecosystems, and makes nothing.
func (o Options) boxPlan(ctx context.Context, cfg boxConfig, dir, self string) (checkout.DockerOptions, *workspace.PlaceNetwork, []workspace.Ecosystem, error) {
	sidecar := &container.ProxySidecar{Binary: self, Args: o.words("box", "egress")}
	nw, networks, placeProxy, err := boxNetwork(cfg, sidecar)
	if err != nil {
		return checkout.DockerOptions{}, nil, nil, err
	}
	all, err := place.Ecosystems(cfg.FetchAllow)
	if err != nil {
		return checkout.DockerOptions{}, nil, nil, fmt.Errorf("ecosystems: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return checkout.DockerOptions{}, nil, nil, fmt.Errorf("--dir %s: %w", dir, err)
	}
	defer root.Close()
	eco := place.Declared(ctx, root, all)
	// An ended ctx gives none, which must not pass for a dir with none.
	if err := ctx.Err(); err != nil {
		return checkout.DockerOptions{}, nil, nil, err
	}
	opts := checkout.DockerOptions{
		StateDir:   cfg.StateDir,
		LockDir:    cfg.LockDir,
		Runtime:    workspace.Runtime(cfg.Runtime),
		Networks:   networks,
		PlaceProxy: placeProxy,
		FetchProxy: sidecar,
		Ecosystems: all,
		Offering:   self,

		MaxKeptRuns: cfg.CheckKeptRuns,
		Groups:      cfg.Allow.Groups,
	}
	if cfg.Services != nil {
		opts.Services = cfg.Services.Options()
	}
	return opts, nw, eco, nil
}

// boxOptions are the box's options for cfg, the flags f, the maker m, the
// place's network nw, the ecosystems whose names the request names (from
// boxPlan) and sets, the sets the places' offering serves.
// Each place is made over f.dir from cfg's image and limits. Its offering is
// this binary, mounted in the place, which serves the place's own directory:
// the directory the maker starts the place in, which is the descriptor's root.
// Offer omits --max-read when the read limit is zero. MaxReadBytes is the
// read limit; the box sets no MaxLimits.
func (o Options) boxOptions(cfg boxConfig, f boxFlags, m *checkout.DockerMaker, nw *workspace.PlaceNetwork, eco []workspace.Ecosystem, sets []toolset.Builder) box.Options {
	var names []string
	for _, e := range eco {
		names = append(names, e.Name)
	}
	maxRead := f.maxRead
	var services box.Services
	if cfg.Services != nil {
		services = box.Services{Caps: cfg.Services.Caps()}
		if cfg.Services.File != "" {
			services.Read = cfg.Services.Reader(f.dir)
		}
		if cfg.ProjectFile != projectFileOff {
			services.Project = cfg.Services.ProjectReader(f.dir)
		}
	}
	return box.Options{
		Services:       services,
		ProjectFileOff: cfg.ProjectFile == projectFileOff,
		Name:           defaultName,
		Version:        o.version(),
		Maker:          m,
		ExecArgv: func(ctx context.Context, id string, argv []string) ([]string, error) {
			return m.ExecArgv(ctx, id, checkout.ExecRequest{Argv: argv, Interactive: true})
		},
		Persistent: m.Persistent,
		Request: workspace.MakeRequest{
			Location: f.dir,
			Image:    cfg.Image,
			Limits: workspace.MakeLimits{
				CPUs:        cfg.Limits.CPUs,
				MemoryBytes: cfg.Limits.MemoryBytes,
				PIDs:        cfg.Limits.PIDs,
			},
			Network:    nw,
			Ecosystems: names,
		},
		Allow: box.Allow{
			RW:         cfg.Allow.RW || f.allowRW,
			Persistent: cfg.Allow.Persistent || f.allowPersistent,
			Groups:     cfg.Allow.Groups,
		},
		Offer: func(made workspace.Made) []string {
			argv := append([]string{offeringPath}, o.words("serve", "--dir", made.Descriptor.Root, "--processes", "--observe")...)
			if maxRead > 0 {
				argv = append(argv, "--max-read", strconv.FormatInt(maxRead, 10))
			}
			// The language servers, if the config names any, are the box's to add
			// (box.Options.Language): the place's own program runs them, in the place.
			return argv
		},
		Sets:            sets,
		MaxReadBytes:    maxRead,
		Language:        box.Language{Servers: cfg.LanguageServers, Max: cfg.LanguageServersMax},
		MaxDerived:      cfg.PeersMax,
		EcosystemChecks: box.EcosystemChecks{Enabled: cfg.EcosystemChecks.enabled()},
		StateDir:        cfg.StateDir,
		PlaceExists:     placeDirExists(cfg.StateDir),
		Checks:          cfg.Checks,
		KeptRuns:        m.KeptRuns(),
		ClipBytes:       cfg.CheckClipBytes,
	}
}

// checkRequest reports every way the box's request r breaks workspace's request
// rules, joined, or nil for a valid one. The request has no mode (each make sets
// one), so r is checked as the clone mode every make defaults to, which is the
// same checks: a bad host, port, duplicate or count is refused at start, not at
// each make.
func checkRequest(r workspace.MakeRequest) error {
	r.Mode = workspace.ModeClone
	return r.Check()
}

// boxEgress is box egress ARGS...: the egress proxy a place's sidecar runs,
// with the arguments container.ProxyMain reads (--listen, --rules, --check).
// Its flags are not parsed here. It returns 0 when the proxy ends cleanly and
// 1 when it fails.
func boxEgress(ctx context.Context, args []string, stderr io.Writer, o Options) int {
	if err := container.ProxyMain(ctx, args, stderr); err != nil {
		fmt.Fprintf(stderr, "%s box egress: %v\n", o.name(), err)
		return 1
	}
	return 0
}

// endingReader is r, and closes ended at r's first error, its end among them.
type endingReader struct {
	r     io.Reader
	once  sync.Once
	ended chan struct{}
}

func (e *endingReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil {
		e.once.Do(func() { close(e.ended) })
	}
	return n, err
}

// Box is the box command: it parses its flags, makes the docker maker
// and serves the box over standard input and output until the client hangs up
// or ctx ends. It returns the exit status: 0 for success, 1 for a failure to
// serve and 2 for a usage error. The argument egress runs the egress proxy a
// place's sidecar runs instead, and export-skill writes the box skill. A
// config with units takes their secrets out of this process's environment (see
// Options).
func Box(ctx context.Context, args []string, std Stdio, o Options) int {
	stderr := std.Err
	name := o.name() + " box"
	if len(args) > 0 && args[0] == "export-skill" {
		return exportBoxSkill(args[1:], stderr, o)
	}
	if len(args) > 0 && args[0] == "egress" {
		return boxEgress(ctx, args[1:], stderr, o)
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "the location the box's places are made over; its ecosystems are detected from it")
	config := fs.String("config", "", "a JSON file with the place's image (required), runtime, limits, state and lock directories, what a session may choose, the network (network.internet off, on or allow, and network.allow hosts) and the servers, units of their own images with their secrets' names, which make the file one that must be yours and outside --dir")
	maxRead := fs.Int64("max-read", 0, "the most bytes of a file that read scans, edit rewrites and bash's analyzer reads in a place (0 is the tools' default)")
	allowRW := fs.Bool("allow-rw", false, "let a session's make choose mode rw, which the maker may refuse")
	allowPersistent := fs.Bool("allow-persistent", false, "let a session's make choose a persistent place")
	var lf listenFlags
	lf.register(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", name, fs.Arg(0))
		return 2
	}
	if *maxRead < 0 {
		fmt.Fprintf(stderr, "%s: --max-read %d is negative\n", name, *maxRead)
		return 2
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "%s: --dir %s: %v\n", name, *dir, err)
		return 2
	}
	if *config == "" {
		fmt.Fprintf(stderr, "%s: --config is required: the place's image is named there\n", name)
		return 2
	}
	if err := lf.check(abs); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 2
	}
	bs, err := o.NewBoxServer(ctx, BoxServerOptions{
		Config: *config, Dir: abs, MaxRead: *maxRead, AllowRW: *allowRW, AllowPersistent: *allowPersistent, Stderr: stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		var u *usageError
		if errors.As(err, &u) {
			return 2
		}
		return 1
	}
	defer bs.Close()
	srv, cfg := bs.Server, bs.cfg
	// The units' sweep runs while the box serves, so that neither initialize
	// nor a make waits for it. The box's end cuts it short, and waits for it to
	// have stopped.
	swept := make(chan struct{})
	sweepCtx, stopSweep := context.WithCancel(ctx)
	go func() {
		defer close(swept)
		o.sweepStart(sweepCtx, cfg.LockDir, stderr)
	}()
	defer func() {
		stopSweep()
		<-swept
	}()
	if lf.addr != "" {
		ln, err := startListener(bs, lf, abs, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", name, err)
			return 1
		}
		return serveListening(ctx, bs, ln, lf, std, name)
	}
	// The same framing as sdk.StdioTransport, over the streams given, as serve
	// uses. Its writer is not closed with the connection.
	input := &endingReader{r: std.In, ended: make(chan struct{})}
	t := &sdk.IOTransport{Reader: io.NopCloser(input), Writer: nopCloser{std.Out}}
	ss, err := srv.Connect(ctx, t)
	if err != nil {
		// The sweep writes to stderr too, so it has stopped before this does.
		stopSweep()
		<-swept
		fmt.Fprintf(stderr, "%s: %v\n", name, errors.Join(err, bs.Close()))
		return 1
	}
	// The input's end, the session's or the context's. A session does not end
	// while a request is in flight, and nothing cancels the request until it
	// has, so what a request may wait in is ended here first: the units, whose
	// Close cancels their starters' docker commands.
	ended := make(chan struct{})
	go func() {
		_ = ss.Wait()
		close(ended)
	}()
	select {
	case <-input.ended:
	case <-ended:
	case <-ctx.Done():
	}
	stopSweep()
	unitsErr := bs.CloseUnits()
	// The other requests are answered before Close, unless the context ended.
	select {
	case <-ended:
	case <-ctx.Done():
	}
	// Close ends the session that is still open, and waits until its place is
	// settled.
	err = errors.Join(unitsErr, bs.Close())
	<-swept
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return 1
	}
	return 0
}

// ecoChecks is the config's ecosystem_checks: a string ("all" or "off") or a list of
// ecosystem names. Absent is "all".
type ecoChecks struct {
	set   bool
	names []string
}

func (e *ecoChecks) UnmarshalJSON(b []byte) error {
	e.set = true
	var one string
	if json.Unmarshal(b, &one) == nil {
		e.names = []string{one}
		return nil
	}
	if err := json.Unmarshal(b, &e.names); err != nil {
		return errors.New(`ecosystem_checks is "all", "off" or a list of ecosystems`)
	}
	return nil
}

// MarshalJSON is the form the file had.
func (e ecoChecks) MarshalJSON() ([]byte, error) {
	if !e.set || len(e.names) == 1 {
		return json.Marshal(e.enabled())
	}
	return json.Marshal(e.names)
}

// enabled are the ecosystems to derive for: none when off.
func (e ecoChecks) enabled() []string {
	switch {
	case !e.set:
		return []string{"all"}
	case len(e.names) == 1 && e.names[0] == "off", len(e.names) == 0:
		return nil
	}
	return e.names
}

func (e ecoChecks) check() error {
	if !e.set || (len(e.names) == 1 && (e.names[0] == "off" || e.names[0] == "all")) {
		return nil
	}
	for _, n := range e.names {
		if n == "off" {
			return errors.New(`ecosystem_checks: "off" is not a name in a list`)
		}
		if _, ok := checks.Shipped()[n]; !ok && n != "all" {
			return fmt.Errorf("ecosystem_checks: no checks are shipped for %q", n)
		}
	}
	return nil
}

// placeDirExists says whether the maker's state directory still holds the place's
// directory (checkout's placeDir: <state dir>/<id>). An error other than absence counts
// as present, so a record is never removed on a doubt. With no state directory it is nil.
func placeDirExists(state string) func(string) bool {
	if state == "" {
		return nil
	}
	return func(id string) bool {
		_, err := os.Stat(filepath.Join(state, id))
		return err == nil || !errors.Is(err, fs.ErrNotExist)
	}
}

// goneMemberNote is the one sentence the box prints at start when its config names a member it
// no longer has (place_argument, place_idle_seconds); empty when it names none.
const goneMemberNote = "the box config members place_argument and place_idle_seconds are gone and do nothing: a derived place is reached through a session of its own"

// namesGoneMember says the config names place_argument or place_idle_seconds.
func (c boxConfig) namesGoneMember() bool {
	return c.GonePlaceArgument != nil || c.GonePlaceIdleSeconds != nil
}
