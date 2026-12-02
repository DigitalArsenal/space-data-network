package syncwire

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/datasync"
)

// A walk whose snapshot changed answers with its own stable code and HTTP 409
// on every wire (the scan route, flatsql-sync), so a reader can tell "restart
// the walk" from "the read failed" (stack #1569).
func TestClassifySnapshotChanged(t *testing.T) {
	err := fmt.Errorf("%w: served 100 of the snapshot's 600 records; restart from the first page", datasync.ErrSnapshotChanged)
	if datasync.SnapshotChangedCode != "snapshot_changed" {
		t.Fatalf("the wire code changed: %q", datasync.SnapshotChangedCode)
	}
	f := Classify(err)
	if f.Code != datasync.SnapshotChangedCode || f.HTTPStatus != http.StatusConflict || f.Status != QRPStatusError {
		t.Fatalf("Classify(snapshot changed) = %+v", f)
	}
}
