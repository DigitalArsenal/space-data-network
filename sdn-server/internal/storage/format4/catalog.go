package format4

// catalog.go: the store's type catalog (fsql5/T/TYPES) and the registrations
// it lists (fsql5/T/<TYPE>.spec), read from Go before the engine opens
// (stack #1563).
//
// The engine writes both (flatsql cpp/src/p4/store.cpp): TYPES is a run of
// records [u32 crc32c(name)][u16 len][name], read up to the first record that
// does not check (a torn tail is ignored); a .spec is the registration TLV,
// then [u16 0xFFFF][u32 4][crc32c of the TLV].
//
// A store converted from format 4 can list FMB, FCK and FSG: format 4
// registered every embedded SDS standard, and format 5 reserves those three
// file identifiers for its own batch, checkpoint and segment frames, so the
// engine refuses their specs ("FMB, FCK and FSG identifiers are reserved").
// At layout 1 the engine's init passes over a spec it refuses; at layout 2
// init stops at it with P4_E_CORRUPT ("invalid registered spec"). A layout-1
// store therefore opened, was promoted to layout 2 by its first registration,
// and never opened again. retireReservedRegistrations takes those entries out
// of the catalog before init. They never hold records: the engine refuses
// every write to them, and the retirement checks that no index or feed
// directory exists.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
)

const (
	catalogDir  = "T"
	catalogFile = "TYPES"
	specSuffix  = ".spec"
)

var catalogCRC = crc32.MakeTable(crc32.Castagnoli)

// reservedFileIdentifiers are the file identifiers format 5 keeps for its own
// frames; the engine refuses a registration that names one.
var reservedFileIdentifiers = [][]byte{[]byte("$FMB"), []byte("$FCK"), []byte("$FSG")}

// catalogRecords reads T/TYPES: the names of its checked records, in order,
// each with its record's bytes, and the bytes after the last checked record
// (a torn tail, which the engine ignores). A missing catalog is no names.
func catalogRecords(path string) (names []string, records [][]byte, tail []byte, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	at := 0
	for len(b)-at >= 6 {
		crc := binary.LittleEndian.Uint32(b[at:])
		n := int(binary.LittleEndian.Uint16(b[at+4:]))
		if len(b)-at-6 < n {
			break
		}
		name := b[at+6 : at+6+n]
		if crc32.Checksum(name, catalogCRC) != crc {
			break
		}
		names = append(names, string(name))
		records = append(records, b[at:at+6+n])
		at += 6 + n
	}
	return names, records, b[at:], nil
}

// readSpec reads one registration file and returns its TLV, or why the
// engine cannot read it.
func readSpec(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) < 10 {
		return nil, fmt.Errorf("%d bytes, shorter than its checksum trailer", len(b))
	}
	at := len(b) - 10
	if binary.LittleEndian.Uint16(b[at:]) != 0xFFFF || binary.LittleEndian.Uint32(b[at+2:]) != 4 {
		return nil, errors.New("no checksum trailer")
	}
	if binary.LittleEndian.Uint32(b[at+6:]) != crc32.Checksum(b[:at], catalogCRC) {
		return nil, errors.New("checksum mismatch")
	}
	return b[:at], nil
}

// specTag returns the first value of tag in a registration TLV.
func specTag(tlv []byte, tag uint16) ([]byte, bool) {
	for at := 0; len(tlv)-at >= 6; {
		t := binary.LittleEndian.Uint16(tlv[at:])
		n := int(binary.LittleEndian.Uint32(tlv[at+2:]))
		if n < 0 || len(tlv)-at-6 < n {
			return nil, false
		}
		if t == tag {
			return tlv[at+6 : at+6+n], true
		}
		at += 6 + n
	}
	return nil, false
}

// reservedIdentifier is the reserved file identifier a registration names,
// or "".
func reservedIdentifier(tlv []byte) string {
	fid, ok := specTag(tlv, 2)
	if !ok {
		return ""
	}
	for _, r := range reservedFileIdentifiers {
		if bytes.Equal(fid, r) {
			return string(r)
		}
	}
	return ""
}

