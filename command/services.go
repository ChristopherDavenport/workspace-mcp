package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/checkout"
	"github.com/ChristopherDavenport/agentworkspace/compose"

	"github.com/ChristopherDavenport/workspace-mcp/box"
)

// maxReadySeconds is the most services.ready_seconds may be (the maker's bound is five
// minutes).
const maxReadySeconds = 300

// ServicesConfig is the config's services member, which a program that builds its box in
// process fills too (box.Options.Services from Reader and Caps, checkout.DockerOptions.Services
// from Options): the compose file the person wrote, and
// the bounds of the maker's services. The file is the person's and never the agent's.
type ServicesConfig struct {
	// File is the compose file; with none, the compose file the root workspace.md of the person's
	// directory names is used (box config project_file on, mode clone, no resumed work), read
	// from disk as the person left it, with images as the only way a service gets in. An absolute path outside --dir is read from disk as it
	// is. A relative path, or a path inside --dir, names a file of the person's
	// repository, read from its committed HEAD at each make in clone mode, and refused
	// in rw mode (there the place is the person's directory, which the agent can
	// change): put the file outside the directory.
	File string `json:"file"`
	// Images are the images a service may run, as workspace.ServiceCaps.Images reads
	// them (exact, or repo:* for any tag). None allows no image.
	Images []string `json:"images,omitempty"`
	// ReadySeconds is how long make waits for the services to become ready; 0 is the
	// maker's default, at most 300.
	ReadySeconds int `json:"ready_seconds,omitempty"`
	// VolumeBytes is the size cap of a service's memory-backed volumes; 0 is the maker's.
	VolumeBytes int64 `json:"volume_bytes,omitempty"`
	// Max is the most services in one place; 0 is the default, 8.
	Max int `json:"max,omitempty"`
}

// Check refuses a services member that cannot work.
func (s *ServicesConfig) Check() error {
	if s == nil {
		return nil
	}
	if s.File == "" && len(s.Images) == 0 {
		return errors.New("services: file or images is required")
	}
	if strings.ContainsRune(s.File, 0) {
		return errors.New("services: file holds a NUL")
	}
	for _, im := range s.Images {
		if im == "" {
			return errors.New("services: images names an empty image")
		}
	}
	if s.ReadySeconds < 0 || s.ReadySeconds > maxReadySeconds {
		return fmt.Errorf("services: ready_seconds %d is not between 0 and %d", s.ReadySeconds, maxReadySeconds)
	}
	if s.VolumeBytes < 0 || s.Max < 0 {
		return fmt.Errorf("services: volume_bytes %d and max %d are negative", s.VolumeBytes, s.Max)
	}
	return nil
}

// Caps are the maker's caps for the services: the defaults, with the config's images and
// maximum.
func (s *ServicesConfig) Caps() workspace.ServiceCaps {
	c := workspace.DefaultServiceCaps()
	c.Images = append([]string(nil), s.Images...)
	if s.Max > 0 {
		c.MaxServices = s.Max
	}
	return c
}

// Options are the maker's service options.
func (s *ServicesConfig) Options() checkout.ServiceOptions {
	return checkout.ServiceOptions{
		Caps:        s.Caps(),
		ReadyWithin: time.Duration(s.ReadySeconds) * time.Second,
		VolumeBytes: s.VolumeBytes,
	}
}

// ProjectReader is the box's ProjectServiceReader (the value for box.Services.Project) over
// dir, the person's directory. It reads the root workspace.md from disk as it is now,
// uncommitted edits included, and the compose file that names (services.file), the same
// way: each must be a regular file within its bound, no link is followed at any step of
// either path, and a path with a .git element is refused (the error names the key, not the
// value). A directory with no root workspace.md gives no services and no error. The images
// stay the program's own list (Caps); the reader only supplies the person's file. A program
// that builds box.Options itself sets box.Services.Project to this, as the box command does.
func (s *ServicesConfig) ProjectReader(dir string) box.ProjectServiceReader {
	return projectServices(dir)
}

// Reader is the box's ServiceReader for the file, over dir, the box's location.
func (s *ServicesConfig) Reader(dir string) box.ServiceReader {
	file := s.File
	return func(ctx context.Context, mode workspace.MakeMode) ([]workspace.Service, []string, error) {
		rel, inside := insidePath(dir, file)
		var data []byte
		var err error
		if inside {
			if mode == workspace.ModeRW {
				return nil, nil, fmt.Errorf("%s is in the directory, which in mode rw is the person's own directory: the agent could change what the next session starts. Use mode clone, or ask the person to put the services file outside the directory (an absolute path in the box config's services.file)", rel)
			}
			data, err = gitHEADFile(ctx, dir, rel)
		} else {
			data, err = ownFile(file)
		}
		if err != nil {
			return nil, nil, err
		}
		return compose.Read(data)
	}
}

