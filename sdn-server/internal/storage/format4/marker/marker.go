// Package marker reads what a data directory says about store formats 4 and 5
// (stack design docs/architecture/flatsql-sqlite-partitions.md §1, §11;
// build-out contract §2, §5.1).
//
// It imports no engine. The update helper's store-format guard
// (internal/update) and the format-4 binding (internal/storage/format4) both
// read markers through it, and the guard must never link the engine.
//
// Only the engine writes the markers, through its host I/O: MIGRATED, then
// STORE, each created, written and synced (contract §2.2). Go reads them, and
// finishes an activation (FinishActivation) once both are valid.
package marker

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
)

const (
	Dir           = "fsql5"
	LegacyDir     = "fsql4"
	StoreFile     = "STORE"
	MigratedFile  = "MIGRATED"
	LegacyControl = "control.flatsqldb"
	PreFormat4Dir = "pre-format4"
	StoreFormat   = 5
)

// Marker byte layouts (contract §2.2; little-endian, crc32c = Castagnoli).
const (
	storeMagic    = 0x34515346 // "FSQ4"
	migratedMagic = 0x4D515346 // "FSQM"
	storeLen      = 64
	migratedLen   = 40
	storeLayout   = 1
	// maxStoreLayout is the newest layout the engine opens
	// (versioninfo.MaxStoreLayout). Layout 2: some relation is unlimited.
	// Layout 3 was written by FlatSQL 3.12.24 only (stack #1378): a feed's
	// batch ids could have gaps, and whether a relation is unlimited is bit 0
	// of the u32 at 44. From 3.12.25 the engine fills the gaps and lowers such
	// a store to layout 2 or 1 when it opens, so an older engine opens it again.
	maxStoreLayout = 3
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Markers is what <data> says about the engine store (§2).
type Markers struct {
	Directory                      string // selected engine directory relative to data root
	StorePresent, StoreValid       bool   // fsql5/STORE exists / has length, magic and crc right
	MigratedPresent, MigratedValid bool
	Format, Layout                 uint16
	RequiredLayout                 uint16 // includes a valid pending promotion intent
	Unlimited                      bool   // every record is visible to SQL; includes a valid pending promotion intent
	RecoverablePromotion           bool   // valid STORE.unlimited paired with valid MIGRATED can recover STORE on open
	UUID                           [16]byte
	CreatedMs                      int64
	GseqFloor                      uint64
	MigratedFrom                   uint32
	LegacyControlFile              bool // <data>/control.flatsqldb is a regular file
	LegacyControlDir               bool // ... is a directory

	// MIGRATED's own fields: Activated needs them to agree with STORE's.
	migratedFormat uint16
	migratedUUID   [16]byte
}

// Read reads the markers under dataRoot. It never writes; missing marker directories is
// not an error. Format, Layout, UUID, CreatedMs, GseqFloor and MigratedFrom
// come from a valid STORE; without one, UUID and Format come from a valid
// MIGRATED.
func Read(dataRoot string) (Markers, error) {
	m, err := readDir(dataRoot, Dir)
	if err != nil || m.Format4() {
		return m, err
	}
	return ReadLegacy(dataRoot)
}

// ReadLegacy inspects the retained format-4 store without selecting it over
// an activated format-5 store.
func ReadLegacy(dataRoot string) (Markers, error) { return readDir(dataRoot, LegacyDir) }

func readDir(dataRoot, engineDir string) (Markers, error) {
	m := Markers{Directory: engineDir}
	dataRoot = strings.TrimSpace(dataRoot)
	if dataRoot == "" {
		return m, errors.New("marker: no data root")
	}
	dir := filepath.Join(dataRoot, engineDir)
	b, present, err := readFile(filepath.Join(dir, MigratedFile))
	if err != nil {
		return m, err
	}
	m.MigratedPresent = present
	if present && len(b) == migratedLen && binary.LittleEndian.Uint32(b) == migratedMagic &&
		binary.LittleEndian.Uint32(b[32:]) == crc32.Checksum(b[:32], castagnoli) {
		m.MigratedValid = true
		m.migratedFormat = binary.LittleEndian.Uint16(b[4:])
		copy(m.migratedUUID[:], b[8:24])
		m.Format, m.UUID = m.migratedFormat, m.migratedUUID
	}
	b, present, err = readFile(filepath.Join(dir, StoreFile))
	if err != nil {
		return m, err
	}
	m.StorePresent = present
	if present && len(b) == storeLen && binary.LittleEndian.Uint32(b) == storeMagic &&
		binary.LittleEndian.Uint32(b[56:]) == crc32.Checksum(b[:56], castagnoli) {
		m.StoreValid = true
		m.Format = binary.LittleEndian.Uint16(b[4:])
		m.Layout = binary.LittleEndian.Uint16(b[6:])
		copy(m.UUID[:], b[8:24])
		m.CreatedMs = int64(binary.LittleEndian.Uint64(b[24:]))
		m.GseqFloor = binary.LittleEndian.Uint64(b[32:])
		m.MigratedFrom = binary.LittleEndian.Uint32(b[40:])
	}
	m.RequiredLayout = m.Layout
	m.Unlimited = m.StoreValid && unlimited(b)
	intent, _, err := readFile(filepath.Join(dir, "STORE.unlimited"))
	if err != nil {
		return m, err
	}
	if len(intent) == storeLen && binary.LittleEndian.Uint32(intent) == storeMagic &&
		binary.LittleEndian.Uint16(intent[4:]) == StoreFormat && binary.LittleEndian.Uint16(intent[6:]) >= 1 &&
		binary.LittleEndian.Uint16(intent[6:]) <= maxStoreLayout &&
		binary.LittleEndian.Uint32(intent[56:]) == crc32.Checksum(intent[:56], castagnoli) {
		m.RequiredLayout = max(m.RequiredLayout, binary.LittleEndian.Uint16(intent[6:]))
		m.Unlimited = m.Unlimited || unlimited(intent)
		var intentUUID [16]byte
		copy(intentUUID[:], intent[8:24])
		if engineDir == Dir && m.MigratedValid && m.migratedFormat == StoreFormat && intentUUID == m.migratedUUID &&
			(!m.StoreValid || (m.Format == StoreFormat && m.Layout <= maxStoreLayout && m.UUID == intentUUID &&
				m.GseqFloor == binary.LittleEndian.Uint64(intent[32:]))) {
			m.RecoverablePromotion = true
			if !m.StoreValid {
				m.Format = StoreFormat
			}
		}
	}
	switch info, err := os.Stat(filepath.Join(dataRoot, LegacyControl)); {
	case err == nil:
		m.LegacyControlDir = info.IsDir()
		m.LegacyControlFile = info.Mode().IsRegular()
	case !errors.Is(err, os.ErrNotExist):
		return m, err
	}
	return m, nil
}

// unlimited reads a valid STORE's (or promotion intent's) visibility.
func unlimited(store []byte) bool {
	layout := binary.LittleEndian.Uint16(store[6:])
	return layout == 2 || (layout > 2 && binary.LittleEndian.Uint32(store[44:])&1 != 0)
}

// readFile reads a marker; present is false when it does not exist.
func readFile(name string) (b []byte, present bool, err error) {
	b, err = os.ReadFile(name)
	switch {
	case err == nil:
		return b, true, nil
	case errors.Is(err, os.ErrNotExist):
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("marker: %w", err)
	}
}

// Format4 reports marker presence, including format 5. The historical name
// remains for API compatibility; Format identifies the actual engine format.
func (m Markers) Format4() bool { return m.StorePresent || m.MigratedPresent }

// Activated reports a store whose activation's engine step is complete: a
// valid MIGRATED and a valid STORE of one store, at format 5.
func (m Markers) Activated() bool {
	return m.ActivatedAs(StoreFormat)
}

func (m Markers) ActivatedAs(format uint16) bool {
	maxLayout := uint16(storeLayout)
	if format >= StoreFormat {
		maxLayout = maxStoreLayout
	}
	return m.StoreValid && m.MigratedValid && m.UUID == m.migratedUUID &&
		m.Format == format && m.migratedFormat == format &&
		m.Layout >= storeLayout && m.Layout <= maxLayout
}

// NeedsFinish reports an activated store whose Go steps (§2.3 steps 2-3) are
// not done yet.
func (m Markers) NeedsFinish() bool { return m.Activated() && !m.LegacyControlDir }

// FinishActivation runs §2.3 steps 2-3: every root entry whose name starts
// with control.flatsqldb (the database and every sidecar) moves into
// pre-format4/, then the directory control.flatsqldb/ is created, so a
// pre-format-4 binary fails loudly instead of opening an empty store. Every
// step is synced and the whole is idempotent: a rerun after a crash finishes
// what is left. It refuses a store whose engine step is not complete, and it
// never overwrites an entry already kept in pre-format4/.
func FinishActivation(dataRoot string) error {
	m, err := Read(dataRoot)
	if err != nil {
		return err
	}
	if !m.Activated() {
		return fmt.Errorf("marker: %s is not an activated format-5 store (STORE valid %v, MIGRATED valid %v, format %d)",
			dataRoot, m.StoreValid, m.MigratedValid, m.Format)
	}
	entries, err := os.ReadDir(dataRoot)
	if err != nil {
		return fmt.Errorf("marker: %w", err)
	}
	pre := filepath.Join(dataRoot, PreFormat4Dir)
	moved := false
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, LegacyControl) || (name == LegacyControl && e.IsDir()) {
			continue
		}
		if !moved {
			if err := os.MkdirAll(pre, 0o700); err != nil {
				return fmt.Errorf("marker: %w", err)
			}
			moved = true
		}
		dst := filepath.Join(pre, name)
		if _, err := os.Lstat(dst); err == nil {
			return fmt.Errorf("marker: %s and %s both exist; refusing to overwrite the kept copy", filepath.Join(dataRoot, name), dst)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("marker: %w", err)
		}
		if err := os.Rename(filepath.Join(dataRoot, name), dst); err != nil {
			return fmt.Errorf("marker: %w", err)
		}
	}
	if moved {
		if err := syncDir(pre); err != nil {
			return err
		}
		if err := syncDir(dataRoot); err != nil {
			return err
		}
	}
	if err := os.Mkdir(filepath.Join(dataRoot, LegacyControl), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("marker: %w", err)
	}
	if info, err := os.Stat(filepath.Join(dataRoot, LegacyControl)); err != nil || !info.IsDir() {
		return fmt.Errorf("marker: %s is not a directory after activation (%v)", filepath.Join(dataRoot, LegacyControl), err)
	}
	return syncDir(dataRoot)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("marker: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("marker: sync %s: %w", dir, err)
	}
	return nil
}

