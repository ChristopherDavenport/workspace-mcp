package box

// The stable reason codes of the peer-place refusals: over the wire (connect.Reason), in process
// (ConnectDerived and errors.Is on the sentinels) and as a response header over HTTP. The
// sentences are not what is tested here.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// reasonOfCall is the reason a call's refusal carries over the wire, "" when it succeeded, and
// "?" for a refusal with none.
func reasonOfCall(t *testing.T, r *connect.Remote, tool, args string) string {
	t.Helper()
	res, err := r.Call(bounded(t), call(tool, args))
	if err == nil {
		_ = res
		return ""
	}
	if got := connect.Reason(err); got != "" {
		return got
	}
	return "?"
}

func TestARefusalOfThePeerToolsCarriesItsReasonOverTheWire(t *testing.T) {
	k := newPeerKit(t, func(o *Options) { o.Peers.Max = 3 })
	r := clientAsking(t, k.srv, askHarness...)
	p := &psession{cli: cli{t: t, r: r}}
	p.must("make", `{}`)
	other := clientAsking(t, k.srv, askHarness...)
	(&psession{cli: cli{t: t, r: other}}).must("make", `{}`)
	_, fresh := mintToken(t)
	want := func(what, got, code string) {
		t.Helper()
		if got != code {
			t.Errorf("%s: reason %q, want %q", what, got, code)
		}
	}
	// derive and its verifier.
	d1 := k.deriveOver(r)
	want("derive: malformed", reasonOfCall(t, r, "derive", `{"verifier":"abc"}`), ReasonVerifierMalformed)
	want("derive: empty", reasonOfCall(t, r, "derive", `{"verifier":"`+verifierOf("")+`"}`), ReasonVerifierEmpty)
	want("derive: taken", reasonOfCall(t, r, "derive", `{"verifier":"`+verifierOf(d1.Secret)+`"}`), ReasonVerifierTaken)
	k.deriveOver(r)
	k.deriveOver(r)
	want("derive: cap", reasonOfCall(t, r, "derive", `{"verifier":"`+fresh+`"}`), ReasonCap)

	// reissue.
	want("reissue: unknown", reasonOfCall(t, r, "reissue", reissueArgsFor("p9", fresh)), ReasonUnknownHandle)
	want("reissue: another parent's handle", reasonOfCall(t, other, "reissue", reissueArgsFor("p1", fresh)), ReasonUnknownHandle)
	want("reissue: malformed", reasonOfCall(t, r, "reissue", reissueArgsFor("p1", "zz")), ReasonVerifierMalformed)
	want("reissue: taken", reasonOfCall(t, r, "reissue", reissueArgsFor("p1", verifierOf(d1.Secret))), ReasonVerifierTaken)
	child, err := k.connectDerived(d1.Secret)
	if err != nil {
		t.Fatal(err)
	}
	want("reissue: in use", reasonOfCall(t, r, "reissue", reissueArgsFor("p1", fresh)), ReasonInUse)
	want("bring: working", reasonOfCall(t, r, "bring", `{"handle":"p1"}`), ReasonInUse)
	want("bring: offered", reasonOfCall(t, r, "bring", `{"handle":"p2"}`), ReasonNotReturned)
	want("bring: unknown", reasonOfCall(t, r, "bring", `{"handle":"p9"}`), ReasonUnknownHandle)
	want("drop: unknown", reasonOfCall(t, r, "drop", `{"handle":"p9"}`), ReasonUnknownHandle)
	(&psession{cli: cli{t: t, r: child}}).must("return", `{}`)
	want("reissue: held", reasonOfCall(t, r, "reissue", reissueArgsFor("p1", fresh)), ReasonHeld)
	p.must("bring", `{"handle":"p1"}`)
	want("reissue: brought", reasonOfCall(t, r, "reissue", reissueArgsFor("p1", fresh)), ReasonBrought)
	p.must("drop", `{"handle":"p2"}`)
	want("reissue: gone", reasonOfCall(t, r, "reissue", reissueArgsFor("p2", fresh)), ReasonGone)
	want("drop: gone", reasonOfCall(t, r, "drop", `{"handle":"p2"}`), ReasonGone)
	want("bring: gone", reasonOfCall(t, r, "bring", `{"handle":"p2"}`), ReasonGone)
	// A success has no reason, and an error that is not a refusal of these has none.
	want("a success", reasonOfCall(t, r, "status", `{}`), "")
}

