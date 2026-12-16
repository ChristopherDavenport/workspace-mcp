package connect

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SSHTarget is a directory on a machine reached over ssh, as
// ssh://[user@]host[:port]/path names it.
type SSHTarget struct {
	// User is the remote's user; empty leaves it to ssh's configuration.
	User string
	// Host is a host name, an address or an alias of ssh's configuration,
	// an IPv6 address without its brackets.
	Host string
	// Port is the port; empty leaves it to ssh's configuration.
	Port string
	// Path is the directory: absolute, or, when Home is set, relative to
	// the remote's home, empty for the home itself.
	Path string
	// Home says Path is under the remote's home, as a URL's path that
	// starts with "/~/" is.
	Home bool
}

const sshScheme = "ssh://"

// hostRefused are the characters a user or host name may not hold, beside
// white space and control characters: ssh substitutes both into the
// commands its configuration names, which a shell reads.
const hostRefused = "'\"`$;&|<>(){}*?#\\!@/"

// ParseSSH parses ssh://[user@]host[:port]/path. The path is taken as it is
// written, with no percent-decoding, and "/~/" at its start is the remote's
// home. A user or host that starts with "-" or holds white space, a control
// character or a character a shell reads is refused, as are a port that is
// not a number and a path holding a single quote, "!", a backslash or a
// control character (a newline and NUL among them), which a remote login
// shell could not be given quoted. A URL with a password is refused, and the
// error does not repeat it. The URL carries no other ssh setting: those go in
// ~/.ssh/config under an alias.
func ParseSSH(raw string) (SSHTarget, error) {
	// Before any refusal that repeats the URL, whatever its scheme.
	if hasPassword(raw) {
		return SSHTarget{}, errors.New("ssh URL: it holds a password, which a URL does not give to ssh (the URL is not repeated here); authenticate with a key, from an ssh agent or ~/.ssh/config")
	}
	refuse := func(format string, args ...any) (SSHTarget, error) {
		return SSHTarget{}, fmt.Errorf("ssh URL %q: %s", raw, fmt.Sprintf(format, args...))
	}
	rest, ok := strings.CutPrefix(raw, sshScheme)
	if !ok {
		return refuse("want ssh://[user@]host[:port]/path")
	}
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return refuse("it names no path; want ssh://[user@]host[:port]/path, /~/ for the remote's home")
	}
	authority, path := rest[:slash], rest[slash:]
	var t SSHTarget
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		t.User, authority = authority[:i], authority[i+1:]
		if t.User == "" {
			return refuse("its user is empty")
		}
	}
	switch {
	case strings.HasPrefix(authority, "["):
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return refuse("its host's [ has no ]")
		}
		t.Host = authority[1:end]
		switch after := authority[end+1:]; {
		case after == "":
		case strings.HasPrefix(after, ":") && len(after) > 1:
			t.Port = after[1:]
		default:
			return refuse("after [host] want :port or nothing, not %q", after)
		}
		if !strings.Contains(t.Host, ":") {
			return refuse("brackets are for an IPv6 address")
		}
	default:
		host, port, found := strings.Cut(authority, ":")
		if found && port == "" {
			return refuse("its port is empty")
		}
		if strings.Contains(port, ":") {
			return refuse("an IPv6 address needs brackets: ssh://[::1]/path")
		}
		t.Host, t.Port = host, port
	}
	switch {
	case path == "/~" || strings.HasPrefix(path, "/~/"):
		t.Home, t.Path = true, strings.TrimLeft(path[2:], "/")
	case strings.HasPrefix(path, "/~"):
		return refuse("only your own home can be named, as /~/")
	default:
		t.Path = path
	}
	if err := t.check(); err != nil {
		return refuse("%v", err)
	}
	return t, nil
}

// hasPassword says whether raw names a password, as user:password@host does.
func hasPassword(raw string) bool {
	rest := raw
	if _, after, ok := strings.Cut(raw, "://"); ok {
		rest = after
	}
	authority, _, _ := strings.Cut(rest, "/")
	i := strings.LastIndexByte(authority, '@')
	return i >= 0 && strings.Contains(authority[:i], ":")
}

// check is what a target must hold to be dialed, one built by hand
// included.
func (t SSHTarget) check() error {
	if t.Host == "" {
		return errors.New("it names no host")
	}
	for _, n := range []struct{ what, value, refused string }{
		{"user", t.User, hostRefused + ":"},
		{"host", t.Host, hostRefused},
	} {
		if strings.HasPrefix(n.value, "-") {
			return fmt.Errorf("the %s %q starts with -, which ssh would read as an option", n.what, n.value)
		}
		if !utf8.ValidString(n.value) || strings.ContainsFunc(n.value, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(n.refused, r)
		}) {
			return fmt.Errorf("the %s %q holds a character a %s name may not (white space, a control character or one of %s)", n.what, n.value, n.what, n.refused)
		}
	}
	if t.Port != "" {
		n, err := strconv.ParseUint(t.Port, 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("the port %q is not a number from 1 to 65535", t.Port)
		}
	}
	if err := checkShellValue("path", t.Path); err != nil {
		return err
	}
	switch {
	case t.Home && strings.HasPrefix(t.Path, "/"):
		return fmt.Errorf("the path %q is under the home, so it must not start with /", t.Path)
	case !t.Home && !strings.HasPrefix(t.Path, "/"):
		return fmt.Errorf("the path %q is not absolute", t.Path)
	}
	return nil
}

// destination is the user and host as ssh takes them.
func (t SSHTarget) destination() string {
	if t.User == "" {
		return t.Host
	}
	return t.User + "@" + t.Host
}

// String is the target's URL, for messages.
func (t SSHTarget) String() string {
	var b strings.Builder
	b.WriteString(sshScheme)
	if t.User != "" {
		b.WriteString(t.User + "@")
	}
	if strings.Contains(t.Host, ":") {
		b.WriteString("[" + t.Host + "]")
	} else {
		b.WriteString(t.Host)
	}
	if t.Port != "" {
		b.WriteString(":" + t.Port)
	}
	if t.Home {
		b.WriteString("/~/")
	}
	b.WriteString(t.Path)
	return b.String()
}
