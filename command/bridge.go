package command

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/internal/redact"
)

// Bridge is the bridge command: it speaks MCP over standard input and output and
// streamable HTTP to the server at a URL, relaying the messages as they are, so
// that a server reached by URL can be run as a command inside a workspace, over
// that workspace's network, with a token read there. It runs until standard input
// or ctx ends, then ends the HTTP session. It returns the exit status: 0 for
// success, 1 for a connection that failed and 2 for a usage error, a token or a
// URL that cannot be used among them.
//
// The token goes to the URL's origin only, and is replaced in what the bridge
// writes. Its errors name that origin, never the URL's path or query.
func Bridge(ctx context.Context, args []string, std Stdio, o Options) int {
	name := o.name() + " bridge"
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(std.Err)
	tokenEnv := flags.String("token-env", "", "the environment variable that holds the token, sent as a Bearer token to the URL's origin")
	tokenFile := flags.String("token-file", "", "the file that holds the token, in place of --token-env")
	flags.Usage = func() {
		fmt.Fprintf(std.Err, "Usage: %s [--token-env NAME | --token-file F] URL\n\nRelays MCP between standard input and output and the streamable HTTP server at URL.\n", name)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	// An argument is never printed: a URL may hold keys.
	if flags.NArg() != 1 {
		fmt.Fprintf(std.Err, "%s: want one URL, after the flags\n", name)
		return 2
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	var token, source string
	var err error
	// What is not a name, or is a URL, may be the URL or the token given in the
	// wrong place, so it is not printed.
	env, file := *tokenEnv, *tokenFile
	if env != "" && !variableName.MatchString(env) {
		env = "(not a variable name)"
	}
	if strings.Contains(file, "://") {
		file = "(a URL)"
	}
	switch {
	case given["token-env"] && given["token-file"]:
		err = fmt.Errorf("--token-env %s and --token-file %s both give the token; give one", env, file)
	case given["token-env"]:
		source = "the variable " + env
		token, err = usableToken(source, os.Getenv(*tokenEnv))
	case given["token-file"]:
		source = "the file " + file
		var data []byte
		if data, err = os.ReadFile(*tokenFile); err != nil {
			var path *fs.PathError
			if file != *tokenFile && errors.As(err, &path) {
				err = fmt.Errorf("%s: %w", file, path.Err)
			}
			err = fmt.Errorf("--token-file: %w", err)
		} else {
			token, err = usableToken(source, string(data))
		}
	}
	if err != nil {
		fmt.Fprintf(std.Err, "%s: %v\n", name, err)
		return 2
	}
	raw := flags.Arg(0)
	u, err := url.Parse(raw)
	// The error of url.Parse quotes the URL whole, so it is not passed on.
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.ContainsFunc(raw, unicode.IsSpace) {
		fmt.Fprintf(std.Err, "%s: the URL is not an http or https URL with a host\n", name)
		return 2
	}
	hidden := redact.New(nil)
	if token != "" {
		hidden = redact.New(map[string]string{"token": token})
	}
	unauthorized := "the server at " + shownOrigin(u) + " answered 401 Unauthorized: "
	switch {
	case source == "":
		unauthorized += "it wants a token, which --token-env or --token-file gives"
	case given["token-env"]:
		// A variable is what this process was started with, which serve read once.
		unauthorized += "it refuses the token in " + source + "; a new value is read only when what serves the workspace is started again with it"
	default:
		unauthorized += "it refuses the token in " + source + ", which is read again at the next start"
	}
	b := &bridge{url: u, secrets: hidden, unauthorized: unauthorized, retry: bridgeRetry, noteWait: bridgeNoteWait, streamWait: bridgeStreamWait, refusedWait: bridgeRefusedWait, maxEvent: sdk.DefaultMaxEventSize, out: std.Out, errw: std.Err, name: name}
	if err := b.run(ctx, std.In, token); err != nil {
		b.log("%s", b.say(err))
		return 1
	}
	return 0
}

// usableToken is value, read from source, as a token: less one newline at its
// end. An error names the source and never the value.
func usableToken(source, value string) (string, error) {
	if v, ok := strings.CutSuffix(value, "\n"); ok {
		value = strings.TrimSuffix(v, "\r")
	}
	switch {
	case value == "":
		return "", fmt.Errorf("no token: %s is empty or not set", source)
	case strings.ContainsFunc(value, unicode.IsControl):
		return "", fmt.Errorf("the token in %s has a control character, such as a second line, which no header takes", source)
	}
	if err := redact.Check(value); err != nil {
		return "", fmt.Errorf("the token in %s %w", source, err)
	}
	return value, nil
}

// variableName is a variable's name as a shell takes one.
var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// shownOrigin is what of a URL an error may name.
func shownOrigin(u *url.URL) string { return u.Scheme + "://" + u.Host }

// urlInText is a URL written in an error's text.
var urlInText = regexp.MustCompile(`https?://\S+`)

// originsOnly is s with each URL in it cut to its origin: Go's url.Error, and
// what quotes one, print the path and the query.
func originsOnly(s string) string {
	return urlInText.ReplaceAllStringFunc(s, func(m string) string {
		whole := strings.TrimRight(m, `":,;)`)
		u, err := url.Parse(whole)
		if err != nil {
			return "(a URL)" + m[len(whole):]
		}
		return shownOrigin(u) + m[len(whole):]
	})
}
