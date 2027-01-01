package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/internal/redact"
)

// The MCP servers serve --servers declares: programs the served workspace
// starts for a client, which speaks MCP to each over the process methods.

// serverEntry is one server of the declaration file.
type serverEntry struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Command     string            `json:"command"`
	Args        []string          `json:"args"`
	Env         map[string]string `json:"env"`
	Secrets     []string          `json:"secrets"`
}

// loadServers reads the declaration at path for a server of dir: one JSON
// object, {"servers":[...]}, with no unknown field and nothing after it. The
// file says which programs run, so it must be outside dir, where the tools
// could rewrite it, and be a regular file, not a link, that this user owns
// and that no group or other may write. A name is one
// workspace.ValidServerName takes, given once, and a command is not empty.
func loadServers(path, dir string) ([]handshake.DeclaredServer, error) {
	if in, err := within(path, dir); err != nil {
		return nil, err
	} else if in {
		return nil, errors.New("the declaration must be outside the served directory, where the tools cannot rewrite it")
	}
	f, err := openOwn(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var file *struct {
		Servers []serverEntry `json:"servers"`
	}
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("not a servers declaration: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("not a servers declaration: data after the object")
	}
	if file == nil {
		return nil, errors.New("not a servers declaration: want an object")
	}
	seen := map[string]bool{}
	out := make([]handshake.DeclaredServer, 0, len(file.Servers))
	for _, s := range file.Servers {
		switch {
		case !workspace.ValidServerName(s.Name):
			return nil, fmt.Errorf("server name %q: want 1 to 32 lowercase letters, digits and inner hyphens", s.Name)
		case seen[s.Name]:
			return nil, fmt.Errorf("server %q is declared twice", s.Name)
		case s.Command == "":
			return nil, fmt.Errorf("server %q has no command", s.Name)
		}
		for name := range s.Env {
			if name == "" || strings.ContainsAny(name, "=\x00") {
				return nil, fmt.Errorf("server %q: env %q is not a variable name", s.Name, name)
			}
		}
		seen[s.Name] = true
		out = append(out, handshake.DeclaredServer{Name: s.Name, Description: s.Description, Command: s.Command, Args: s.Args, Env: s.Env, Secrets: s.Secrets})
	}
	return out, nil
}

// secretName is a variable's name as a shell takes one, which a secret's must
// be (agentworkspace's Offer).
var secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// serverSecrets reads from this process's environment the variables each server
// names as secrets, as "NAME=value", in the servers' order. Each is a
// variable's name, given once, that the server's env does not set: anything
// else is the error, of the declaration. One that is not set, or not to a value
// that can be redacted (redact.Env), is its server's alone: lacking has why, in
// the servers' order, and that server has no value. Neither names a value.
func serverSecrets(servers []handshake.DeclaredServer) (secrets [][]string, lacking []error, err error) {
	secrets, lacking = make([][]string, len(servers)), make([]error, len(servers))
	for i, s := range servers {
		for j, name := range s.Secrets {
			switch _, inEnv := s.Env[name]; {
			case !secretName.MatchString(name):
				return nil, nil, fmt.Errorf("server %q: secret %q is not a variable name", s.Name, name)
			case slices.Contains(s.Secrets[:j], name):
				return nil, nil, fmt.Errorf("server %q names the secret %s twice", s.Name, name)
			case inEnv:
				return nil, nil, fmt.Errorf("server %q: %s is a secret and is in env too", s.Name, name)
			}
		}
		env, err := redact.Env(s.Secrets, os.LookupEnv)
		if err != nil {
			lacking[i] = fmt.Errorf("server %q: secret %w", s.Name, err)
			continue
		}
		secrets[i] = env
	}
	return secrets, lacking, nil
}

// passedSecret refuses a variable that is a server's secret, which no command
// is given, and that --pass-env names, which every command is given.
func passedSecret(servers []handshake.DeclaredServer, passEnv []string) error {
	for _, s := range servers {
		for _, name := range s.Secrets {
			if slices.Contains(passEnv, name) {
				return fmt.Errorf("server %q: %s is its secret, which no command here is given, and --pass-env names it", s.Name, name)
			}
		}
	}
	return nil
}

// withoutSecrets is a copy of env with no variable that a server names as a
// secret, whatever the name looks like.
func withoutSecrets(env []string, servers []handshake.DeclaredServer) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.ContainsFunc(servers, func(s handshake.DeclaredServer) bool { return slices.Contains(s.Secrets, name) })
	})
}

// resolveCommands is the program each server's command names, in the servers'
// order: an absolute path, found once, before the tools can write anything, so
// that a program written later into an earlier PATH entry is not picked up.
// env is the environment the served workspace's processes start with. A
// relative path is refused, a bare name must be found, and neither the program's
// path nor the file it links to may lie inside dir.
func resolveCommands(servers []handshake.DeclaredServer, env []string, dir string) ([]string, error) {
	out := make([]string, len(servers))
	for i, s := range servers {
		path, err := resolveCommand(s, env, dir)
		if err != nil {
			return nil, fmt.Errorf("server %q: %w", s.Name, err)
		}
		out[i] = path
	}
	return out, nil
}

