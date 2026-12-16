package connect

// Provisioning: which program on the remote a dial runs. One probe says
// what the remote is and has; the choice is then, in order, the copy in the
// remote's cache whose checksum is the local file's, a new copy of the file
// when its platform is the remote's, or a program of the same version on the
// remote's PATH, which is run to ask its version only then.

import (
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Provision says what program the remote runs, and where it comes from.
type Provision struct {
	// File is the local program file that is copied to a remote of its
	// platform, this process's own binary for one; empty copies nothing.
	File string
	// GOOS and GOARCH are File's platform; an empty one is read from the
	// file's header.
	GOOS, GOARCH string
	// Name is the program's name, "workspace-mcp" or "dax": the start of
	// the copy's file name on the remote, and the word looked up on the
	// remote's PATH.
	Name string
	// Version is what the program's "version" says. Empty or "(devel)" is a
	// development build: its copy is named by its checksum alone, and no
	// program on the remote's PATH stands for it.
	Version string
	// Prefix are the words before serve and version: none, or
	// "workspace-mcp" for dax.
	Prefix []string
}

// develVersion is the version of a build from a working tree.
const develVersion = "(devel)"

// released is the version a program on the remote's PATH may match; empty
// for a development build.
func (p Provision) released() string {
	if p.Version == develVersion {
		return ""
	}
	return p.Version
}

// described is the program as a message names it.
func (p Provision) described() string {
	if p.Version == "" {
		return p.Name
	}
	return p.Name + " " + p.Version
}

var (
	programName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	programVersion = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
	unameOutput    = regexp.MustCompile(`^[A-Za-z0-9._-]+ [A-Za-z0-9._-]+$`)
	sha256Hex      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func (p Provision) check() error {
	if !programName.MatchString(p.Name) {
		return fmt.Errorf("provision: the name %q: want letters, digits, \".\", \"_\" and \"-\"", p.Name)
	}
	if v := p.released(); v != "" && !programVersion.MatchString(v) {
		return fmt.Errorf("provision: the version %q: want letters, digits, \".\", \"_\", \"+\" and \"-\", or %q", v, develVersion)
	}
	for _, w := range p.Prefix {
		if w == "" {
			return errors.New("provision: an empty word in the prefix")
		}
		if err := checkShellValue("prefix word", w); err != nil {
			return err
		}
	}
	return nil
}

// The names uname gives the kernels and machines a copy is made for.
var (
	unameKernels  = map[string]string{"linux": "Linux", "darwin": "Darwin"}
	unameMachines = map[string][]string{"amd64": {"x86_64", "amd64"}, "arm64": {"aarch64", "arm64"}}
)

// platformOf is the platform "uname -sm" names, as GOOS/GOARCH, and uname
// itself where it names none that is known.
func platformOf(uname string) string {
	kernel, machine, _ := strings.Cut(uname, " ")
	for goos, k := range unameKernels {
		for goarch, ms := range unameMachines {
			if k == kernel && slices.Contains(ms, machine) {
				return goos + "/" + goarch
			}
		}
	}
	return uname
}

// localProgram is Provision's File as it was read.
type localProgram struct {
	f         *os.File
	sum       string
	size      int64
	platforms []string // GOOS/GOARCH; more than one for a universal binary
}

// remoteName is the copy's file name in the remote's cache.
func (p Provision) remoteName(sum string) string {
	if v := p.released(); v != "" {
		return p.Name + "-" + v + "-" + sum[:12]
	}
	return p.Name + "-" + sum[:12]
}

// open reads Provision's File: its checksum and platform. The same open file
// is what a copy sends.
func (p Provision) open() (*localProgram, error) {
	f, err := os.Open(p.File)
	if err != nil {
		return nil, fmt.Errorf("provision: %w", err)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("provision: %w", err)
	}
	l := &localProgram{f: f, sum: hex.EncodeToString(h.Sum(nil)), size: n}
	if p.GOOS != "" && p.GOARCH != "" {
		l.platforms = []string{p.GOOS + "/" + p.GOARCH}
		return l, nil
	}
	found, err := headerPlatforms(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("provision: %s: %w; give its GOOS and GOARCH", p.File, err)
	}
	for _, pf := range found {
		goos, goarch, _ := strings.Cut(pf, "/")
		if p.GOOS != "" {
			goos = p.GOOS
		}
		if p.GOARCH != "" {
			goarch = p.GOARCH
		}
		l.platforms = append(l.platforms, goos+"/"+goarch)
	}
	return l, nil
}

// headerPlatforms are the platforms the header of an ELF or Mach-O program
// names.
func headerPlatforms(r io.ReaderAt) ([]string, error) {
	machoArch := map[macho.Cpu]string{macho.CpuAmd64: "amd64", macho.CpuArm64: "arm64"}
	if f, err := elf.NewFile(r); err == nil {
		goos := map[elf.OSABI]string{elf.ELFOSABI_NONE: "linux", elf.ELFOSABI_LINUX: "linux", elf.ELFOSABI_FREEBSD: "freebsd"}[f.OSABI]
		goarch := map[elf.Machine]string{elf.EM_X86_64: "amd64", elf.EM_AARCH64: "arm64"}[f.Machine]
		if goos == "" || goarch == "" {
			return nil, fmt.Errorf("its ELF header names %s on %s", f.OSABI, f.Machine)
		}
		return []string{goos + "/" + goarch}, nil
	}
	if f, err := macho.NewFile(r); err == nil {
		if a := machoArch[f.Cpu]; a != "" {
			return []string{"darwin/" + a}, nil
		}
		return nil, fmt.Errorf("its Mach-O header names %s", f.Cpu)
	}
	if f, err := macho.NewFatFile(r); err == nil {
		var out []string
		for _, arch := range f.Arches {
			if a := machoArch[arch.Cpu]; a != "" {
				out = append(out, "darwin/"+a)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, errors.New("it has no ELF or Mach-O header that names a platform")
}

// sshDialer is the state of one SSH dialer.
type sshDialer struct {
	t SSHTarget
	p Provision
	o SSHOptions

	mu sync.Mutex
	// chosen is the program the last probe chose, which a later dial runs
	// at once; nil before one, and after the program was found gone.
	chosen *sshChosen
}

// sshChosen is the program a dial runs, and the directory it serves.
type sshChosen struct {
	program string // absolute, on the remote
	dir     string // absolute, on the remote
	// sum is the SHA-256 of a program that is a copy in the cache, and
	// hasher the remote's program that computes it: serve checks the copy
	// against it before running it. Both are empty for a program from the
	// remote's PATH.
	sum, hasher string
}

func (d *sshDialer) remembered() *sshChosen {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.chosen
}

func (d *sshDialer) remember(c *sshChosen) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.chosen = c
}

func (d *sshDialer) log(format string, args ...any) {
	if d.o.Log != nil {
		d.o.Log(fmt.Sprintf(format, args...))
	}
}

// The markers around the probe's answer, which tell it from what the login
// shell says.
const (
	probeBegin = "ws-probe-begin"
	probeEnd   = "ws-probe-end"
)

// cacheDir is where the copies are, under the remote's home.
const cacheDir = "/.cache/workspace-mcp"

// probeScript is the script of one probe. local is nil when nothing may be
// copied.
func probeScript(p Provision, local *localProgram) (string, error) {
	var q quoter
	s := []string{
		"set -f",
		`p() { printf %s "$1"; echo; }`,
		"p " + probeBegin,
		"u=$(uname -sm)",
		`p "uname=$u"`,
		`p "home=$HOME"`,
		"h=",
		`if command -v sha256sum >/dev/null 2>&1; then h=sha256sum; elif command -v shasum >/dev/null 2>&1; then h="shasum -a 256"; fi`,
		`p "sha=$h"`,
	}
	if p.released() != "" {
		// The program on the PATH is only looked for: it is run, to ask its
		// version, when no copy can be made (versionScript).
		s = append(s,
			"q=$(command -v "+q.quote("name", p.Name)+" 2>/dev/null)",
			`if [ -n "$q" ]; then p "path=$q"; fi`)
	}
	var unames []string
	if local != nil {
		for _, pf := range local.platforms {
			goos, goarch, _ := strings.Cut(pf, "/")
			if k := unameKernels[goos]; k != "" {
				for _, m := range unameMachines[goarch] {
					unames = append(unames, q.quote("platform", k+" "+m))
				}
			}
		}
	}
	if len(unames) > 0 {
		// The cache is looked at, and made, only on a remote a copy could
		// go to. It must be a directory of the user's that no one else
		// writes, since what it holds is run.
		check := strings.Join([]string{
			`d="$HOME` + cacheDir + `"`,
			"w=",
			`if [ -L "$d" ]; then w="is a symbolic link"; else [ -e "$d" ] || (umask 077; mkdir -p "$d") 2>/dev/null; if [ -d "$d" ]; then set -- $(ls -ldn "$d"); case $1 in ?????w*) w="is writable by its group";; ????????w*) w="is writable by others";; esac; [ "$3" = "$(id -u)" ] || w="belongs to another user"; else w="is not a directory, and could not be made one"; fi; fi`,
			`p "unsafe=$w"`,
			`f="$d/"` + q.quote("file name", p.remoteName(local.sum)),
			// A copy that is used is touched, so that the removal of old
			// copies leaves it.
			`if [ -z "$w" ] && [ -n "$h" ] && [ -f "$f" ] && [ -x "$f" ]; then [ -L "$f" ] || { s=$($h < "$f"); p "cached=${s%% *}"; touch "$f" 2>/dev/null; }; fi`,
		}, "; ")
		s = append(s, "case $u in "+strings.Join(unames, "|")+`) case $HOME in /*) `+check+";; esac;; esac")
	}
	s = append(s, "p "+probeEnd)
	return strings.Join(s, "; "), q.err
}

// versionScript is the script that asks the program at path, on the remote,
// for its version, answering as a probe does.
func versionScript(p Provision, path string) (string, error) {
	var q quoter
	words := q.quote("path", path)
	for _, w := range p.Prefix {
		words += " " + q.quote("prefix word", w)
	}
	s := []string{
		"set -f",
		`p() { printf %s "$1"; echo; }`,
		"p " + probeBegin,
		"v=$(" + words + " version 2>/dev/null </dev/null)",
		`p "pathversion=$(echo $v)"`,
		"p " + probeEnd,
	}
	return strings.Join(s, "; "), q.err
}

// versionTimeout bounds asking a program on the remote's PATH for its
// version. A var for the tests.
var versionTimeout = 30 * time.Second

// pathVersion is what the program at path, on the remote, says its version
// is.
func (d *sshDialer) pathVersion(ctx context.Context, path string) (string, error) {
	script, err := versionScript(d.p, path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", d.t, err)
	}
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	out, stderr, err := d.run(ctx, script, nil)
	if err != nil {
		return "", d.failure("asking the version of "+path+" on the remote's PATH", err, stderr)
	}
	answer, err := parseProbe(out)
	if err != nil {
		return "", d.errorf(stderr, "%w", err)
	}
	return answer["pathversion"], nil
}

// copyScript is the script that takes the file on its standard input into
// the cache in dir, as name, once its checksum is sum. Nothing unverified is
// put under that name. Afterwards it removes the copies of the same program,
// and the temporary files, that have not been used for 30 days.
func copyScript(p Provision, dir, name, hasher, sum string) (string, error) {
	var q quoter
	s := []string{
		"set -f",
		"umask 077",
		"d=" + q.quote("cache directory", dir),
		`t=$(mktemp "$d/"` + q.quote("temporary name", p.Name+"-tmp.XXXXXX") + `) || exit 1`,
		`if cat > "$t" && s=$(` + hasher + ` < "$t") && [ "${s%% *}" = ` + q.quote("checksum", sum) + ` ] && chmod 0700 "$t" && mv -f "$t" "$d/"` + q.quote("file name", name) + `; then find "$d" -type f -name ` + q.quote("pattern", p.Name+"-*") + ` -mtime +30 -exec rm -f {} + 2>/dev/null; exit 0; fi`,
		`rm -f "$t"`,
		`echo "the copy did not arrive whole, or could not be put in place" >&2`,
		"exit 1",
	}
	return strings.Join(s, "; "), q.err
}

// quoter quotes values into a script and keeps the first refusal.
type quoter struct{ err error }

func (q *quoter) quote(what, v string) string {
	s, err := shellQuote(what, v)
	if q.err == nil {
		q.err = err
	}
	return s
}

// parseProbe is the answer in a probe's output.
func parseProbe(out []byte) (map[string]string, error) {
	answer := map[string]string{}
	in, noise := false, 0
	var first string
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case !in && strings.HasSuffix(line, probeBegin):
			// A banner with no newline runs into the marker's line.
			noise += len(line) - len(probeBegin)
			if noise > sshNoiseBound {
				return nil, noiseError(first)
			}
			in = true
		case !in:
			noise += len(line) + 1
			if first == "" {
				first = clean(line)
			}
		case line == probeEnd:
			return answer, nil
		default:
			if k, v, ok := strings.Cut(line, "="); ok {
				answer[k] = v
			}
		}
	}
	if !in && noise > sshNoiseBound {
		return nil, noiseError(first)
	}
	if first != "" {
		return nil, fmt.Errorf("the remote gave no answer to the probe; it said %q", short(first))
	}
	return nil, errors.New("the remote gave no answer to the probe")
}

// short is s cut to a length a message can hold.
func short(s string) string {
	if len(s) > 200 {
		return strings.ToValidUTF8(s[:200], "") + "..."
	}
	return s
}

// noiseError is the error of a remote that says more than sshNoiseBound
// before what was asked of it, starting with first.
func noiseError(first string) error {
	return fmt.Errorf("the remote wrote more than %d bytes before answering, starting %q; its login shell's startup files must print nothing for a command that is not interactive", sshNoiseBound, short(clean(first)))
}

// resolve probes the remote and chooses the program a dial runs, copying it
// there when it is to be copied.
func (d *sshDialer) resolve(ctx context.Context) (*sshChosen, error) {
	var local *localProgram
	if d.p.File != "" {
		l, err := d.p.open()
		if err != nil {
			return nil, err
		}
		defer l.f.Close()
		local = l
	}
	script, err := probeScript(d.p, local)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", d.t, err)
	}
	out, stderr, err := d.run(ctx, script, nil)
	if err != nil {
		return nil, d.failure("probing the remote", err, stderr)
	}
	probe, err := parseProbe(out)
	if err != nil {
		return nil, d.errorf(stderr, "%w", err)
	}

	// What comes from the remote is checked as strictly as the URL is.
	uname, home, hasher := probe["uname"], probe["home"], probe["sha"]
	if !unameOutput.MatchString(uname) {
		return nil, d.errorf(stderr, "the remote's \"uname -sm\" says %q, which names no platform", short(clean(uname)))
	}
	if hasher != "" && hasher != "sha256sum" && hasher != "shasum -a 256" {
		return nil, d.errorf(stderr, "the probe's answer names the checksum program %q", short(clean(hasher)))
	}
	checkedHome := func() (string, error) {
		if !strings.HasPrefix(home, "/") || checkShellValue("home", home) != nil {
			return "", d.errorf(stderr, "the remote's HOME is %q: it must be an absolute path with no quote, \"!\", backslash or control character", short(home))
		}
		return strings.TrimSuffix(home, "/"), nil
	}
	chosen := &sshChosen{dir: d.t.Path}
	if d.t.Home {
		h, err := checkedHome()
		if err != nil {
			return nil, err
		}
		chosen.dir = h
		if d.t.Path != "" {
			chosen.dir += "/" + d.t.Path
		} else if h == "" {
			chosen.dir = "/"
		}
	}

	platform := platformOf(uname)
	var why string // why the file was not copied
	switch {
	case local == nil:
		why = "there is no program file to copy"
	case !slices.Contains(local.platforms, platform):
		why = fmt.Sprintf("%s is for %s and cannot be copied there", d.p.File, strings.Join(local.platforms, " and "))
	case hasher == "":
		why = "it has neither sha256sum nor shasum, so a copy could not be checked"
	default:
		h, err := checkedHome()
		if err != nil {
			return nil, err
		}
		unsafe, ok := probe["unsafe"]
		if !ok {
			// The probe looks at the cache on the platforms uname is known
			// to name.
			why = fmt.Sprintf("nothing is copied to %s", platform)
			break
		}
		dir := h + cacheDir
		if unsafe != "" {
			return nil, d.errorf(stderr, "the cache directory %s on the remote %s, so nothing in it is run; make it a directory of your own that no one else writes (chmod 700), or remove it", dir, clean(unsafe))
		}
		name := d.p.remoteName(local.sum)
		chosen.program = dir + "/" + name
		chosen.sum, chosen.hasher = local.sum, hasher
		if cached := probe["cached"]; cached == local.sum && sha256Hex.MatchString(cached) {
			d.log("running %s on %s: the cached copy %s", d.p.described(), d.t.Host, chosen.program)
			return chosen, nil
		}
		if err := d.copy(ctx, local, dir, name, hasher); err != nil {
			return nil, err
		}
		d.log("running %s on %s: %s", d.p.described(), d.t.Host, chosen.program)
		return chosen, nil
	}

	// A program of the same version on the remote's PATH.
	version, path := d.p.released(), probe["path"]
	switch {
	case version == "":
		why += "; a development build takes no program from the remote's PATH"
	case path == "":
		why += fmt.Sprintf("; its PATH has no %s", d.p.Name)
	case !strings.HasPrefix(path, "/") || checkShellValue("path", path) != nil:
		why += fmt.Sprintf("; the %s on its PATH, %q, is not an absolute path that can be run", d.p.Name, short(clean(path)))
	default:
		said, err := d.pathVersion(ctx, path)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(strings.Fields(said), version) {
			why += fmt.Sprintf("; the %s on its PATH, %s, says %q, not %s", d.p.Name, path, short(clean(said)), version)
			break
		}
		chosen.program = path
		d.log("running %s on %s: %s, from its PATH", d.p.described(), d.t.Host, path)
		return chosen, nil
	}
	return nil, d.errorf(stderr, "no program for the remote, which is %s: %s. %s", platform, why, d.install())
}

// install says how a program for the remote is put there.
func (d *sshDialer) install() string {
	version := d.p.released()
	if version == "" {
		return fmt.Sprintf("Use a released version of %s and install it there, or a build for the remote's platform as the file to copy.", d.p.Name)
	}
	how := ""
	if d.p.Name == "workspace-mcp" {
		how = fmt.Sprintf(" (go install github.com/ChristopherDavenport/workspace-mcp/cmd/workspace-mcp@%s)", version)
	}
	return fmt.Sprintf("Install %s %s there%s, where a command that is not interactive finds it: %q shows it.", d.p.Name, version, how, d.byHand()+" command -v "+d.p.Name)
}

// copy sends the local program into the remote's cache.
func (d *sshDialer) copy(ctx context.Context, local *localProgram, dir, name, hasher string) error {
	script, err := copyScript(d.p, dir, name, hasher, local.sum)
	if err != nil {
		return fmt.Errorf("%s: %w", d.t, err)
	}
	if _, err := local.f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("provision: %w", err)
	}
	d.log("copying %s (%d MiB) to %s", d.p.described(), (local.size+1<<20-1)>>20, d.t.Host)
	if _, stderr, err := d.run(ctx, script, local.f); err != nil {
		return d.failure("copying the program", err, stderr)
	}
	return nil
}
