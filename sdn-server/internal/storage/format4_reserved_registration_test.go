package storage

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/storage/format4/marker"
)

var reservedTestCRC = crc32.MakeTable(crc32.Castagnoli)

// catalogNames lists fsql5/T/TYPES (records [u32 crc32c(name)][u16 len][name]).
func catalogNames(t *testing.T, root string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, marker.Dir, "T", "TYPES"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for at := 0; len(b)-at >= 6; {
		n := int(binary.LittleEndian.Uint16(b[at+4:]))
		if len(b)-at-6 < n || crc32.Checksum(b[at+6:at+6+n], reservedTestCRC) != binary.LittleEndian.Uint32(b[at:]) {
			break
		}
		names = append(names, string(b[at+6:at+6+n]))
		at += 6 + n
	}
	return names
}
