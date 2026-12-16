package connect

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestParseSSH(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want SSHTarget
		// str is String's answer when it is not raw.
		str string
	}{
		{raw: "ssh://host/srv/project", want: SSHTarget{Host: "host", Path: "/srv/project"}},
		{raw: "ssh://me@host.example:2222/srv", want: SSHTarget{User: "me", Host: "host.example", Port: "2222", Path: "/srv"}},
		{raw: "ssh://host/", want: SSHTarget{Host: "host", Path: "/"}},
		{raw: "ssh://my_alias/~/src/x", want: SSHTarget{Host: "my_alias", Home: true, Path: "src/x"}},
		{raw: "ssh://host/~/", want: SSHTarget{Host: "host", Home: true}},
		{raw: "ssh://host/~", want: SSHTarget{Host: "host", Home: true}, str: "ssh://host/~/"},
		{raw: "ssh://host/~//x", want: SSHTarget{Host: "host", Home: true, Path: "x"}, str: "ssh://host/~/x"},
		{raw: "ssh://[::1]:22/srv", want: SSHTarget{Host: "::1", Port: "22", Path: "/srv"}},
		{raw: "ssh://me@[fe80::1%eth0]/srv", want: SSHTarget{User: "me", Host: "fe80::1%eth0", Path: "/srv"}},
		{raw: "ssh://10.0.0.1/a b/$HOME/`x`;y|z\"%20#?", want: SSHTarget{Host: "10.0.0.1", Path: "/a b/$HOME/`x`;y|z\"%20#?"}},
		{raw: "ssh://host/über", want: SSHTarget{Host: "host", Path: "/über"}},
	} {
		got, err := ParseSSH(tc.raw)
		if err != nil {
			t.Errorf("ParseSSH(%q): %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseSSH(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
		str := tc.str
		if str == "" {
			str = tc.raw
		}
		if got.String() != str {
			t.Errorf("ParseSSH(%q).String() = %q, want %q", tc.raw, got.String(), str)
		}
		again, err := ParseSSH(got.String())
		if err != nil || again != got {
			t.Errorf("ParseSSH(%q) again = %+v, %v", got.String(), again, err)
		}
	}
}

func TestParseSSHRefuses(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"host/srv", "want ssh://"},
		{"http://host/srv", "want ssh://"},
		{"SSH://host/srv", "want ssh://"},
		{"host:/srv", "want ssh://"},
		{"ssh://host", "names no path"},
		{"ssh:///srv", "names no host"},
		{"ssh://@host/srv", "user is empty"},
		{"ssh://-oProxyCommand=x/srv", "starts with -"},
		{"ssh://-l@host/srv", "starts with -"},
		{"ssh://me@-host/srv", "starts with -"},
		{"ssh://a b@host/srv", "user"},
		{"ssh://ho st/srv", "host name may not"},
		{"ssh://ho\tst/srv", "host name may not"},
		{"ssh://ho\nst/srv", "host name may not"},
		{"ssh://ho\x00st/srv", "host name may not"},
		{"ssh://ho\x1bst/srv", "host name may not"},
		{"ssh://me\x7f@host/srv", "user name may not"},
		{"ssh://me:secret@host/srv", "holds a password"},
		{"ssh://a@b@host/srv", "user name may not"},
		{"ssh://$(id)/srv", "host name may not"},
		{"ssh://`id`/srv", "host name may not"},
		{"ssh://a;b/srv", "host name may not"},
		{"ssh://a'b/srv", "host name may not"},
		{"ssh://a\\b/srv", "host name may not"},
		{"ssh://me|x@host/srv", "user name may not"},
		{"ssh://host:/srv", "port is empty"},
		{"ssh://host:ssh/srv", "not a number"},
		{"ssh://host:0/srv", "not a number"},
		{"ssh://host:65536/srv", "not a number"},
		{"ssh://host:-1/srv", "not a number"},
		{"ssh://::1/srv", "brackets"},
		{"ssh://[::1/srv", "has no ]"},
		{"ssh://[::1]22/srv", "after [host]"},
		{"ssh://[::1]:/srv", "after [host]"},
		{"ssh://[host]/srv", "IPv6"},
		{"ssh://host/it's", "single quote"},
		{"ssh://host/a!b", "single quote"},
		{"ssh://host/a\\b", "single quote"},
		{"ssh://host/a\nb", "control character"},
		{"ssh://host/a\x00b", "control character"},
		{"ssh://host/a\rb", "control character"},
		{"ssh://host/a\tb", "control character"},
		{"ssh://host/~/a'b", "single quote"},
		{"ssh://host/\xff", "single quote"},
		{"ssh://host/~other/x", "your own home"},
	} {
		got, err := ParseSSH(tc.raw)
		if err == nil {
			t.Errorf("ParseSSH(%q) = %+v, want a refusal holding %q", tc.raw, got, tc.want)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ParseSSH(%q): %v, want it to hold %q", tc.raw, err, tc.want)
		}
	}
}

