package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// ErrOutside is what a path that leaves the workspace gets, whether it
// names another directory outright, climbs out with "..", or goes out
// through a symbolic link.
var ErrOutside = workspace.ErrOutside

// Files is the file tools' view of a workspace.Workspace: the paths the
// model writes, absolute or relative to the workspace's root, turned
// into the workspace's names, and the lock that keeps a write from
// landing between another's read and write. The workspace does the
// rest, so the same tools act on this machine's directory
// (workspace.Local), a container or a remote runtime alike.
//
// bash is not confined by it: a shell can reach anything the
// workspace's processes can. That is the policy's to decide.
//
// A session makes one Files for its workspace, and every tool that
// writes shares it, so the lock is one lock.
type Files struct {
	ws   workspace.Workspace
	dir  string // the root as the model sees it
	real string // the root with its links resolved, when the workspace can tell
	// follow are the directories a link in the workspace may lead into
	// and be followed (a workspace.Local's FollowLinks), cleaned.
	follow []string
	// rootFS, when set, makes this a reader of one of the workspace's
	// read roots (forRead): dir is the root, rootFS its files, and
	// nothing through it writes.
	rootFS fs.FS
	// writes is held across each write, and across an edit's read and
	// write, so two calls running at once (sub-agents in one batch, or
	// parallel calls of one agent) cannot lose an edit to a write
	// based on an older read.
	writes sync.Mutex
	// stamp names the field the harness sets on an allowed call (WithStamp).
	stamp stampField
}

// NewFiles is the tools' view of ws. The workspace stays its owner's to
// close. opts configure it (WithStamp); every tool built over it shares
// them.
func NewFiles(ws workspace.Workspace, opts ...FilesOption) *Files {
	f := &Files{ws: ws, dir: filepath.Clean(ws.Root()), stamp: stampField{field: stampArg, desc: defaultStampDesc}}
	for _, o := range opts {
		o(f)
	}
	if r, ok := ws.(interface{ Real() string }); ok {
		f.real = r.Real()
	}
	if l, ok := ws.(interface{ FollowLinks() []string }); ok {
		for _, d := range l.FollowLinks() {
			if filepath.IsAbs(d) {
				f.follow = append(f.follow, filepath.Clean(d))
			}
		}
	}
	return f
}

// readRoot is the read root of the workspace that path, absolute and
// outside the workspace, names, and path's name relative to it; ok is
// false for any other path. It checks the name alone: the root's FS
// refuses a ".." or a link that leaves it.
func (w *Files) readRoot(path string) (root, rel string, ok bool) {
	if !filepath.IsAbs(path) {
		return "", "", false
	}
	if _, in := normalizePath(w.dir, w.real, path); in {
		return "", "", false
	}
	return underRoot(workspace.ReadRootsOf(w.ws), path)
}

// underRoot is the one of roots that path, absolute, is in, and its
// name relative to it.
func underRoot(roots []string, path string) (root, rel string, ok bool) {
	path = filepath.Clean(path)
	for _, r := range roots {
		if !filepath.IsAbs(r) {
			continue
		}
		r = filepath.Clean(r)
		if x, err := filepath.Rel(r, path); err == nil && local(x) {
			return r, x, true
		}
	}
	return "", "", false
}

// forRead is the Files a read of path goes through: w itself, unless
// path is absolute, outside the workspace and inside one of its read
// roots (workspace.ReadRooted), and then a reader of that root alone,
// whose names are relative to the root and which writes nothing. Only
// the reading tools (read, grep, glob, ls) take it; every write, and
// every exported method, keeps to the workspace.
func (w *Files) forRead(path string) (*Files, error) {
	root, _, ok := w.readRoot(path)
	if !ok {
		return w, nil
	}
	rr, ok := w.ws.(workspace.ReadRooted)
	if !ok {
		return w, nil
	}
	fsys, err := rr.ReadRootFS(root)
	if err != nil {
		return nil, wrap(path, err)
	}
	return &Files{ws: w.ws, dir: root, rootFS: fsys}, nil
}

