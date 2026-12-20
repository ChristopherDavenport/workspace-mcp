package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ChristopherDavenport/agentecosystem/project"
	"github.com/ChristopherDavenport/agentecosystem/workspacemd"
	"github.com/ChristopherDavenport/agentworkspace/compose"

	"github.com/ChristopherDavenport/workspace-mcp/box"
	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

// The values of the box config's project_file.
const (
	projectFileOn  = "on"
	projectFileOff = "off"
)

// checkProjectFile refuses a project_file value that is not on, off or empty (on).
func checkProjectFile(v string) error {
	switch v {
	case "", projectFileOn, projectFileOff:
		return nil
	}
	return fmt.Errorf(`project_file %q: want "on" (the default) or "off"`, v)
}

// projectServices is the box's ProjectServiceReader over dir, the person's directory: it
// reads the root workspace.md from disk as it is now, uncommitted edits included (the place's
// pin holds the same), and the compose file that names, the same way. Neither is read through
// a link, and each must be a regular file within its bound. A file workspace.md that the reader
// refuses is not an error here: it contributes nothing, and the place's own read says so.
func projectServices(dir string) box.ProjectServiceReader {
	return func(ctx context.Context) (box.ProjectServices, error) {
		data, err := readNoFollow(dir, project.FileName, workspacemd.MaxInputBytes)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return box.ProjectServices{}, nil
		case err != nil:
			return box.ProjectServices{}, fmt.Errorf("%s %w", project.FileName, err)
		}
		sum := sha256.Sum256(data)
		out := box.ProjectServices{Hash: hex.EncodeToString(sum[:])}
		f, _, err := workspacemd.Read(project.FileName, data)
		if err != nil || f.ServicesFile == "" {
			return out, nil
		}
		rel := path.Clean(f.ServicesFile)
		if !filepath.IsLocal(filepath.FromSlash(rel)) || rel == "." || strings.HasPrefix(f.ServicesFile, "/") {
			return out, fmt.Errorf("services.file %q is not a path inside the directory", clean.Text(f.ServicesFile))
		}
		for _, part := range strings.Split(rel, "/") {
			if strings.EqualFold(part, ".git") {
				return out, errors.New("services.file may not go through a .git directory")
			}
		}
		cdata, err := readNoFollow(dir, rel, compose.MaxInputBytes)
		if err != nil {
			return out, fmt.Errorf("%s %w", clean.Text(rel), err)
		}
		svcs, notes, err := compose.Read(cdata)
		if err != nil {
			return out, err
		}
		out.File, out.Services, out.Notes = rel, svcs, notes
		return out, nil
	}
}

// readNoFollow reads the slash path rel under dir without following a link at any step: each
// part of the path is looked at first (a link is refused), then the file is opened through a root
// on dir with O_NOFOLLOW. It must be a regular file of at most max bytes. The errors are
// fixed sentences that start after the file's name.
func readNoFollow(dir, rel string, max int64) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("could not be read: the directory could not be opened")
	}
	defer root.Close()
	parts := strings.Split(rel, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		if err != nil {
			return nil, errors.New("could not be read")
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("is, or is under, a link: a link is not followed")
		}
		if i == len(parts)-1 && !fi.Mode().IsRegular() {
			return nil, errors.New("is not a regular file")
		}
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("could not be opened: it may be a link")
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, errors.New("is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, errors.New("could not be read")
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("is over %d bytes", max)
	}
	return data, nil
}