// StoreBytes encodes a STORE marker (§2.2): format 5, layout 1. Only the
// engine writes markers; this is the golden reference for tests and test
// doubles.
func StoreBytes(uuid [16]byte, createdMs int64, gseqFloor uint64, migratedFrom uint32) []byte {
	b := make([]byte, storeLen)
	binary.LittleEndian.PutUint32(b[0:], storeMagic)
	binary.LittleEndian.PutUint16(b[4:], StoreFormat)
	binary.LittleEndian.PutUint16(b[6:], storeLayout)
	copy(b[8:24], uuid[:])
	binary.LittleEndian.PutUint64(b[24:], uint64(createdMs))
	binary.LittleEndian.PutUint64(b[32:], gseqFloor)
	binary.LittleEndian.PutUint32(b[40:], migratedFrom)
	binary.LittleEndian.PutUint32(b[56:], crc32.Checksum(b[:56], castagnoli))
	return b
}

// MigratedBytes encodes a MIGRATED marker (§2.2), as StoreBytes.
func MigratedBytes(uuid [16]byte, writtenMs int64) []byte {
	b := make([]byte, migratedLen)
	binary.LittleEndian.PutUint32(b[0:], migratedMagic)
	binary.LittleEndian.PutUint16(b[4:], StoreFormat)
	copy(b[8:24], uuid[:])
	binary.LittleEndian.PutUint64(b[24:], uint64(writtenMs))
	binary.LittleEndian.PutUint32(b[32:], crc32.Checksum(b[:32], castagnoli))
	return b
}
