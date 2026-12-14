package connect

import (
	"testing"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
)

// TestKeepAliveIsTheServersKeepAlive checks the client's ping interval is
// the server's, which offer.Handler's idle limit is set beside. connect
// cannot import offer outside its tests, so the two are held equal here.
func TestKeepAliveIsTheServersKeepAlive(t *testing.T) {
	if KeepAlive != offer.KeepAlive {
		t.Errorf("KeepAlive is %v, offer.KeepAlive is %v; they must be equal", KeepAlive, offer.KeepAlive)
	}
}