func TestAMakerThatKeepsNoPeersRefusesDeriveWithNotServed(t *testing.T) {
	r := clientAsking(t, newBox(t, testOptions(newFakeMaker(t))), askHarness...)
	(&psession{cli: cli{t: t, r: r}}).must("make", `{}`)
	_, v := mintToken(t)
	if got := reasonOfCall(t, r, "derive", `{"verifier":"`+v+`"}`); got != ReasonNotServed {
		t.Errorf("reason %q", got)
	}
}

func TestAFailedRecordWriteIsRefusedWithItsReason(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.restingChild(a, "w.txt")
	mkdirTmp(t, k.peersFile()+".tmp")
	_, v := mintToken(t)
	res, err := a.r.Call(bounded(t), call("reissue", reissueArgsFor("p1", v)))
	_ = res
	if got := connect.Reason(err); got != ReasonRecordWriteFailed {
		t.Errorf("reason %q (%v)", got, err)
	}
}

// In process, ConnectDerived's refusal is ErrSecret and also the sentinel of its reason; the
// same token over HTTP is a 403 with the reason in the header.
func TestAPlaceTokenThatOpensNothingSaysWhyToItsHolder(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	parent := k.parent()
	d := k.derive(parent)
	if _, err := k.connectDerived("a token no one has"); !errors.Is(err, ErrSecret) || !errors.Is(err, ErrUnknownToken) || connect.Reason(err) != ReasonUnknownToken {
		t.Errorf("an unknown token: %v", err)
	}
	child := k.mustDial(d.Secret)
	_ = child
	_, err := k.connectDerived(d.Secret)
	if !errors.Is(err, ErrSecret) || !errors.Is(err, ErrInUse) || errors.Is(err, ErrHeld) || connect.Reason(err) != ReasonInUse {
		t.Errorf("a token in use: %v", err)
	}
	if !strings.Contains(err.Error(), "this token opens nothing") || strings.Contains(err.Error(), d.Secret) {
		t.Errorf("the sentence: %v", err)
	}
	// Over HTTP: 403 and the header.
	req, _ := http.NewRequest(http.MethodPost, k.ts.URL, strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+d.Secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get(ReasonHeader) != ReasonInUse {
		t.Errorf("over HTTP: %d, reason %q", resp.StatusCode, resp.Header.Get(ReasonHeader))
	}
	// A session refuses another bearer, saying so.
	id := k.initSession(testToken)
	creq, _ := http.NewRequest(http.MethodPost, k.ts.URL, strings.NewReader(listBody))
	creq.Header.Set("Content-Type", "application/json")
	creq.Header.Set("Accept", "application/json, text/event-stream")
	creq.Header.Set("Authorization", "Bearer "+d.Secret)
	creq.Header.Set(sessionHeader, id)
	cresp, err := http.DefaultClient.Do(creq)
	if err != nil {
		t.Fatal(err)
	}
	cresp.Body.Close()
	if cresp.StatusCode != http.StatusForbidden || cresp.Header.Get(ReasonHeader) != ReasonWrongBearer {
		t.Errorf("a wrong bearer: %d, reason %q", cresp.StatusCode, cresp.Header.Get(ReasonHeader))
	}
}

func TestEverySentinelMatchesItsOwnCodeOnly(t *testing.T) {
	all := []*reasonError{ErrUnknownHandle, ErrHeld, ErrInUse, ErrGone, ErrBrought, ErrVerifierTaken, ErrVerifierMalformed, ErrVerifierEmpty, ErrRecordWriteFailed, ErrCap, ErrNotServed, ErrNotDerivable, ErrUnknownToken, ErrNotReturned, ErrKept}
	for _, a := range all {
		wrapped := withReason(a.code, errors.New("a sentence"))
		for _, b := range all {
			if got := errors.Is(wrapped, b); got != (a == b) {
				t.Errorf("%s is %s: %v", a.code, b.code, got)
			}
		}
	}
	var _ sdk.Transport
	var _ = context.Background
}
