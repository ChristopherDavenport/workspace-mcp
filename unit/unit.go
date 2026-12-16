// Package unit runs MCP servers as units: each in containers of its own, made
// from an image on the docker host, with nothing of the place the tools act in
// and no route to another unit. A unit's secrets are given to the one docker
// process that makes its container and to nothing else, and what it writes is
// read through a filter that replaces them.
//
// A Set checks its units when it is made and makes nothing then. A unit's
// container.Starter is made at its first start and kept; a container is made
// for each process, and ends with it. The caller closes the Set.
//
// The package imports agentworkspace and its container package, so a program
// that links it links the docker code. package box does not import it: a box
// takes its units through an interface (box.Units).
package unit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/ChristopherDavenport/agentredact/secrets"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// The limits a unit takes for each field of Unit.Limits it leaves zero.
const (
	DefaultCPUs        = 1.0
	DefaultMemoryBytes = int64(1) << 30
	DefaultPIDs        = int64(256)
)

const (
	// workDir is where a unit's process starts, a tmpfs.
	workDir = "/tmp"
	// homeDir is the unit's HOME, a tmpfs of its own.
	homeDir = "/home/unit"
	// checkName stands for a container's name where a unit's Config is checked
	// before any container is made: the starter names each container itself.
	checkName = "workspace-unit"
)

// variableName is a name an environment variable may have.
var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Unit is one MCP server to run in containers of its own.
type Unit struct {
	// Name is what the server is called (workspace.ValidServerName), and
	// Description says what it is for.
	Name, Description string
	// Image is the image its containers are made from. It is on the docker
	// host already: nothing is pulled.
	Image string
	// Command is the program and the words after it. A bare name is looked up
	// on the PATH of the unit's environment, the image's among it.
	Command []string
	// Env is variables that are not secret, over the image's.
	Env map[string]string
	// Secrets are the values, by variable name, as the caller read them. A
	// unit with secrets needs Hosts, and may not have the host "*".
	Secrets map[string]string
	// Hosts are the hosts the unit may reach, through the egress proxy
	// (container.Network). None is no network at all.
	Hosts []string
	// Runtime is the isolation runtime. Empty is runsc, as the maker's default.
	Runtime container.Runtime
	// RuntimeName is docker's runtime name when it is not Runtime's own.
	RuntimeName string
	// User is the uid:gid the unit runs as. Empty is this process's, which is
	// refused when it is root.
	User string
	// Limits are the unit's resource limits. A zero field takes its default
	// (DefaultCPUs, DefaultMemoryBytes, DefaultPIDs).
	Limits container.Limits
}

// Options are what every unit of a Set is made with.
type Options struct {
	// Proxy is the egress sidecar of a unit with Hosts. It is required when a
	// unit has them.
	Proxy *container.ProxySidecar
	// LockDir holds the containers' locks. Empty is container.DefaultLockDir.
	LockDir string
	// Labels are docker labels every unit's container carries.
	Labels map[string]string
	// Docker runs the docker commands. nil is the CLI; a test gives a fake.
	// A unit with secrets needs a container.EnvDocker.
	Docker container.Docker
}

// Set is a set of units. It is a workspace.ServerProvider of them, and it says
// each one's place statement and the digest of their declaration. It is safe
// for concurrent use.
type Set struct {
	o     Options
	units []*unit // sorted by name
	named map[string]*unit

	// base ends the making of a starter when Close is called, so that a docker
	// that does not answer does not hold Close up.
	base context.Context
	stop context.CancelFunc

	mu     sync.Mutex
	closed bool
}

var _ workspace.ServerProvider = (*Set)(nil)

// unit is a Unit checked, with the Config of its containers (without the
// image's environment, which is read when the starter is made).
type unit struct {
	name, description string
	command           []string
	env               map[string]string
	secrets           map[string]string
	config            container.Config
	// digest is what of the unit the set's digest covers, except the values of
	// its secrets, which are not here.
	digest canonical

	mu      sync.Mutex // held while the starter is made
	starter *container.Starter
	offer   *workspace.Offering
}

