package main

// The box command: workspace-mcp box serves a box (package box) over MCP on
// standard input and output. Each session the box serves makes one place over
// the location, through agentworkspace's docker maker, and the place's own
// workspace-mcp serve is run in it, so the session's tools act in the place.
//
// The network is none in this version, and the box sets no place proxy and no
// ecosystems: a box with ecosystems or a network is left for a later part.

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/checkout"
	"github.com/ChristopherDavenport/toolbundle"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/box"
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
func exportBoxSkill(args []string, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "workspace-mcp box export-skill: want one directory, DIR")
		return 2
	}
	dir := args[0]
	info, err := os.Stat(dir)
	if err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box export-skill: %v\n", err)
		return 2
	}
	if !info.IsDir() {
		fmt.Fprintf(stderr, "workspace-mcp box export-skill: %s is not a directory\n", dir)
		return 2
	}
	sub := filepath.Join(dir, exportSkillName)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box export-skill: %v\n", err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(sub, "SKILL.md"), []byte(boxSkill), 0o644); err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box export-skill: %v\n", err)
		return 1
	}
	return 0
}

// boxCommand is the box command as a command of the bundle, which runs it with
// the words after its name. It is served over standard input and output until
// the client hangs up or its context ends, as serve is.
func boxCommand() toolbundle.Command {
	return toolbundle.Command{
		Name: "box",
		Run: func(ctx context.Context, p toolbundle.Program, args []string) int {
			return serveBox(ctx, args, p.Stdin, p.Stdout, p.Stderr)
		},
	}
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
	} `json:"allow,omitempty"`
}

// boxFlags are the box command's flags that the options take.
type boxFlags struct {
	dir             string // the location, absolute and clean
	maxRead         int64  // the read limit asked of each place's offering; 0 is the default
	allowRW         bool
	allowPersistent bool
}

// loadBoxConfig reads the config at path: one JSON object, with no unknown
// field and no data after it, and with the image named.
func loadBoxConfig(path string) (boxConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return boxConfig{}, err
	}
	defer f.Close()
	var cfg boxConfig
	dec := json.NewDecoder(f)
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
	return cfg, nil
}

// boxOptions are the box's options for cfg, the flags f and the maker m. Each
// place is made over f.dir from cfg's image and limits. Its offering is this
// binary, mounted in the place, which serves the place's own directory: the
// directory the maker starts the place in, which is the descriptor's root.
// Offer omits --max-read when the read limit is zero.
func boxOptions(cfg boxConfig, f boxFlags, m *checkout.DockerMaker) (box.Options, error) {
	maxRead := f.maxRead
	return box.Options{
		Name:    "workspace-mcp",
		Version: version(),
		Maker:   m,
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
		},
		Allow: box.Allow{
			RW:         cfg.Allow.RW || f.allowRW,
			Persistent: cfg.Allow.Persistent || f.allowPersistent,
		},
		Offer: func(made workspace.Made) []string {
			argv := []string{offeringPath, "serve", "--dir", made.Descriptor.Root, "--processes", "--observe"}
			if maxRead > 0 {
				argv = append(argv, "--max-read", strconv.FormatInt(maxRead, 10))
			}
			return argv
		},
		Sets:         []toolset.Builder{toolset.Standard()},
		MaxReadBytes: maxRead,
	}, nil
}

// serveBox is the box command: it parses its flags, makes the docker maker
// and serves the box over standard input and output until the client hangs up
// or ctx ends. It returns the exit status: 0 for success, 1 for a failure to
// serve and 2 for a usage error.
func serveBox(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "export-skill" {
		return exportBoxSkill(args[1:], stderr)
	}
	fs := flag.NewFlagSet("workspace-mcp box", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "the location the box's places are made over")
	config := fs.String("config", "", "a JSON file with the place's image (required), runtime, limits, state and lock directories, and what a session may choose")
	maxRead := fs.Int64("max-read", 0, "the most bytes of a file that read scans, edit rewrites and bash's analyzer reads in a place (0 is the tools' default)")
	allowRW := fs.Bool("allow-rw", false, "let a session's make choose mode rw, which the maker may refuse")
	allowPersistent := fs.Bool("allow-persistent", false, "let a session's make choose a persistent place")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "workspace-mcp box: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *maxRead < 0 {
		fmt.Fprintf(stderr, "workspace-mcp box: --max-read %d is negative\n", *maxRead)
		return 2
	}
	abs, err := filepath.Abs(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box: --dir %s: %v\n", *dir, err)
		return 2
	}
	if *config == "" {
		fmt.Fprintln(stderr, "workspace-mcp box: --config is required: the place's image is named there")
		return 2
	}
	cfg, err := loadBoxConfig(*config)
	if err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box: --config %s: %v\n", *config, err)
		return 2
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box: %v\n", err)
		return 1
	}
	m, err := checkout.NewDocker(checkout.DockerOptions{
		StateDir: cfg.StateDir,
		LockDir:  cfg.LockDir,
		Runtime:  workspace.Runtime(cfg.Runtime),
		Offering: self,
	})
	if err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box: %v\n", err)
		return 1
	}
	opts, err := boxOptions(cfg, boxFlags{dir: abs, maxRead: *maxRead, allowRW: *allowRW, allowPersistent: *allowPersistent}, m)
	if err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box: %v\n", err)
		return 2
	}
	srv, err := box.NewServer(opts)
	if err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box: %v\n", err)
		return 1
	}
	// The same framing as sdk.StdioTransport, over the streams given, as serve
	// uses. Its writer is not closed with the connection.
	t := &sdk.IOTransport{Reader: io.NopCloser(stdin), Writer: nopCloser{stdout}}
	ss, err := srv.Connect(ctx, t)
	if err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box: %v\n", errors.Join(err, srv.Close()))
		return 1
	}
	// The session's end, or the context's: either way Close ends the session
	// that is still open, and waits until its place is settled.
	ended := make(chan struct{})
	go func() {
		_ = ss.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-ctx.Done():
	}
	if err := srv.Close(); err != nil {
		fmt.Fprintf(stderr, "workspace-mcp box: %v\n", err)
		return 1
	}
	return 0
}