// shown is rel, a name w's methods take, as the reading tools print
// it: as it is in the workspace, the absolute path under a read root,
// so the model can read it again by the name it was shown.
func (w *Files) shown(rel string) string {
	if w.rootFS == nil {
		return rel
	}
	return filepath.Join(w.dir, filepath.FromSlash(rel))
}

// fsys is the file system w's names are in.
func (w *Files) fsys() fs.FS {
	if w.rootFS != nil {
		return w.rootFS
	}
	return w.ws.FS()
}

// Workspace is the workspace the files are in.
func (w *Files) Workspace() workspace.Workspace { return w.ws }

// Dir is the workspace's root, as the model sees it.
func (w *Files) Dir() string { return w.dir }

// Rel turns a path the model gave, absolute or relative to the
// workspace, into a name relative to its root, cleaned. A path that
// names somewhere else is ErrOutside. It checks the name alone; the
// Root's own checks catch a link that leaves.
func (w *Files) Rel(path string) (string, error) {
	rel, ok := normalizePath(w.dir, w.real, path)
	if path == "" {
		return "", errors.New("path is required")
	}
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrOutside, path)
	}
	return rel, nil
}

// Resolve is the name, relative to the workspace's root, that path
// leads to with every link on its way followed, read through the
// workspace's file system, as the policy's checks follow them. A path
// or a link that leads out of the workspace is ErrOutside, a link into
// a directory the workspace follows links into among them, so what an
// extension offers by it stays in the workspace proper; a workspace
// whose file system cannot read links, or a chain of links too long to
// follow, is ErrLinksUnknown, so a caller that must know where a name
// leads fails toward refusing. A name that does not exist is judged by
// where its directory leads. An extension that offers a project's
// files through a tool other than the file tools (a harness's skill tool, say) uses it
// to keep a link from reaching past what it offers.
func (w *Files) Resolve(path string) (string, error) {
	rel, err := w.Rel(path)
	if err != nil {
		return "", err
	}
	real, r := w.view().resolve(rel)
	switch r {
	case outside, followed:
		return "", fmt.Errorf("%w: %s", ErrOutside, path)
	case unknown:
		return "", fmt.Errorf("%w: %s", ErrLinksUnknown, path)
	}
	return filepath.Clean(real), nil
}

// ErrLinksUnknown is Resolve's error where the workspace cannot say
// where a link leads.
var ErrLinksUnknown = errors.New("the workspace cannot say where its links lead")

