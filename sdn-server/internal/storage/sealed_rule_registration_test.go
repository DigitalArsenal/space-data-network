package storage

// A standard whose sealed field an extraction rule reads (format2.
// ErrSealedRuleField) is left unregistered on a bounded and an unlimited
// stream store alike: the node starts, every write to it is refused with that
// error, and a statement naming it is an error. Any other refusal of an
// unlimited registration still aborts before the store is promoted.

import (
	"errors"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/encfield"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format2"
	"github.com/spacedatanetwork/sdn-server/internal/storage/format4"
)

func sealPNMFileID(t *testing.T) {
	t.Helper()
	encfield.RegisterSchema("PNM", []encfield.FieldSpec{{Name: "FILE_ID", FieldID: 4}})
	t.Cleanup(func() { encfield.RegisterSchema("PNM", nil) })
}

func TestSealedRuleRefusalsNameTheStandard(t *testing.T) {
	v, err := sds.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := SealedRuleRefusals(v); len(got) != 0 {
		t.Fatalf("embedded standards refused: %+v", got)
	}
	sealPNMFileID(t)
	got := SealedRuleRefusals(v)
	if len(got) != 1 || got[0].Schema != "PNM.fbs" || !errors.Is(got[0].Err, format2.ErrSealedRuleField) {
		t.Fatalf("sealed PNM.FILE_ID: %+v", got)
	}
}

// refusingAPI is the engine with ValidateType refusing one type: a second,
// different refusal in the same registration.
type refusingAPI struct {
	format4.API
	refuse string
}

func (r refusingAPI) ValidateType(spec format4.TypeSpec) error {
	if spec.TypeName() == r.refuse {
		return errors.New("injected: an invalid type spec")
	}
	return r.API.ValidateType(spec)
}