// resolveCommand is resolveCommands for one server. The path is made clean, so
// that the file checked is the file run, and its links are not followed, so
// that a program that goes by the name it is run as still sees its own.
func resolveCommand(s handshake.DeclaredServer, env []string, dir string) (string, error) {
	var path string
	switch {
	case filepath.IsAbs(s.Command):
		path = filepath.Clean(s.Command)
		if !executable(path) {
			return "", fmt.Errorf("command %s is not an executable file", path)
		}
	case strings.Contains(s.Command, "/"):
		return "", fmt.Errorf("command %q is a relative path, which would be looked up in the served directory, where the tools can write: give an absolute path or a bare name", s.Command)
	default:
		if value, ok := s.Env["PATH"]; ok {
			env = []string{"PATH=" + value}
		}
		found, ok := lookPath(s.Command, env)
		if !ok {
			return "", fmt.Errorf("command %q is not found in an absolute entry of its PATH", s.Command)
		}
		path = found
	}
	in, err := servedProgram(path, dir)
	if err != nil {
		return "", fmt.Errorf("command %s: %w", path, err)
	}
	if in {
		return "", fmt.Errorf("command %s is inside the served directory, or links into it, where the tools can rewrite it", path)
	}
	return path, nil
}

// lookPath finds a bare name as the workspace's processes would
// (agentworkspace's Local): the first executable file of that name in an
// absolute entry of the PATH of env, the last one env gives.
func lookPath(name string, env []string) (string, bool) {
	var list string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			list = v
		}
	}
	for _, d := range filepath.SplitList(list) {
		if !filepath.IsAbs(d) {
			continue
		}
		if path := filepath.Join(d, name); executable(path) {
			return path, true
		}
	}
	return "", false
}

// executable reports whether path is a regular file this process may execute.
func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && syscall.Access(path, 1 /* X_OK */) == nil
}

// servedProgram reports whether the program at path is one dir's tools could
// rewrite: within, and also where path's own directory, with its links
// resolved, puts it in dir, as a link in dir to a file outside it does when
// dir is reached by another name.
func servedProgram(path, dir string) (bool, error) {
	if in, err := within(path, dir); err != nil || in {
		return in, err
	}
	parent, err := resolve(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	d, err := resolve(dir)
	if err != nil {
		return false, err
	}
	return lies(filepath.Join(parent, filepath.Base(path)), d), nil
}

// openOwn opens the file at path to read it, refusing a link, a file that is
// not regular, one this user does not own, one that a group or others may
// write and one with another name besides (a hard link). The checks are made on
// the file that was opened, so what is read is what was checked.
func openOwn(path string) (*os.File, error) {
	// O_NONBLOCK so that opening a FIFO does not wait for a writer.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, errors.New("it is a link")
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil {
		err = checkOwn(info)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// checkOwn refuses a file that openOwn does not take.
func checkOwn(info fs.FileInfo) error {
	if !info.Mode().IsRegular() {
		return errors.New("it is not a regular file")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("its owner cannot be read on this system")
	}
	if int64(st.Uid) != int64(os.Geteuid()) {
		return fmt.Errorf("it is owned by user %d, not by this user", st.Uid)
	}
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("it is writable by group or others (mode %#o)", perm)
	}
	// Under its other name it may lie where the tools write, and no path says so.
	if n := uint64(st.Nlink); n > 1 {
		return fmt.Errorf("it has %d hard links, so it can be changed under another name; give it a file of its own: cp f f.new && mv f.new f", n)
	}
	return nil
}

// withServers is the served directory with the declared servers: the Local,
// whose methods it keeps, and a workspace.ServerProvider of them.
type withServers struct {
	*workspace.Local
	offering *redact.Offering // redacts a server's secrets and cleans its standard error
	lacking  map[string]error // the servers that cannot be given their secrets, and why
}

var (
	_ workspace.Starter        = withServers{}
	_ workspace.ServerProvider = withServers{}
)

// declare is local offering servers, each run in its directory with its
// environment and the server's variables and secrets over it. programs are what
// their commands name (resolveCommands), secrets their secrets' values and
// lacking why a server has none (serverSecrets), all in the servers' order. A
// server that lacks one is offered, and does not start.
func declare(local *workspace.Local, servers []handshake.DeclaredServer, programs []string, secrets [][]string, lacking []error) (withServers, error) {
	offered := make([]workspace.OfferedServer, len(servers))
	without := map[string]error{}
	for i, s := range servers {
		var env []string
		for _, name := range slices.Sorted(maps.Keys(s.Env)) {
			env = append(env, name+"="+s.Env[name])
		}
		env = append(env, secrets[i]...)
		offered[i] = workspace.OfferedServer{
			Server:  workspace.Server{Name: s.Name, Description: s.Description},
			Command: workspace.Command{Args: append([]string{programs[i]}, s.Args...), Env: env},
			Secrets: s.Secrets,
		}
		if lacking[i] != nil {
			// Offer wants a value for each name it is given.
			without[s.Name], offered[i].Secrets = lacking[i], nil
		}
	}
	offering, err := redact.Offer(local, offered)
	if err != nil {
		return withServers{}, err
	}
	return withServers{Local: local, offering: offering, lacking: without}, nil
}

func (w withServers) Servers(ctx context.Context) ([]workspace.Server, error) {
	list, err := w.offering.Servers(ctx)
	for i := range list {
		// A server that holds a secret when it runs is marked all the same.
		list[i].Secrets = list[i].Secrets || w.lacking[list[i].Name] != nil
	}
	return list, err
}

func (w withServers) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	if err := w.lacking[name]; err != nil {
		return nil, err
	}
	return w.offering.StartServer(ctx, name, stderr)
}

// Unwrap is the local directory, which place.Statement reads the declared
// ecosystems of.
func (w withServers) Unwrap() workspace.Workspace { return w.Local }