// normalizePath turns path, absolute or relative to dir, into a cleaned
// name relative to dir ("." for dir itself), without touching the file
// system: ./x, a/../x and the absolute path of x all come out as x. ok
// is false for a path that is empty or names somewhere outside dir.
// real, when not empty, is dir with its links resolved, which an
// absolute path may be spelled in.
func normalizePath(dir, real, path string) (rel string, ok bool) {
	if path == "" {
		return "", false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	path = filepath.Clean(path)
	for _, base := range []string{dir, real} {
		if base == "" {
			continue
		}
		if r, err := filepath.Rel(base, path); err == nil && local(r) {
			return r, true
		}
	}
	return "", false
}

func local(rel string) bool {
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// wrap names the path the model wrote in an error the workspace raised
// for a name that leaves, so the model reads the same words for every
// way out.
func wrap(path string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrOutside) || strings.Contains(err.Error(), "path escapes from parent") {
		return fmt.Errorf("%w: %s", ErrOutside, path)
	}
	return err
}

// ReadFile, WriteFile, Update, Stat and ReadDir are for an extension's
// tools: each takes a path as the model wrote it, absolute or relative
// to the workspace, and goes through the workspace, so a name that
// leaves is ErrOutside, as it is for these file tools. None blocks on a FIFO
// or a device, and the writes take the lock the write and edit tools hold,
// so a write of one tool does not land between another's read and
// write.

// ReadFile reads a regular file no larger than max bytes; zero or less
// is DefaultMaxRead.
func (w *Files) ReadFile(path string, max int64) ([]byte, error) {
	if max <= 0 {
		max = DefaultMaxRead
	}
	return w.readFileMax(path, max)
}

// WriteFile writes data to a regular file, creating it and the
// directories above it, and returns its name relative to the workspace.
func (w *Files) WriteFile(path string, data []byte) (string, error) {
	w.writes.Lock()
	defer w.writes.Unlock()
	return w.writeFile(path, data, true)
}

// Update reads a regular file no larger than max bytes (zero or less is
// DefaultMaxRead), and writes what fn makes of its content, holding the
// write lock across both, as the edit tool does. An error from fn
// leaves the file as it was. It returns the file's name relative to the
// workspace.
func (w *Files) Update(path string, max int64, fn func(old []byte) ([]byte, error)) (string, error) {
	if max <= 0 {
		max = DefaultMaxRead
	}
	w.writes.Lock()
	defer w.writes.Unlock()
	old, err := w.readFileMax(path, max)
	if err != nil {
		return "", err
	}
	data, err := fn(old)
	if err != nil {
		return "", err
	}
	return w.writeFile(path, data, false)
}

// Stat describes a file, following a link only while it stays inside.
func (w *Files) Stat(path string) (fs.FileInfo, error) {
	rel, err := w.Rel(path)
	if err != nil {
		return nil, err
	}
	fi, err := w.stat(rel)
	return fi, wrap(path, err)
}

// ReadDir lists a directory, in the order the system gives.
func (w *Files) ReadDir(path string) ([]fs.DirEntry, error) {
	rel, err := w.Rel(path)
	if err != nil {
		return nil, err
	}
	entries, err := w.readDir(rel)
	return entries, wrap(path, err)
}

// openRegular opens a file for reading and says how big it is. A
// directory, a FIFO or a device is an error: opening a FIFO blocks, and
// nothing a file tool does with one is useful.
func (w *Files) openRegular(path string) (f fs.File, rel string, size int64, err error) {
	rel, err = w.Rel(path)
	if err != nil {
		if _, _, ok := w.readRoot(path); ok && w.rootFS == nil {
			return nil, "", 0, fmt.Errorf("%w: %s is in a read root; only read, grep, glob and ls reach it", ErrOutside, path)
		}
		return nil, "", 0, err
	}
	file, err := w.open(rel)
	if err != nil {
		return nil, "", 0, wrap(path, err)
	}
	fi, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, "", 0, err
	}
	if !fi.Mode().IsRegular() {
		file.Close()
		return nil, "", 0, fmt.Errorf("%s is not a regular file", rel)
	}
	return file, rel, fi.Size(), nil
}

// readFileMax reads a whole file no larger than max bytes.
func (w *Files) readFileMax(path string, max int64) ([]byte, error) {
	f, _, size, err := w.openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if size > max {
		return nil, fmt.Errorf("%s is %d bytes, over the %d-byte limit for this tool", path, size, max)
	}
	return io.ReadAll(io.LimitReader(f, max+1))
}

func (w *Files) writeFile(path string, data []byte, _ bool) (string, error) {
	if w.rootFS != nil {
		return "", fmt.Errorf("%w: %s is in a read root, which is never written", ErrOutside, path)
	}
	rel, err := w.Rel(path)
	if err != nil {
		if _, _, ok := w.readRoot(path); ok {
			return "", fmt.Errorf("%w: %s is in a read root, which may be read and never written", ErrOutside, path)
		}
		return "", err
	}
	// The workspace creates the directories above the file, and refuses
	// a FIFO or a device without blocking on it, which would otherwise
	// hang the write and the lock with it. An edit's file exists, so the
	// directories are there already.
	if err := w.ws.WriteFile(context.Background(), name(rel), data, 0o644); err != nil {
		return "", wrap(path, err)
	}
	return rel, nil
}

// name is a workspace-relative path as the workspace's FS names it.
func name(rel string) string { return filepath.ToSlash(rel) }

func (w *Files) stat(rel string) (fs.FileInfo, error) { return fs.Stat(w.fsys(), name(rel)) }

// readDir lists a directory; the workspace opens it as one, without
// blocking, so a FIFO or a device in its place is an error at once.
func (w *Files) readDir(rel string) ([]fs.DirEntry, error) { return fs.ReadDir(w.fsys(), name(rel)) }

// open opens a name for reading without blocking: a FIFO would
// otherwise wait for a writer that never comes. The caller checks what
// it opened is a regular file.
func (w *Files) open(rel string) (fs.File, error) { return w.fsys().Open(name(rel)) }