// plainTypeName keeps a catalog name from naming a path outside T/ and P/.
func plainTypeName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`+"\x00")
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// RetiredRegistration is a catalog entry retireReservedRegistrations removed.
type RetiredRegistration struct {
	Spec       string // the registration file, left in place
	Identifier string // the reserved file identifier it names
}

// retireReservedRegistrations removes from engineRoot's type catalog every
// type whose registration names a reserved file identifier and that holds no
// files (no T/<TYPE>.idx or .fts, no P/<TYPE>). The catalog is rewritten
// (temporary file, sync, rename, directory sync) with every other record and
// any torn tail byte for byte; the .spec files stay where they are, and the
// engine never reads a spec the catalog does not list. Nothing is written
// when no entry qualifies.
func retireReservedRegistrations(engineRoot string) ([]RetiredRegistration, error) {
	tdir := filepath.Join(engineRoot, catalogDir)
	path := filepath.Join(tdir, catalogFile)
	names, records, tail, err := catalogRecords(path)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	var retired []RetiredRegistration
	var keep bytes.Buffer
	for i, name := range names {
		if r, ok := reservedRegistration(engineRoot, name); ok {
			retired = append(retired, r)
			continue
		}
		keep.Write(records[i])
	}
	if len(retired) == 0 {
		return nil, nil
	}
	keep.Write(tail)
	if err := replaceFile(path, keep.Bytes()); err != nil {
		return nil, fmt.Errorf("format5: rewrite the type catalog %s: %w", path, err)
	}
	return retired, nil
}

// reservedRegistration reports whether name's registration names a reserved
// file identifier and the type holds no files.
func reservedRegistration(engineRoot, name string) (RetiredRegistration, bool) {
	if !plainTypeName(name) {
		return RetiredRegistration{}, false
	}
	tdir := filepath.Join(engineRoot, catalogDir)
	spec := filepath.Join(tdir, name+specSuffix)
	tlv, err := readSpec(spec)
	if err != nil {
		return RetiredRegistration{}, false
	}
	id := reservedIdentifier(tlv)
	if id == "" {
		return RetiredRegistration{}, false
	}
	for _, p := range []string{filepath.Join(tdir, name+".idx"), filepath.Join(tdir, name+".fts"), filepath.Join(engineRoot, "P", name)} {
		if exists(p) {
			return RetiredRegistration{}, false
		}
	}
	return RetiredRegistration{Spec: spec, Identifier: id}, true
}

// replaceFile replaces path with b durably: a temporary file beside it,
// synced, renamed over it, then the directory synced.
func replaceFile(path string, b []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp := path + ".rewrite"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// registrationFault names the first registration in the catalog the engine
// cannot open at layout 2 (a missing or damaged spec, a reserved file
// identifier), or "" when every listed spec reads. Init returns a status
// only; this is what lets a refused start name the file.
func registrationFault(engineRoot string) string {
	tdir := filepath.Join(engineRoot, catalogDir)
	names, _, _, err := catalogRecords(filepath.Join(tdir, catalogFile))
	if err != nil {
		return fmt.Sprintf("the type catalog %s cannot be read: %v", filepath.Join(tdir, catalogFile), err)
	}
	for _, name := range names {
		if !plainTypeName(name) {
			return fmt.Sprintf("the type catalog %s lists %q, which is not a type name", filepath.Join(tdir, catalogFile), name)
		}
		spec := filepath.Join(tdir, name+specSuffix)
		if exists(spec + ".intent") {
			continue // the engine completes an interrupted spec write from its intent
		}
		tlv, err := readSpec(spec)
		if err != nil {
			return fmt.Sprintf("%s: the registration of %s cannot be read: %v", spec, name, err)
		}
		if id := reservedIdentifier(tlv); id != "" {
			return fmt.Sprintf("%s: the registration of %s names format 5's reserved file identifier %s", spec, name, id)
		}
	}
	return ""
}
