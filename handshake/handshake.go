// Package handshake is the capability a workspace-mcp server says of
// itself at initialize, and the one a client says it asks: what the server
// offers (its tool sets, its tools and the workspace they act in) and what
// the client asks of it (a read limit, a box). It is the wire's vocabulary
// only, so a relay can name it without the server or the client: its
// imports are the standard library and agentworkspace's
// mcpworkspace/wire, and nothing else.
//
// The capability travels as an experimental capability of the MCP
// initialize result (the server's offering) and request (the client's
// asks), under Key. Its value is plain JSON. The helpers put it in, and
// read it back, as a map[string]any, the shape the MCP go-sdk uses for
// its experimental capabilities, so this package takes no go-sdk type.
//
// It is the executor capability a harness's executor offered before the
// move to workspace-mcp, renamed and reshaped for it: a tool set (SetID)
// replaces an extension, and a tool names the set it came from (Tool.Set).
// Experimental: it follows the workspace offering of workspace-mcp's
// design and changes with it.
package handshake

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace/wire"
)

// Key is the experimental capability under which a server offers its
// workspace, and a client asks of it.
const Key = "io.github.christopherdavenport.workspace/offering"

// Version is the version of Key's value. A reader refuses an offering of
// another version.
const Version = 1

// MakerRecordNS is the namespace of the record beside an error of the maker
// offering's tools and of a box's place tools: the partial result, whether
// the mode is unsupported and the reason of a refusal. Server and client name
// it, so it is here; package maker's RecordNS is the same.
const MakerRecordNS = "workspace-mcp.maker"

// OldKey is the key of dax's executor capability before the move to
// workspace-mcp. A server that offers only this is refused by a reader,
// with ErrOldExecutor.
const OldKey = "io.github.christopherdavenport.dax/executor"

// ErrOldExecutor is what reading an offering gets when the server offers
// only OldKey: an executor from dax before the move, which must be
// upgraded to a server built on workspace-mcp.
var ErrOldExecutor = errors.New("an executor from dax before workspace-mcp; upgrade it")

// ErrNoOffering is what reading an offering gets when the server offers
// neither Key nor OldKey.
var ErrNoOffering = errors.New("the server gives no " + Key + " capability")

// Offering is the server's capability: its workspace, the tool sets it
// serves and the tools in the order they run in process. A client reads
// it at initialize and binds what it names.
type Offering struct {
	// Version is Version, the version of this value.
	Version int `json:"version"`
	// Descriptor is the workspace the tools act in, as the session records
	// it.
	Descriptor Descriptor `json:"descriptor"`
	// Project is the project's identity where the descriptor's ref is not
	// it: a box's name, the same however often it is made again, beside
	// the image digest its ref names. Empty when the ref is the identity.
	Project string `json:"project,omitempty"`
	// Sets are the tool sets the server serves, in order, whether or not
	// each built any tool.
	Sets []SetID `json:"sets"`
	// Tools are the tools in the order they run in process.
	Tools []Tool `json:"tools"`
	// Files names how the workspace's files are read; nil when the server
	// does not serve them.
	Files *Files `json:"files,omitempty"`
	// Start says the server starts processes for the session (the process
	// methods) and bounds them; nil when it does not.
	Start *wire.Bounds `json:"start,omitempty"`
	// Servers says the server's workspace offers MCP servers of its own,
	// which the server methods list and start.
	Servers bool `json:"servers,omitempty"`
	// ServersDigest is the digest of the whole declaration of those
	// servers, commands and variables included, which the listing does not
	// say (ServersDigest, the function, says its form). It is empty when the
	// server gives none: a server that declares none, an older one, or one
	// whose workspace does not say how its servers are declared. It tells a
	// client that an honest server's declaration changed; a server can say
	// anything.
	ServersDigest string `json:"serversDigest,omitempty"`
	// MaxReadBytes is the most bytes of a file the session's tools read;
	// zero means the server's own default.
	MaxReadBytes int64 `json:"maxReadBytes,omitempty"`
	// Box is what a box host in front of the server resolved for the
	// session: the profile and each unit's envelope. A server sets it
	// never; a box host adds it to the answer it gives.
	Box json.RawMessage `json:"box,omitempty"`
	// Hold says the session has the hold it asked for (Asked.Hold), and
	// whether it was found or is new. nil when the client asked for none, or
	// the server offers none: the session's tools then end with its
	// connection.
	Hold *Hold `json:"hold,omitempty"`
}