// A password is refused without being repeated, whatever else is wrong with
// the URL that holds it.
func TestParseSSHDoesNotRepeatAPassword(t *testing.T) {
	for _, raw := range []string{
		"ssh://me:hunter2@host/srv",
		"ssh://me:hunter2@host",
		"ssh://me:hunter2@host:x/srv",
		"ssh://me:hun@ter2@host/srv",
		"ssh://:hunter2@host/srv",
		"SSH://me:hunter2@host/srv",
		"http://me:hunter2@host/srv",
		"me:hunter2@host:/srv",
	} {
		got, err := ParseSSH(raw)
		switch {
		case err == nil:
			t.Errorf("ParseSSH(%q) = %+v, want a refusal", raw, got)
		case !strings.Contains(err.Error(), "holds a password"):
			t.Errorf("ParseSSH(%q): %v", raw, err)
		case strings.Contains(err.Error(), "hun") || strings.Contains(err.Error(), "ter2"):
			t.Errorf("ParseSSH(%q) repeats the password: %v", raw, err)
		}
	}
}

// A target built by hand is held to what a parsed one is.
func TestSSHTargetCheck(t *testing.T) {
	for _, tc := range []SSHTarget{
		{Path: "/srv"},
		{Host: "-x", Path: "/srv"},
		{Host: "h", Path: "srv"},
		{Host: "h", Path: ""},
		{Host: "h", Path: "/srv", Home: true},
		{Host: "h", Path: "/a'b"},
		{Host: "h", Port: "x", Path: "/srv"},
		{Host: "h", User: "a@b", Path: "/srv"},
	} {
		if err := tc.check(); err == nil {
			t.Errorf("%+v passed the check", tc)
		}
	}
}

// Every value the quoting takes reaches a script as it is, through the
// outer quoting, in the shells there are.
func TestShellQuoting(t *testing.T) {
	values := []string{
		"plain", "", "two words", "$HOME", "`id`", "$(id)", "a;b|c&d", `say "it"`,
		"*?[x]", "~", "-n", "a=b", "<>", "{a,b}", "über", "#x", "100%", "a  b ",
	}
	shells := []string{"sh", "bash", "dash", "zsh", "fish", "csh", "tcsh"}
	var found int
	for _, shell := range shells {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		found++
		for _, v := range values {
			q, err := shellQuote("value", v)
			if err != nil {
				t.Fatalf("shellQuote(%q): %v", v, err)
			}
			cmd := shellCommand("v=" + q + `; printf %s "$v"`)
			out, err := exec.Command(path, "-c", cmd).Output()
			if err != nil || string(out) != v {
				t.Errorf("%s: %q came back as %q, %v", shell, v, out, err)
			}
		}
	}
	if found == 0 {
		t.Skip("no shell to run")
	}
	for _, v := range []string{"a'b", "a!b", `a\b`, "a\nb", "a\x00b", "\x1b[0m", "\xff"} {
		if q, err := shellQuote("value", v); err == nil {
			t.Errorf("shellQuote(%q) = %q, want a refusal", v, q)
		}
	}
}

func TestSSHArgsAndEnvironment(t *testing.T) {
	want := []string{
		"-T", "-o", "BatchMode=yes", "-o", "ServerAliveInterval=15", "-o", "ForwardAgent=no",
		"-o", "ForwardX11=no", "-o", "ClearAllForwardings=yes", "-o", "RequestTTY=no",
		"-o", "RemoteCommand=none", "-o", "PermitLocalCommand=no", "-o", "ControlMaster=no",
	}
	got := sshArgs(SSHTarget{User: "me", Host: "host", Port: "2222", Path: "/srv"}, "echo 'a b'")
	all := append(slices.Clone(want), "-p", "2222", "--", "me@host", `sh -c 'echo '\''a b'\'''`)
	if !slices.Equal(got, all) {
		t.Errorf("sshArgs = %q\nwant %q", got, all)
	}
	got = sshArgs(SSHTarget{Host: "::1", Path: "/srv"}, "true")
	all = append(slices.Clone(want), "--", "::1", "sh -c 'true'")
	if !slices.Equal(got, all) {
		t.Errorf("sshArgs = %q\nwant %q", got, all)
	}

	environ := []string{
		"HOME=/home/me", "PATH=/bin", "SSH_AUTH_SOCK=/a", "USER=me", "LANG=C.UTF-8",
		"LANGUAGE=en", "LC_ALL=C", "ANTHROPIC_API_KEY=secret", "AWS_PROFILE=x",
		"SSH_ASKPASS=/x", "DISPLAY=:0", "LD_PRELOAD=/x", "broken",
	}
	env := sshEnviron(environ, []string{"AWS_PROFILE=dev"})
	wantEnv := []string{
		"HOME=/home/me", "PATH=/bin", "SSH_AUTH_SOCK=/a", "USER=me", "LANG=C.UTF-8",
		"LANGUAGE=en", "LC_ALL=C", "AWS_PROFILE=dev",
	}
	if !slices.Equal(env, wantEnv) {
		t.Errorf("sshEnviron = %q, want %q", env, wantEnv)
	}
	if env := sshEnviron(nil, nil); env == nil || len(env) != 0 {
		t.Errorf("sshEnviron of nothing = %#v; a nil one would give ssh this process's environment", env)
	}
}
