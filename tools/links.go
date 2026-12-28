package tools

import (
	"path/filepath"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// LinkAbove is the link on the way to rel, or rel itself, that the workspace
// follows out of itself to a directory (workspace.FollowsDir), as it is named
// in the workspace, and that directory with its links resolved. ok is false
// where there is none: rel lies in the workspace proper, or behind a link that
// is not followed.
func (w *Files) LinkAbove(rel string) (link, real string, ok bool) {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	for i := range parts {
		link = strings.Join(parts[:i+1], "/")
		if !workspace.FollowsDir(w.fsys(), link) {
			continue
		}
		real, err := filepath.EvalSymlinks(filepath.Join(w.dir, filepath.FromSlash(link)))
		return link, real, err == nil
	}
	return "", "", false
}

// topName is the name in the workspace of top, the absolute path git gives for
// the top of the work tree that holds rel, prefix being rel's name below it.
// Behind a followed link git's path is outside the workspace, and the name is
// rel without the prefix. A top above what the link leads to has no name in the
// workspace, as one above the workspace's root has none, and is ErrOutside.
func (w *Files) topName(rel, top, prefix string) (string, error) {
	name, err := w.Rel(top)
	if err == nil {
		return name, nil
	}
	if _, _, ok := w.LinkAbove(rel); !ok {
		return "", err
	}
	name = filepath.ToSlash(rel)
	if prefix = strings.TrimSuffix(prefix, "/"); prefix != "" {
		var below bool
		if name, below = strings.CutSuffix(name, "/"+prefix); !below {
			return "", err
		}
	}
	if real, rerr := filepath.EvalSymlinks(filepath.Join(w.dir, filepath.FromSlash(name))); rerr != nil || real != top {
		return "", err
	}
	return filepath.FromSlash(name), nil
}
