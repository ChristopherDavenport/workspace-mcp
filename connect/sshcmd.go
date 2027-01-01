package connect

import (
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The command lines of the ssh dialer: the local ssh's arguments and
// environment, and the script it has the remote run.
//
// ssh gives the remote's login shell one string, and that shell may be fish
// or csh as well as a POSIX one. So every script is one line of POSIX sh,
// run as sh -c '<script>': the login shell has only to read single quotes.
// A script holds no "!" (csh reads it inside quotes) and no backslash (fish
// reads it inside quotes), and a value goes into one only through
// shellQuote, which refuses what those rules leave out.

// SSHOptions say how the dialer SSH returns runs ssh and what it asks of
// the remote's serve.
type SSHOptions struct {
	// Project is the project's identity serve records (--project); empty
	// gives none.
	Project string
	// PassEnv are variables of the remote's that its tools' processes are
	// given although they look like credentials (--pass-env).
	PassEnv []string
	// LanguageServers are the ecosystems whose language servers the remote's
	// serve may start (--language-servers): names of the form [a-z0-9-]+, or
	// "all". The remote starts them in its own place, and naming one is the
	// consent to start it. The remote's program must serve language tools (this
	// program's v0.0.12 and later do): one that does not is told in the dial's
	// error. A checks file is not passed this way: it is the remote machine's own.
	LanguageServers []string
	// LanguageServersMax is the most language servers the remote runs at once
	// (--language-servers-max); zero is its default.
	LanguageServersMax int
	// EcosystemChecks are the ecosystems (names of the form [a-z0-9-]+, or
	// "all") whose checks the remote's serve derives from the projects in the
	// served directory (--ecosystem-checks, passed as one comma list). They run
	// on the remote, in place, as its user, and are never definitive. Empty
	// passes no flag. The remote's program must have the flag, and its serve
	// decides which names it knows: an unknown one ends the dial with serve's own
	// message.
	EcosystemChecks []string
	// Checks is an absolute path ON THE REMOTE to a checks file (--checks); "~" is
	// not expanded and a relative path is refused. The file is the
	// remote machine's: it is never copied from this machine, and the remote's
	// serve refuses one inside the served directory (where the tools could
	// rewrite it) and exits. Empty passes no flag.
	//
	// Not passed, on purpose: --project-file (a project's file needs an ask
	// that the remote cannot make) and --servers; that is decided later.
	Checks string
	// Holds has the remote keep a session's work beyond its connection (serve
	// --holds), for a Remote that asks for a hold (ConnectOptions.Hold): a
	// dropped ssh connection, or this program's end, leaves the work running in
	// a holder process on the remote, and the next dial with the same hold finds
	// it. The holder's commands have the remote's environment as the first
	// connection's serve had it, less credentials and what is one connection's
	// (SSH_*, DISPLAY and the like), so Holds does not go with PassEnv. This
	// package sends the remote no variable; the user's ssh configuration may
	// send some (SendEnv, by default LANG and LC_* on many systems; SetEnv), and
	// those stay with the held work. The remote's program must have the flag.
	// Every dial for a directory asks with the same options while its holder has
	// a connection or work running, Target.Host among them: a holder of other
	// options, or of another version of the program, refuses (Reason is
	// hold-server). The holds' bounds are offer's defaults. A remote whose
	// systemd kills a user's processes at logout (KillUserProcesses=yes, without
	// linger) ends the holder with the connection.
	Holds bool
	// Env is added to the local ssh's environment, each NAME=value, for a
	// ProxyCommand or a cloud profile. ssh otherwise gets HOME, PATH,
	// SSH_AUTH_SOCK, USER and the locale, and nothing else of this
	// process's.
	Env []string
	// Program is the ssh program; "ssh" when empty.
	Program string
	// Log, when set, is told in a line of a copy of the program and of
	// which program on the remote runs.
	Log func(string)

	// grace is sshCloseGrace when zero, and less in tests.
	grace time.Duration
}

// sshSettings are the options every ssh of a dial takes. They keep the
// user's ssh configuration from asking for a password, forwarding anything,
// taking a terminal or running a command here or there of its own.
var sshSettings = []string{
	"-T",
	"-o", "BatchMode=yes",
	"-o", "ServerAliveInterval=15",
	"-o", "ForwardAgent=no",
	"-o", "ForwardX11=no",
	"-o", "ClearAllForwardings=yes",
	"-o", "RequestTTY=no",
	"-o", "RemoteCommand=none",
	"-o", "PermitLocalCommand=no",
	// ssh may use a connection master that is there, but never becomes
	// one: a terminal that came to share it would be ended when this
	// connection is.
	"-o", "ControlMaster=no",
}

// sshArgs are the arguments of an ssh that runs script on t.
func sshArgs(t SSHTarget, script string) []string {
	args := append([]string(nil), sshSettings...)
	if t.Port != "" {
		args = append(args, "-p", t.Port)
	}
	return append(args, "--", t.destination(), shellCommand(script))
}

// sshEnviron is the local ssh's environment: the variables of environ (this
// process's) it needs, and add. It is never nil, which os/exec would read
// as this process's whole environment.
func sshEnviron(environ, add []string) []string {
	out := []string{}
	for _, e := range environ {
		name, _, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		switch {
		case name == "HOME", name == "PATH", name == "SSH_AUTH_SOCK", name == "USER",
			name == "LANG", name == "LANGUAGE", strings.HasPrefix(name, "LC_"):
			out = append(out, e)
		}
	}
	return append(out, add...)
}

func localSSHEnviron(add []string) []string { return sshEnviron(os.Environ(), add) }

// shellCommand is the string given to the remote's login shell: sh running
// script.
func shellCommand(script string) string {
	return "sh -c '" + strings.ReplaceAll(script, "'", `'\''`) + "'"
}

// checkShellValue refuses a value that cannot be quoted so that a POSIX
// shell, fish and csh all read it as it is.
func checkShellValue(what, v string) error {
	if !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool {
		return r == '\'' || r == '!' || r == '\\' || unicode.IsControl(r)
	}) {
		return fmt.Errorf("the %s %q holds a single quote, \"!\", a backslash or a control character, which cannot be sent to a remote shell", what, v)
	}
	return nil
}

// shellQuote is v quoted as one word of a script.
func shellQuote(what, v string) (string, error) {
	if err := checkShellValue(what, v); err != nil {
		return "", err
	}
	return "'" + v + "'", nil
}