// Asked is the client's capability: what the session asks of the server,
// under Key in the client's experimental capabilities at initialize.
type Asked struct {
	// MaxReadBytes is the session's read limit; zero asks for the default.
	// The server caps it at its own ceiling.
	MaxReadBytes int64 `json:"maxReadBytes,omitempty"`
	// Box is the box the session asks a box host for. The server in the
	// box reads nothing of it.
	Box json.RawMessage `json:"box,omitempty"`
	// Sets are the IDs of the harness sets (SetID.Harness) the client asks
	// for. A set marked for the harness is served to a session only when the
	// session names it here; a client that says nothing gets none. A server
	// that does not know the member serves what it served before, which holds
	// no harness set.
	Sets []string `json:"sets,omitempty"`
	// Hold asks that what the session keeps, its tools, the processes they
	// started and their tasks, outlast the connection (AskedHold). A server
	// that offers no holds ignores the member, and its offering has none
	// (Offering.Hold).
	Hold *AskedHold `json:"hold,omitempty"`
}

// AskedHold is the hold a session asks for. A later connection that asks for
// the same one gets the same tools and finds the tasks under their own ids.
// Only the connection's own calls end with it. One connection has a hold at a
// time: a new one takes it over from one still open, which is closed. It must
// ask for the harness sets the hold was made with and take tasks or not as the
// one that made it did, or it is refused; it reads files up to the hold's own
// read limit, which its offering says.
//
// The id is no secret: whoever may connect to the server may take, or end, any
// hold whose id it names.
type AskedHold struct {
	// ID is the client's choice: 1 to MaxHoldID bytes, with no control
	// character.
	ID string `json:"id"`
	// Client is an id the client makes for itself and sends on each of its
	// connections, at most MaxHoldID bytes. It tells the client's own joins
	// from another's.
	Client string `json:"client,omitempty"`
	// Again says the client joins again, after its connection was lost. When
	// the hold was last joined by another client, it is refused (HoldTaken),
	// and the one that has it is left alone. Without it, as from a program that
	// takes a session up from its record, the join takes the hold over.
	Again bool `json:"again,omitempty"`
}

// MaxHoldID is the most bytes of a hold's id, and of a client's.
const MaxHoldID = 128

// Hold is what a server says of the hold a session has.
type Hold struct {
	// ID is the id the client asked for.
	ID string `json:"id"`
	// Found says the server had the hold: its tools, processes and tasks are
	// as they are now. False, the hold is new, and no task or process of an
	// earlier one under this id is here.
	Found bool `json:"found"`
	// IdleMs is how long, in milliseconds, the server keeps the hold with no
	// connection and nothing to keep. It is also how long after the last
	// connection leaves the result of ended work is kept, when a connection that
	// had the hold sent a request after the work ended. Whether a result was
	// read is not asked.
	IdleMs int64 `json:"idleMs"`
	// WorkingMs is how long it keeps the hold with no connection while work
	// runs, after which the work is ended; and how long from its end the result
	// of work is kept that no connection has sent a request after, so that what
	// ends in the night is there in the morning. A connection that stays is kept no result
	// longer than that. Zero is no bound on running work; an ended result is
	// still kept no longer than a day, or IdleMs where that is longer.
	WorkingMs int64 `json:"workingMs"`
}

// The reasons a refusal about a hold carries, which a client reads without
// matching text (Refusal).
const (
	// HoldTaken: another connection has the hold now.
	HoldTaken = "hold-taken"
	// HoldTerms: the hold was made for other harness sets, or for a session
	// that differs in taking tasks.
	HoldTerms = "hold-terms"
	// HoldCap: the server has as many holds as it may, and this one is new.
	HoldCap = "hold-cap"
	// HoldID: the ask's ids are not ids.
	HoldID = "hold-id"
	// HoldEnded: the hold this session had was ended.
	HoldEnded = "hold-ended"
	// HoldServer: the work is held by a server of another version or other
	// options, which does not give way while work runs.
	HoldServer = "hold-server"
	// HoldUnreachable: the server could not reach, or start, what holds the
	// work. Unlike the others it may pass, and a client tries again.
	HoldUnreachable = "hold-unreachable"
)

// Refusal is the data of the JSON-RPC error a server refuses a hold with.
type Refusal struct {
	Reason string `json:"reason"`
}

// HoldEndMethod is the request that ends a hold and the work it holds, for a
// client that has given the workspace up: parameters {"hold": id}, result
// {"ended": bool}, false when the server has no such hold. A server that
// offers no holds does not serve it. Any session of the server may send it for
// any id.
const HoldEndMethod = "workspace/hold/end"