// New checks units and returns their Set. It makes nothing: no container, no
// image lookup and no docker command. It refuses a name that is not
// workspace.ValidServerName or is given twice; a command that is empty; a
// variable name that is not one, or one given both in Env and in Secrets; a
// secret whose value is empty; a secret with no Hosts, or with the host "*";
// Hosts with no Options.Proxy; a user that is root; and a Config that
// container.Config.Validate refuses. Its errors name a unit and a variable,
// never a value.
func New(units []Unit, o Options) (*Set, error) {
	o.Labels = maps.Clone(o.Labels)
	s := &Set{o: o, named: map[string]*unit{}}
	for _, u := range units {
		if !workspace.ValidServerName(u.Name) {
			return nil, fmt.Errorf("unit: name %q: want 1 to 32 lowercase letters, digits and inner hyphens", u.Name)
		}
		if s.named[u.Name] != nil {
			return nil, fmt.Errorf("unit: %q is given twice", u.Name)
		}
		built, err := build(u, o)
		if err != nil {
			return nil, fmt.Errorf("unit %q: %w", u.Name, err)
		}
		s.named[u.Name] = built
		s.units = append(s.units, built)
	}
	slices.SortFunc(s.units, func(a, b *unit) int { return strings.Compare(a.name, b.name) })
	s.base, s.stop = context.WithCancel(context.Background())
	return s, nil
}

