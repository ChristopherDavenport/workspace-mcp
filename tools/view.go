package tools

import (
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// view is the workspace as the policy's checks read it. Paths are
// absolute in the workspace's own namespace, the one its processes see
// (Root, and Real for a workspace that can say where its root's links
// lead), and every look at a file goes through the workspace's FS, so
// a check of a command that runs in a container reads the container's
// files and not this machine's.
type view struct {
	dir, real string
	fsys      fs.FS
	// links is fsys when it can tell a link from what it leads to; nil
	// when it cannot, and then a check that must follow links cannot,
	// and fails toward asking.
	links fs.ReadLinkFS
	// follow are the directories outside the workspace a link in it may
	// lead into and be followed, absolute in its namespace: the
	// workspace's own list (a workspace.Local's FollowLinks), none for
	// a workspace that has none.
	follow []string
	// rooted is the workspace when it offers read roots (roots, its
	// ReadRoots), whose files a reading tool's claim reads to say what
	// a path under one touches; nil and none otherwise.
	rooted workspace.ReadRooted
	roots  []string
}

// view is w as the checks read it.
func (w *Files) view() view {
	v := view{dir: w.dir, real: w.real, fsys: w.ws.FS(), follow: w.follow}
	v.links, _ = v.fsys.(fs.ReadLinkFS)
	if r, ok := w.ws.(workspace.ReadRooted); ok {
		v.rooted, v.roots = r, r.ReadRoots()
	}
	return v
}

// reach is where a name's links lead.
type reach int

const (
	// inside: the name, its links followed, is in the workspace.
	inside reach = iota
	// outside: a link on its way leads out of the workspace.
	outside
	// unknown: the workspace cannot say where its links lead.
	unknown
	// followed: the name, its links followed, is in the workspace or a
	// directory it follows links into, and a link on its way leads into
	// such a directory; the name is the one through that link.
	followed
)

// in reports whether r is inside or followed: a name the workspace's
// rules decide.
func (r reach) in() bool { return r == inside || r == followed }

// maxHops bounds the links one resolution follows.
const maxHops = 40

// rel is the workspace-relative name of p, absolute in the workspace's
// namespace or relative to its root; ok is false for one outside.
func (v view) rel(p string) (string, bool) { return normalizePath(v.dir, v.real, p) }

// resolve follows the links of the longest prefix of the workspace name
// rel that exists, inside the workspace, and puts the rest back, so a
// name that does not exist yet is judged by where its directory really
// is. It reads links only through the workspace: one that leads out is
// outside, and with an FS that cannot read links the answer is unknown.
// A ".." in rel is taken as the kernel takes it, from where the names
// before it really are (a redirect's ../notes after a cd); one that
// climbs above the root is outside.
//
// A link that leads into a directory the workspace follows links into
// (follow) is not out: the walk goes on through the link's own name,
// which the workspace follows, and the answer is followed, the name
// through that link. Past such a link the walk keeps to what it can
// name in the workspace: a ".." or a relative link that climbs above
// the link is outside, as is an absolute link that leads anywhere but
// the workspace or a followed directory, so whatever the workspace
// would follow further and the walk cannot name asks.
func (v view) resolve(rel string) (string, reach) {
	if v.links == nil {
		return "", unknown
	}
	parts := components(rel)
	cur := "."
	// anchor is the name the walk may not climb above: the root, or
	// the last link into a followed directory it went through.
	anchor := "."
	in := inside
	for hops := 0; len(parts) > 0; {
		if parts[0] == ".." {
			if cur == anchor {
				return "", outside
			}
			cur, parts = path.Dir(cur), parts[1:]
			continue
		}
		next := path.Join(cur, parts[0])
		fi, err := v.links.Lstat(next)
		switch {
		case errors.Is(err, ErrOutside):
			return "", outside
		case err != nil:
			// Not there (or not a directory on the way): the rest is
			// judged by where cur is, as a file not written yet is.
			rest := path.Join(append([]string{cur}, parts...)...)
			if !below(rest, anchor) {
				return "", outside
			}
			return filepath.FromSlash(rest), in
		case fi.Mode()&fs.ModeSymlink == 0:
			cur, parts = next, parts[1:]
			continue
		}
		if hops++; hops > maxHops {
			return "", unknown
		}
		target, err := v.links.ReadLink(next)
		if err != nil {
			return "", unknown
		}
		// out is where the link leads when that is out of the
		// workspace, absolute in its namespace.
		var out string
		if path.IsAbs(target) || filepath.IsAbs(target) {
			r, ok := v.rel(target)
			if ok {
				parts, cur, anchor = append(components(filepath.ToSlash(r)), parts[1:]...), ".", "."
				continue
			}
			out = filepath.Clean(target)
		} else {
			trel := path.Join(cur, target)
			if below(trel, anchor) {
				parts, cur, anchor = append(components(trel), parts[1:]...), ".", "."
				continue
			}
			if anchor != "." {
				return "", outside
			}
			base := v.real
			if base == "" {
				base = v.dir
			}
			out = filepath.Join(base, filepath.FromSlash(trel))
		}
		if !v.follows(out) {
			return "", outside
		}
		cur, anchor, in, parts = next, next, followed, parts[1:]
	}
	return filepath.FromSlash(cur), in
}

// below reports whether p, a cleaned workspace name, is anchor or
// below it; below the root is any name that does not climb out.
func below(p, anchor string) bool {
	if anchor == "." {
		return p != ".." && !strings.HasPrefix(p, "../")
	}
	return p == anchor || strings.HasPrefix(p, anchor+"/")
}

// follows reports whether p, absolute and cleaned, is in a directory
// the workspace follows links into.
func (v view) follows(p string) bool {
	for _, d := range v.follow {
		if p == d || d == string(filepath.Separator) || strings.HasPrefix(p, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// components are rel's names, without "." and empty ones.
func components(rel string) []string {
	var out []string
	for _, c := range strings.Split(filepath.ToSlash(rel), "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

// inside reports whether arg, an argument of a command run in cwd (the
// root or a directory below it after a cd), names something in the
// workspace with its links followed. A path that climbs with "..", a ~
// and anything whose links cannot be read are not.
func (v view) inside(arg, cwd string) bool {
	if strings.HasPrefix(arg, "~") {
		return false
	}
	for _, c := range strings.Split(arg, "/") {
		if c == ".." {
			return false
		}
	}
	p := arg
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	rel, ok := v.rel(filepath.Clean(p))
	if !ok {
		return false
	}
	_, r := v.resolve(rel)
	return r.in()
}

// stat describes p, absolute in the workspace's namespace, following
// links that stay inside.
func (v view) stat(p string) (fs.FileInfo, error) {
	rel, ok := v.rel(p)
	if !ok {
		return nil, &fs.PathError{Op: "stat", Path: p, Err: ErrOutside}
	}
	return fs.Stat(v.fsys, name(rel))
}

// sub is the workspace's files from cwd down, for a glob run there.
func (v view) sub(cwd string) (fs.FS, error) {
	rel, ok := v.rel(cwd)
	if !ok {
		return nil, ErrOutside
	}
	if rel == "." {
		return v.fsys, nil
	}
	return fs.Sub(v.fsys, name(rel))
}

// strictFS records the first error a read of it met other than a name
// that is not there. fs.Glob passes over a directory it cannot read,
// which over a confined FS is a link out of the workspace that bash
// itself would follow; a glob checked through strictFS is refused for
// it instead.
type strictFS struct {
	fs.FS
	err *error
}

func (s strictFS) note(err error) error {
	if err != nil && !errors.Is(err, fs.ErrNotExist) && *s.err == nil {
		*s.err = err
	}
	return err
}

func (s strictFS) Open(name string) (fs.File, error) {
	f, err := s.FS.Open(name)
	return f, s.note(err)
}

func (s strictFS) ReadDir(name string) ([]fs.DirEntry, error) {
	es, err := fs.ReadDir(s.FS, name)
	return es, s.note(err)
}

func (s strictFS) Stat(name string) (fs.FileInfo, error) {
	fi, err := fs.Stat(s.FS, name)
	return fi, s.note(err)
}
