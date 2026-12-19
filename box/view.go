package box

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// errViewOnly is the error of a write or a removal once the place is
// attached: the relayed tools write inside the place themselves, so the
// view writes nothing.
var errViewOnly = fmt.Errorf("the tools act in the place, not through this view: %w", errors.ErrUnsupported)

// view is the session's workspace, the one offer serves the place's files
// and process methods from. Before a place is attached, and after it is
// detached, every method fails with errNoPlace, or, where a method has no
// error, answers the zero value. After attach, reads and process starts go
// to the place's offering through the attached remote. Writes and removals
// are refused always, once attached. The view does not close the remote:
// the session owns it.
type view struct {
	mu       sync.Mutex
	r        *connect.Remote // the place's offering; nil while none is attached
	attached bool            // a place was attached once: a session makes one place

	// procs counts the processes started through the view (the offering's
	// process methods, and a unit's server) that have not been seen to end.
	procs atomic.Int64
}

var (
	_ workspace.Workspace = (*view)(nil)
	_ workspace.Starter   = (*view)(nil)
)

// newView is a view with no place attached.
func newView() *view { return &view{} }

// attach gives v the place's offering r. A second attach is an error, even
// after detach: a session makes one place.
func (v *view) attach(r *connect.Remote) error {
	if r == nil {
		return errors.New("box: no place's offering to attach")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.attached {
		return errors.New("box: a place is already attached to this session")
	}
	v.r, v.attached = r, true
	return nil
}

// detach takes the place's offering away: every method fails with errNoPlace
// again. It does not close the offering.
func (v *view) detach() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.r = nil
}

// remote is the attached offering, or errNoPlace.
func (v *view) remote() (*connect.Remote, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.r == nil {
		return nil, errNoPlace
	}
	return v.r, nil
}

// Root is the place's working directory, or "" before a place is attached.
func (v *view) Root() string {
	r, err := v.remote()
	if err != nil {
		return ""
	}
	return r.Descriptor().Root
}

// FS reads the place's files. It is a view over the attached offering's
// files, read at each call, so a file system handed out before the place
// was attached works once it is.
func (v *view) FS() fs.FS { return viewFS{v: v} }

// WriteFile is errNoPlace before attach, and errViewOnly after it: the
// tools write inside the place.
func (v *view) WriteFile(context.Context, string, []byte, fs.FileMode) error {
	if _, err := v.remote(); err != nil {
		return err
	}
	return errViewOnly
}

// Remove is errNoPlace before attach, and errViewOnly after it.
func (v *view) Remove(context.Context, string) error {
	if _, err := v.remote(); err != nil {
		return err
	}
	return errViewOnly
}

// Env is nil: a process the place starts gets the place's own environment,
// which this view does not hold.
func (v *view) Env() []string { return nil }

// Exec runs cmd to completion in the place, over the attached offering, or
// fails with errNoPlace.
func (v *view) Exec(ctx context.Context, cmd workspace.Command) (*workspace.Output, error) {
	r, err := v.remote()
	if err != nil {
		return nil, err
	}
	return r.Exec(ctx, cmd)
}

// Start starts cmd in the place, over the attached offering, or fails with
// errNoPlace.
func (v *view) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	r, err := v.remote()
	if err != nil {
		return nil, err
	}
	p, err := r.Start(ctx, cmd)
	if err != nil {
		return nil, err
	}
	return v.track(p), nil
}

// track counts p until its Wait returns, and returns it. Wait may be called any
// number of times and ends with the process (or with the connection it lives on),
// so the count never stays up for a process that is gone.
func (v *view) track(p workspace.Process) workspace.Process {
	v.procs.Add(1)
	go func() {
		_, _ = p.Wait()
		v.procs.Add(-1)
	}()
	return p
}

// Descriptor is the place's, or the zero descriptor before attach.
func (v *view) Descriptor() workspace.Descriptor {
	r, err := v.remote()
	if err != nil {
		return workspace.Descriptor{}
	}
	return r.Descriptor()
}

// Close closes nothing: the session owns the attached offering.
func (v *view) Close() error { return nil }

// viewFS is the view's files: each method reads the attached offering's
// files, or fails with errNoPlace (as a path error) before attach.
type viewFS struct{ v *view }

var (
	_ fs.StatFS     = viewFS{}
	_ fs.ReadDirFS  = viewFS{}
	_ fs.ReadFileFS = viewFS{}
	_ fs.ReadLinkFS = viewFS{}
)

// files is the attached offering's files, or errNoPlace.
func (f viewFS) files() (fs.FS, error) {
	r, err := f.v.remote()
	if err != nil {
		return nil, err
	}
	return r.FS(), nil
}

// Open opens name in the place's files.
func (f viewFS) Open(name string) (fs.File, error) {
	src, err := f.files()
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return src.Open(name)
}

// Stat stats name in the place's files.
func (f viewFS) Stat(name string) (fs.FileInfo, error) {
	src, err := f.files()
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	return fs.Stat(src, name)
}

// Lstat stats name in the place's files, not following a link.
func (f viewFS) Lstat(name string) (fs.FileInfo, error) {
	src, err := f.files()
	if err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: err}
	}
	return fs.Lstat(src, name)
}

// ReadDir lists name in the place's files.
func (f viewFS) ReadDir(name string) ([]fs.DirEntry, error) {
	src, err := f.files()
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	return fs.ReadDir(src, name)
}

// ReadFile reads name in the place's files.
func (f viewFS) ReadFile(name string) ([]byte, error) {
	src, err := f.files()
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return fs.ReadFile(src, name)
}

// ReadLink reads the link name in the place's files. The place's files
// implement it; a file system that does not would answer with
// errors.ErrUnsupported (fs.ReadLink), which is what a caller must ask about.
func (f viewFS) ReadLink(name string) (string, error) {
	src, err := f.files()
	if err != nil {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: err}
	}
	return fs.ReadLink(src, name)
}

// place is a session's place as its two halves: the executor of the relayed
// tools (lazy) and the workspace the files and processes come from (view).
// attach gives both the place's offering from one remote, and detach takes
// both away.
type place struct {
	l *lazy
	v *view
}

// newPlace pairs the executor and the view of a session.
func newPlace(l *lazy, v *view) *place { return &place{l: l, v: v} }

// attach gives both halves r. Each refuses a second attach; when the view
// is attached and the executor is not, the view is detached again, so that
// a failure leaves neither attached.
func (p *place) attach(r *connect.Remote) error {
	if err := p.v.attach(r); err != nil {
		return err
	}
	if err := p.l.attach(r); err != nil {
		p.v.detach()
		return err
	}
	return nil
}

// detach takes the place away from both halves.
func (p *place) detach() {
	p.l.detach()
	p.v.detach()
}