// build checks u and makes the Config of its containers.
func build(u Unit, o Options) (*unit, error) {
	if len(u.Command) == 0 || u.Command[0] == "" {
		return nil, errors.New("no command")
	}
	for _, name := range slices.Sorted(maps.Keys(u.Env)) {
		if !variableName.MatchString(name) {
			return nil, fmt.Errorf("env %q is not a variable name", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(u.Secrets)) {
		switch {
		case !variableName.MatchString(name):
			// The name is not said: it may be a value given by mistake.
			return nil, errors.New("a secret's name is not a variable name")
		case u.Secrets[name] == "":
			return nil, fmt.Errorf("secret %s is empty", name)
		}
		if _, ok := u.Env[name]; ok {
			return nil, fmt.Errorf("%s is given both as env and as a secret", name)
		}
	}
	if len(u.Secrets) > 0 {
		switch {
		case len(u.Hosts) == 0:
			return nil, errors.New("it has a secret and no network: it could use the secret for nothing")
		case slices.Contains(u.Hosts, "*"):
			return nil, errors.New(`it has a secret and the host "*": the secret could be sent anywhere; name the hosts`)
		}
	}
	if len(u.Hosts) > 0 && o.Proxy == nil {
		return nil, errors.New("it has hosts, which need Options.Proxy")
	}
	user := u.User
	if user == "" {
		if os.Getuid() == 0 {
			return nil, errors.New("a unit cannot run as root, which this process is: give it a user")
		}
		user = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	}
	runtime := u.Runtime
	if runtime == "" {
		runtime = container.RuntimeRunsc
	}
	limits := u.Limits
	if limits.CPUs == 0 {
		limits.CPUs = DefaultCPUs
	}
	if limits.MemoryBytes == 0 {
		limits.MemoryBytes = DefaultMemoryBytes
	}
	if limits.PIDs == 0 {
		limits.PIDs = DefaultPIDs
	}
	hosts := slices.Clone(u.Hosts)
	names := slices.Sorted(maps.Keys(u.Secrets))
	cfg := container.Config{
		Image:       u.Image,
		Runtime:     runtime,
		RuntimeName: u.RuntimeName,
		User:        user,
		Name:        checkName,
		WorkDir:     workDir,
		Env:         environment(nil, u.Env, false),
		SecretEnv:   names,
		Tmpfs:       []container.Tmpfs{{Path: workDir}, {Path: homeDir}},
		Network:     container.Network{Mode: container.NetworkNone},
		Limits:      limits,
		Labels:      o.Labels,
	}
	if len(hosts) > 0 {
		proxy := *o.Proxy
		cfg.Network = container.Network{Mode: container.NetworkAllow, Hosts: hosts}
		cfg.Proxy = &proxy
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &unit{
		name:        u.Name,
		description: u.Description,
		command:     slices.Clone(u.Command),
		env:         maps.Clone(u.Env),
		secrets:     maps.Clone(u.Secrets),
		config:      cfg,
		digest: canonical{
			Name: u.Name, Description: u.Description, Image: u.Image,
			Command: append([]string{}, u.Command...), Env: pairs(u.Env),
			Secrets: append([]string{}, names...), Hosts: append([]string{}, hosts...),
			Runtime: string(runtime), RuntimeName: u.RuntimeName, User: user,
			CPUs: limits.CPUs, MemoryBytes: limits.MemoryBytes, PIDs: limits.PIDs,
		},
	}, nil
}

// proxyVariables are the variables the egress proxy sets in a unit with hosts,
// which the image's own environment may not set beside it.
var proxyVariables = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY"}

// environment is the environment a unit's containers are made with: the
// image's, HOME over it, and the unit's own over both, sorted by name. A
// proxied unit leaves out what the image says of a proxy.
func environment(image []string, own map[string]string, proxied bool) []string {
	env := map[string]string{}
	for _, kv := range image {
		name, value, _ := strings.Cut(kv, "=")
		if proxied && slices.Contains(proxyVariables, name) {
			continue
		}
		env[name] = value
	}
	env["HOME"] = homeDir
	maps.Copy(env, own)
	out := make([]string, 0, len(env))
	for _, name := range slices.Sorted(maps.Keys(env)) {
		out = append(out, name+"="+env[name])
	}
	return out
}

// Servers lists the units, by name. A unit with secrets says so.
func (s *Set) Servers(context.Context) ([]workspace.Server, error) {
	out := make([]workspace.Server, 0, len(s.units))
	for _, u := range s.units {
		out = append(out, workspace.Server{Name: u.name, Description: u.description, Secrets: len(u.secrets) > 0})
	}
	return out, nil
}

// StartServer starts the unit called name in a container of its own, which
// ends with the process, the end of ctx or Close. Its standard input and
// output carry the MCP stream and its standard error goes to stderr, both
// read through the secrets filter when it holds secrets. A name the set does
// not hold is workspace.ErrNoServer. A unit's first start reads its image's
// environment and makes its starter; a failure there is not kept, so a later
// start tries again (the image may have been pulled since).
func (s *Set) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	u := s.named[name]
	if u == nil {
		return nil, fmt.Errorf("server %q: %w", name, workspace.ErrNoServer)
	}
	offer, err := s.offering(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("unit %q: %w", name, err)
	}
	return offer.StartServer(ctx, name, stderr)
}

// offering is u's starter, offering u as a server, made once.
func (s *Set) offering(ctx context.Context, u *unit) (*workspace.Offering, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if s.isClosed() {
		return nil, fmt.Errorf("the set of units is closed: %w", fs.ErrClosed)
	}
	if u.offer != nil {
		return u.offer, nil
	}
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.base, cancel)()

	// The image is resolved to its content id once, and both the environment and
	// the containers are taken from that id: a tag moved in between would
	// otherwise give one image's environment to another's container.
	docker := s.o.Docker
	id, err := container.ImageDigest(mctx, docker, u.config.Image)
	if err != nil {
		// What docker says of an image it does not hold, as the starter reads it.
		if msg := err.Error(); strings.Contains(msg, "No such image") || strings.Contains(msg, "No such object") {
			return nil, fmt.Errorf("its image, which must be on the docker host already, as nothing is pulled: %w", err)
		}
		return nil, err
	}
	image, err := container.ImageEnv(mctx, docker, id)
	if err != nil {
		return nil, err
	}
	// What a command started in a container starter is given, as
	// agentworkspace v0.0.17's starter.go has it: not its whole environment.
	// Start puts the command's environment over Config.Env (processEnv), and
	// docker puts both over the image's own ENV. But the starter looks a bare
	// program name up on the PATH of Config.Env and the command's alone, not
	// the image's, so the image's environment is read and put in Config.Env,
	// the unit's own over it.
	cfg := u.config
	cfg.Image = id
	cfg.Env = environment(image, u.env, cfg.Network.Mode == container.NetworkAllow)
	var opts []container.Option
	if docker != nil {
		opts = append(opts, container.WithDocker(docker))
	}
	if s.o.LockDir != "" {
		opts = append(opts, container.WithLockDir(s.o.LockDir))
	}
	starter, err := container.NewStarter(mctx, cfg, opts...)
	if err != nil {
		return nil, err
	}
	// The secrets are the command's alone: the starter passes a variable
	// Config.SecretEnv names as -e NAME, with its value in the environment of
	// the docker create that takes it.
	var entries []string
	for _, name := range cfg.SecretEnv {
		entries = append(entries, name+"="+u.secrets[name])
	}
	offer, err := workspace.Offer(starter, []workspace.OfferedServer{{
		Server:  workspace.Server{Name: u.name, Description: u.description},
		Command: workspace.Command{Args: u.command, Env: entries},
		Secrets: cfg.SecretEnv,
	}}, workspace.WithOutputFilter(filter))
	if err != nil {
		starter.Close()
		return nil, err
	}
	u.starter, u.offer = starter, offer
	return offer, nil
}

// filter reads a secret-holding unit's standard output or standard error: each
// secret's value, in every spelling a JSON encoder writes it in, is replaced
// by "[REDACTED NAME]", a line at a time. It is a backstop: a value the server
// encodes otherwise passes.
func filter(_ string, values map[string]string, r io.Reader) io.Reader {
	return secrets.New(values).Reader(r, nil)
}

// Place is the made part of the place statement the unit called name is in:
// its isolation, its network, its files (the two tmpfs and no mount), its
// limits, the names of the secrets it holds, and the reach its starter's
// processes have. It needs no docker. It says false for a name the set does
// not hold.
func (s *Set) Place(name string) (workspace.Place, bool) {
	u := s.named[name]
	if u == nil {
		return workspace.Place{}, false
	}
	p := u.config.Place()
	// The reach is what container.Starter's Reach says, said here without one:
	// a process's container ends with it, and everything in it.
	p.Isolation.Reach = workspace.ReachAll
	if len(u.config.SecretEnv) > 0 {
		p.Secrets = &workspace.Secrets{Source: workspace.SourceMade, Names: slices.Clone(u.config.SecretEnv)}
	}
	return p, true
}

// canonical is one unit as the digest covers it. Its members are all present,
// in this order.
type canonical struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Image       string      `json:"image"`
	Command     []string    `json:"command"`
	Env         [][2]string `json:"env"`
	Secrets     []string    `json:"secrets"`
	Hosts       []string    `json:"hosts"`
	Runtime     string      `json:"runtime"`
	RuntimeName string      `json:"runtime_name"`
	User        string      `json:"user"`
	CPUs        float64     `json:"cpus"`
	MemoryBytes int64       `json:"memory_bytes"`
	PIDs        int64       `json:"pids"`
}

