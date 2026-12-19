package check

import (
	"fmt"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

// maxServiceOutput is the most bytes of a service's last output a sentence carries.
const maxServiceOutput = 2 << 10

// ServiceSentences is the model-facing text of the typed service failures in err
// (workspace.ServiceErrors): one fixed sentence for each, in order, never the maker's own
// words. have are the names of the services the place has, and known says whether they are
// known; they end the sentence of a plan that names a service the place lacks. ok is false
// when err holds no typed failure, and the caller says what it says of any other error.
func ServiceSentences(err error, have []string, known bool) (text string, ok bool) {
	errs := workspace.ServiceErrors(err)
	if len(errs) == 0 {
		return "", false
	}
	var lines []string
	seenMany := false
	for _, e := range errs {
		switch e.Kind {
		case workspace.ServiceImageNotListed:
			lines = append(lines, fmt.Sprintf("service %s: image %q is not in the box's list of service images (services.images)", clean.Text(e.Service), clean.Text(e.Image)))
		case workspace.ServiceImageMissing:
			lines = append(lines, fmt.Sprintf("service %s: image %q is not on the host; pull it on the host first", clean.Text(e.Service), clean.Text(e.Image)))
		case workspace.ServiceNotReady:
			l := fmt.Sprintf("service %s did not become ready (%s)", clean.Text(e.Service), clean.Text(string(e.State)))
			if out := clipTail(e.Output, maxServiceOutput); strings.TrimSpace(out) != "" {
				l += "; its last output:\n" + clean.Block(out)
			}
			lines = append(lines, l)
		case workspace.ServiceTooMany:
			if !seenMany {
				lines = append(lines, "too many services are held by this box; end a place or a peer first")
			}
			seenMany = true
		case workspace.ServiceUnknown:
			l := fmt.Sprintf("the check names service %q, which this place does not have", clean.Text(e.Service))
			if known {
				l += "; " + servicesAre(have)
			}
			lines = append(lines, l)
		default:
			continue
		}
	}
	if len(lines) == 0 {
		return "", false
	}
	return strings.Join(lines, "\n"), true
}

// clipTail is the last n bytes of s, starting at a rune.
func clipTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for len(s) > 0 && !isRuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
