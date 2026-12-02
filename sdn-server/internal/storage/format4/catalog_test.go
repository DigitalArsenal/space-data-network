package format4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// catalogTestRecord is one T/TYPES record as the engine appends it.
func catalogTestRecord(name string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, crc32.Checksum([]byte(name), catalogCRC))
	b = binary.LittleEndian.AppendUint16(b, uint16(len(name)))
	return append(b, name...)
}

// specTestFile is a .spec as the engine writes it: the TLV, then its crc32c.
func specTestFile(typ, fid string) []byte {
	tlv := tlvText(nil, 1, typ+".fbs")
	tlv = tlvText(tlv, 2, fid)
	tlv = tlvU32(tlv, 10, 10_000)
	return tlvBytes(tlv, 0xFFFF, binary.LittleEndian.AppendUint32(nil, crc32.Checksum(tlv, catalogCRC)))
}

func writeCatalogTestStore(t *testing.T, root string, specs map[string]string, order []string, tail []byte) string {
	t.Helper()
	tdir := filepath.Join(root, catalogDir)
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		t.Fatal(err)
	}
	var cat []byte
	for _, name := range order {
		cat = append(cat, catalogTestRecord(name)...)
		if fid, ok := specs[name]; ok {
			if err := os.WriteFile(filepath.Join(tdir, name+specSuffix), specTestFile(name, fid), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	path := filepath.Join(tdir, catalogFile)
	if err := os.WriteFile(path, append(cat, tail...), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A converted store's catalog lists the reserved FSG, FCK and FMB
// registrations; those without files leave the catalog, everything else
// (another type, a reserved one that holds files, the torn tail) stays byte
// for byte, and the spec files stay in place (stack #1563).
func TestRetireReservedRegistrations(t *testing.T) {
	root := t.TempDir()
	tail := []byte{0xde, 0xad, 0xbe}
	path := writeCatalogTestStore(t, root,
		map[string]string{"OMM": "$OMM", "FSG": "$FSG", "FCK": "$FCK", "FMB": "$FMB"},
		[]string{"OMM", "FSG", "FCK", "FMB"}, tail)
	if err := os.MkdirAll(filepath.Join(root, "P", "FMB"), 0o700); err != nil {
		t.Fatal(err)
	}
	retired, err := retireReservedRegistrations(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(retired) != 2 || retired[0].Identifier != "$FSG" || retired[1].Identifier != "$FCK" ||
		retired[0].Spec != filepath.Join(root, catalogDir, "FSG.spec") {
		t.Fatalf("retired %+v, want FSG then FCK", retired)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append(catalogTestRecord("OMM"), catalogTestRecord("FMB")...), tail...)
	if !bytes.Equal(got, want) {
		t.Fatalf("catalog after retirement\n got %x\nwant %x", got, want)
	}
	for _, name := range []string{"FSG", "FCK"} {
		if _, err := os.Stat(filepath.Join(root, catalogDir, name+specSuffix)); err != nil {
			t.Fatalf("%s.spec moved: %v", name, err)
		}
	}
	if _, err := os.Stat(path + ".rewrite"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary catalog left: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("catalog mode %v, %v", info.Mode(), err)
	}
	// Nothing left to retire: the catalog is not written again.
	before := info.ModTime()
	if retired, err := retireReservedRegistrations(root); err != nil || len(retired) != 0 {
		t.Fatalf("second pass: %+v, %v", retired, err)
	}
	if info, _ := os.Stat(path); !info.ModTime().Equal(before) {
		t.Fatal("second pass rewrote the catalog")
	}
	// A store without a catalog (a fresh one) is left alone.
	if retired, err := retireReservedRegistrations(t.TempDir()); err != nil || retired != nil {
		t.Fatalf("no catalog: %+v, %v", retired, err)
	}
}

// A refused start names the registration the engine cannot open.
func TestRegistrationFaultNamesTheFile(t *testing.T) {
	root := t.TempDir()
	writeCatalogTestStore(t, root, map[string]string{"OMM": "$OMM", "CAT": "$CAT"}, []string{"OMM", "CAT"}, nil)
	if fault := registrationFault(root); fault != "" {
		t.Fatalf("clean catalog: %q", fault)
	}
	spec := filepath.Join(root, catalogDir, "CAT.spec")
	b, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	b[7] ^= 0xff
	if err := os.WriteFile(spec, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if fault := registrationFault(root); !strings.HasPrefix(fault, spec+": ") || !strings.Contains(fault, "checksum mismatch") {
		t.Fatalf("damaged spec: %q", fault)
	}
	if err := os.Remove(spec); err != nil {
		t.Fatal(err)
	}
	if fault := registrationFault(root); !strings.HasPrefix(fault, spec+": ") {
		t.Fatalf("missing spec: %q", fault)
	}
	root = t.TempDir()
	writeCatalogTestStore(t, root, map[string]string{"OMM": "$OMM", "FSG": "$FSG"}, []string{"OMM", "FSG"}, nil)
	if fault := registrationFault(root); !strings.Contains(fault, "FSG.spec: ") || !strings.Contains(fault, "$FSG") {
		t.Fatalf("reserved spec: %q", fault)
	}
	err = &StatusError{Op: "init", Status: StatusCorrupt, Msg: "x"}
	if strings.Contains(err.Error(), "quarantined") || !strings.Contains(err.Error(), "P4_E_CORRUPT") {
		t.Fatalf("init status text: %q", err)
	}
}