// pairs is the variables of m as [name, value] pairs sorted by name, never nil.
func pairs(m map[string]string) [][2]string {
	out := make([][2]string, 0, len(m))
	for _, name := range slices.Sorted(maps.Keys(m)) {
		out = append(out, [2]string{name, m[name]})
	}
	return out
}

// Digest is "sha256:" and the SHA-256, in lower-case hex, of the canonical
// form of the units' declaration, for handshake.Offering.ServersDigest. A
// client that trusted one declaration compares it with the next: it changes
// when what a unit runs or may reach does, or a unit is added or removed, and
// not with the order of the units or of their variables.
//
// It is a digest of the declaration, not of what runs. The image is as it is
// written, so a tag that was moved to another image does not change it; the
// image's own environment is not in it. The values of secrets are never in it,
// only their names.
//
// The canonical form is the JSON array of the units, sorted by name, as
// encoding/json's Marshal writes it, each an object of exactly these members
// in this order, each always present:
//
//	{"name":"","description":"","image":"","command":[],"env":[["NAME","value"]],
//	 "secrets":["NAME"],"hosts":[],"runtime":"","runtime_name":"","user":"",
//	 "cpus":1,"memory_bytes":1,"pids":1}
//
// command is the words in their order. env is a [name, value] pair for each
// variable, and secrets the names of the secrets, both sorted by name. hosts
// are in the order given. runtime, user and the limits are those the unit
// runs under, with the defaults filled in (a user left empty is this
// process's uid:gid). Every list is [] when it is empty.
//
// It is not the form of package handshake's ServersDigest, which says another
// kind of declaration, though both are SHA-256 over canonical JSON.
func (s *Set) Digest() string {
	list := make([]canonical, 0, len(s.units))
	for _, u := range s.units {
		list = append(list, u.digest)
	}
	// Strings, numbers and slices of them, the numbers finite (Validate):
	// Marshal cannot fail.
	b, err := json.Marshal(list)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *Set) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Close ends every unit's processes and their containers, and refuses another
// start. It returns what its starters' Close returns: a container that could
// not be removed is named there, and its lock file is kept for container.Sweep.
func (s *Set) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.stop()
	errs := make([]error, len(s.units))
	var wg sync.WaitGroup
	for i, u := range s.units {
		wg.Go(func() {
			u.mu.Lock()
			st := u.starter
			u.mu.Unlock()
			if st != nil {
				errs[i] = st.Close()
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