// insidePath says whether file names a path in the person's repository at dir: a
// relative path (which must stay in dir), or an absolute one under dir. It returns the
// slash path relative to dir.
func insidePath(dir, file string) (string, bool) {
	if !filepath.IsAbs(file) {
		return filepath.ToSlash(filepath.Clean(file)), true
	}
	r, err := filepath.Rel(dir, filepath.Clean(file))
	if err != nil || !filepath.IsLocal(r) {
		return "", false
	}
	return filepath.ToSlash(r), true
}

// ownFile reads the file at path, from disk, as openOwn takes it: not a link, regular, the
// user's own and not writable by others, and no longer than compose.MaxInputBytes.
func ownFile(path string) ([]byte, error) {
	f, err := openOwn(path)
	if err != nil {
		return nil, fmt.Errorf("the services file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, compose.MaxInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("the services file could not be read: %w", err)
	}
	if len(data) > compose.MaxInputBytes {
		return nil, fmt.Errorf("the services file is over %d bytes", compose.MaxInputBytes)
	}
	return data, nil
}

// gitTimeout bounds each git call that reads the committed file.
const gitTimeout = 30 * time.Second

// gitHEADFile reads rel, a slash path in dir's repository, as committed at HEAD: a regular
// file or an executable one (a link or a directory is refused), never the work tree, so a
// change not committed is not seen. Git runs with none of the person's configuration, no
// hooks and a scrubbed environment.
func gitHEADFile(ctx context.Context, dir, rel string) ([]byte, error) {
	if !filepath.IsLocal(filepath.FromSlash(rel)) || rel == "." {
		return nil, fmt.Errorf("the services file %q is not a path inside the directory", rel)
	}
	home, err := os.MkdirTemp("", "wsmcp-git-")
	if err != nil {
		return nil, fmt.Errorf("the services file could not be read: %w", err)
	}
	defer os.RemoveAll(home)
	run := func(args ...string) ([]byte, error) {
		cctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()
		// No replace objects (refs/replace could substitute the blob), no lazy fetch from a
		// promisor remote, no protocol at all, no prompt, no lock, none of the person's
		// configuration and no hook.
		cmd := exec.CommandContext(cctx, "git", append([]string{
			"--no-replace-objects", "-C", dir,
			"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.attributesFile=/dev/null",
			"-c", "protocol.allow=never",
		}, args...)...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + home, "LC_ALL=C",
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_ATTR_NOSYSTEM=1",
			"GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1",
		}
		var out bytes.Buffer
		cmd.Stdout = &limitWriter{w: &out, n: compose.MaxInputBytes + 1<<10}
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}
	missing := fmt.Errorf("the services file %s is not committed at HEAD of the repository at the box's directory: commit it, then make again", rel)
	listing, err := run("ls-tree", "-z", "HEAD", "--", rel)
	if err != nil || len(listing) == 0 {
		return nil, missing
	}
	// "<mode> blob <oid>\t<path>\0"
	meta, _, _ := strings.Cut(string(listing), "\t")
	f := strings.Fields(meta)
	if len(f) != 3 || f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") {
		return nil, fmt.Errorf("the services file %s is not a regular file in HEAD", rel)
	}
	if !isHex(f[2]) {
		return nil, missing
	}
	sz, err := run("cat-file", "-s", f[2])
	if err != nil {
		return nil, missing
	}
	var n int64
	if _, err := fmt.Sscan(strings.TrimSpace(string(sz)), &n); err != nil || n > compose.MaxInputBytes {
		return nil, fmt.Errorf("the services file %s is over %d bytes", rel, compose.MaxInputBytes)
	}
	data, err := run("cat-file", "blob", f[2])
	if err != nil {
		return nil, missing
	}
	return data, nil
}

func isHex(s string) bool {
	if len(s) < 40 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// limitWriter writes at most n bytes to w and fails past that, so a command's output is
// bounded.
type limitWriter struct {
	w io.Writer
	n int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if len(p) > l.n {
		return 0, errors.New("output over its bound")
	}
	l.n -= len(p)
	return l.w.Write(p)
}