// AsksSet says the client asks for the harness set with the ID.
func (a Asked) AsksSet(id string) bool { return slices.Contains(a.Sets, id) }

// Descriptor is a workspace's identity on the wire: what kind of
// workspace it is and where it is.
type Descriptor struct {
	// Kind is the kind of workspace, such as local, container or remote.
	Kind string `json:"kind"`
	// Ref is the workspace's reference, such as a container's image digest.
	Ref string `json:"ref,omitempty"`
	// Host and Instance are the machine and the file system's instance
	// (agentworkspace RFC 0001 section 12), which the session records.
	Host     string `json:"host,omitempty"`
	Instance string `json:"instance,omitempty"`
	// Root is the directory the tools act in.
	Root string `json:"root"`
}

// SetID names a tool set and its revision, as a set's builder reports
// them. A tool names the set it came from by ID.
type SetID struct {
	// ID is the set's identity, such as workspace-mcp/standard.
	ID string `json:"id"`
	// Version is the set's revision, such as 1.
	Version string `json:"version"`
	// Harness says the set is the harness's, not a model's: it is served to
	// a session, listed and offered, only when the session asked for it by
	// ID (Asked.Sets). A reader that does not know the member sees a set.
	Harness bool `json:"harness,omitempty"`
}

// Tool is what the offering says of one tool.
type Tool struct {
	// Name is the tool's name as the model calls it.
	Name string `json:"name"`
	// Set is the ID of the tool set the tool came from.
	Set string `json:"set"`
	// ReadOnly says the tool only looks at the workspace.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Facts says the tool makes a facts claim (agenttool.Factual).
	Facts bool `json:"facts,omitempty"`
	// Strict says the tool's arguments are checked against its schema.
	Strict bool `json:"strict,omitempty"`
}

// Serves says the offering names a set with the ID: a harness set only when the
// session asked for it, since the offering a session is given leaves out the rest.
func (o Offering) Serves(id string) bool {
	return slices.ContainsFunc(o.Sets, func(s SetID) bool { return s.ID == id })
}

// Files says the workspace's files are served, read-only, as MCP
// resources under URITemplate (wire.FilesURITemplate).
type Files struct {
	// URITemplate is the resource template the files are served under.
	URITemplate string `json:"uriTemplate"`
}

// WithOffering is exp with o under Key. It copies exp and leaves it as
// it was; a nil exp gives a map with only the offering.
func WithOffering(exp map[string]any, o Offering) map[string]any {
	out := maps.Clone(exp)
	if out == nil {
		out = map[string]any{}
	}
	out[Key] = o
	return out
}

// OfferingFrom reads the offering from exp, a server's experimental
// capabilities. It returns ErrOldExecutor when exp holds only OldKey, and
// ErrNoOffering when it holds neither. An offering whose value is not
// one, or whose version is not Version, is an error that names Key.
func OfferingFrom(exp map[string]any) (Offering, error) {
	v, ok := exp[Key]
	if !ok {
		if _, old := exp[OldKey]; old {
			return Offering{}, ErrOldExecutor
		}
		return Offering{}, ErrNoOffering
	}
	var o Offering
	if err := decode(v, &o); err != nil {
		return Offering{}, fmt.Errorf("%s: %w", Key, err)
	}
	if o.Version != Version {
		return Offering{}, fmt.Errorf("%s version %d; this client reads version %d", Key, o.Version, Version)
	}
	return o, nil
}

// WithAsked is exp with a under Key, a client's capabilities. It copies
// exp and leaves it as it was; a nil exp gives a map with only the ask.
func WithAsked(exp map[string]any, a Asked) map[string]any {
	out := maps.Clone(exp)
	if out == nil {
		out = map[string]any{}
	}
	out[Key] = a
	return out
}

// AskedFrom reads a client's ask from exp, its experimental capabilities
// at initialize. ok is false when exp says nothing under Key, as an older
// client's does; a value that is not an ask is an error that names Key.
func AskedFrom(exp map[string]any) (a Asked, ok bool, err error) {
	v, ok := exp[Key]
	if !ok {
		return Asked{}, false, nil
	}
	if err := decode(v, &a); err != nil {
		return Asked{}, false, fmt.Errorf("%s: %w", Key, err)
	}
	return a, true, nil
}

// decode reads v, a value of an experimental capability as go-sdk holds
// it (a struct a caller set, or the decoded JSON), into dst, through its
// JSON form.
func decode(v any, dst any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
