package command

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/place"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// Serve is the serve command: it parses its flags and serves the directory
// over standard input and output until the client hangs up or ctx ends. It
// returns the exit status: 0 for success, 1 for a failure to serve and 2
// for a usage error.
func Serve(ctx context.Context, args []string, std Stdio, o Options) int {
	name := o.name() + " serve"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(std.Err)
	dir := fs.String("dir", ".", "the directory the tools act in")
	processes := fs.Bool("processes", false, "serve the process methods, so that a client may start a process")
	maxRead := fs.Int64("max-read", 0, "the most bytes of a file that read scans, edit rewrites and bash's analyzer reads (0 is the tools' default); a call's output is bounded separately")
	placeFile := fs.String("place", "", "a JSON file of the made part of the place statement (the place's isolation, network, files, secrets, limits and made notes or ecosystems); the server serves it, and a made part that is not valid is refused")
	observe := fs.Bool("observe", false, "add the place's declared ecosystems (for a local directory) and the toolchains on its path to the statement the server serves")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(std.Err, "%s: unexpected argument %q\n", name, fs.Arg(0))
		return 2
	}
	if *maxRead < 0 {
		fmt.Fprintf(std.Err, "%s: --max-read %d is negative\n", name, *maxRead)
		return 2
	}
	var made *workspace.Place
	if *placeFile != "" {
		if in, err := within(*placeFile, *dir); err != nil || in {
			if err == nil {
				err = errors.New("the made part must be outside the served directory, where the tools cannot rewrite it")
			}
			fmt.Fprintf(std.Err, "%s: --place %s: %v\n", name, *placeFile, err)
			return 2
		}
		p, err := loadPlace(*placeFile)
		if err != nil {
			fmt.Fprintf(std.Err, "%s: --place %s: %v\n", name, *placeFile, err)
			return 2
		}
		made = p
	}
	// The same framing as sdk.StdioTransport, over the streams given. Its
	// writer is not closed with the connection, so standard output stays
	// open for the process's end.
	t := &sdk.IOTransport{Reader: io.NopCloser(std.In), Writer: nopCloser{std.Out}}
	if err := serveDir(ctx, t, *dir, o, serveOptions{processes: *processes, maxRead: *maxRead, place: made, observe: *observe}); err != nil {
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
func serveDir(ctx context.Context, t sdk.Transport, dir string, o Options, so serveOptions) error {
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		return err
	}
	files := tools.NewFiles(ws)
	sets, err := o.sets(ws, files)
	if err != nil {
		return errors.Join(err, ws.Close())
	}
	env := toolset.Env{Workspace: ws, Files: files, MaxReadBytes: so.maxRead}
	srv, err := offer.NewServer(offer.ServeOptions{
		Name:         defaultName,
		Version:      o.version(),
		Descriptor:   ws.Descriptor(),
		Done:         ctx.Done(),
		MaxReadBytes: so.maxRead,
		Processes:    so.processes,
		Place:        so.place,
		Observe:      so.observe,
	}, env, sets...)
	if err != nil {
		return errors.Join(err, ws.Close())
	}
	return errors.Join(srv.Run(ctx, t), srv.Close(), ws.Close())
}
