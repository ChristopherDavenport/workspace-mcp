package language

// What a call may start travels on its arguments. A claim that names a server
// start binds the pair, or none, into the stamp of its rewrite, signed as the
// file tools' stamps are, and the call starts no other. A client that asks for
// claims and does not apply their rewrite starts no server: its calls have no
// stamp, and in a session that has been asked for a claim such a call starts
// nothing.

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

var (
	errUnnamed   = errors.New("the server is not started: it was not among what this call was asked about; call again")
	errNoRoom    = errors.New("the server is not started: another would be ended to make room for it, and this call was not asked about that; call again")
	errNotAsked  = errors.New("nothing is stopped: there is a server this call was not asked about; call again")
	errUnstamped = errors.New("nothing is started: this call came without its stamp, and this session asks before a server starts")
)

// startsKey carries, in a call's context, its starts.
type startsKey struct{}

// starts are the pairs a call may start: those its stamp names, or none for a
// call that came without one.
type starts struct {
	stamped bool
	pairs   []string
	room    bool // the claim said another server may be ended for them
}

// sealed is what a stamp holds: the file claim's own stamp ("" for
// language_server, whose stop is sealed as its start is), the pairs the claim named, and whether it named ending another.
type sealed struct {
	File  string   `json:"file,omitempty"`
	Pairs []string `json:"pairs,omitempty"`
	Room  bool     `json:"room,omitempty"`
}

// serverScope is what a language_server stamp is bound to: the action, ecosystem and dir
// the call names. A file tool's is bound to the tool's name.
func serverScope(in serverArgs) string {
	return fmt.Sprintf("%s %s %q %q", toolServer, in.Action, in.Ecosystem, strings.Trim(in.Dir, "/"))
}

// sealArgs is args with their stamp, whatever it was, set to one that holds s
// for a call of scope.
func sealArgs(args json.RawMessage, scope string, s sealed) (json.RawMessage, error) {
	payload, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return tools.WithStamp(args, base64.RawURLEncoding.EncodeToString(payload)+"."+tools.Sign(scope+"\x00"+string(payload)))
}

// unseal reads a stamp that sealArgs made for scope; false for any other.
func unseal(scope, stamp string) (s sealed, ok bool) {
	body, mac, _ := strings.Cut(stamp, ".")
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || !hmac.Equal([]byte(mac), []byte(tools.Sign(scope+"\x00"+string(payload)))) {
		return s, false
	}
	return s, json.Unmarshal(payload, &s) == nil
}

// may is ctx for a call of scope that came with stamp, holding what it may start,
// and the file claim's own stamp. A stamp that does not verify is refused. A call
// with none, in a session never asked for a claim, is a plain client's and is not
// limited.
func (t *toolkit) may(ctx context.Context, scope, stamp string) (context.Context, string, error) {
	if stamp == "" {
		if t.claimed.Load() {
			ctx = context.WithValue(ctx, startsKey{}, starts{})
		}
		return ctx, "", nil
	}
	s, ok := unseal(scope, stamp)
	if !ok {
		return ctx, "", tools.ErrTouched
	}
	return context.WithValue(ctx, startsKey{}, starts{stamped: true, pairs: s.Pairs, room: s.Room}), s.File, nil
}

// check is ctx for a call of the tool name that came with stamp (may), once the
// file claim's stamp under it still holds for file.
func (t *toolkit) check(ctx context.Context, name, def, file, stamp string) (context.Context, error) {
	ctx, claimed, err := t.may(ctx, name, stamp)
	if err != nil {
		return ctx, err
	}
	return ctx, t.files.CheckFile(name, def, file, claimed)
}
