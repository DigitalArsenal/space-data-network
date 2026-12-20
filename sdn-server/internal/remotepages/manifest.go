package remotepages

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// The object layout under a tier's prefix P (stack #3224):
//
//	P/lease                     the writer lease (one writer per prefix)
//	P/f/<rel>/m                 a file's manifest, committed last by conditional PUT
//	P/f/<rel>/c/<index>-<sha>   a full chunk; its name carries its content's SHA-256
//	P/f/<rel>/t/<sha>-<length>  the bytes past the last full chunk
//
// <rel> is the file's store-relative path. A manifest describes a prefix of
// the file the node has synced: its full chunks in order, then the tail. An
// object's name changes with its bytes, so no object is ever overwritten with
// other bytes; a manifest that stops naming an object makes it garbage.

const (
	manifestMagic = "SDNRPM01"
	leaseMagic    = "SDNRPL01"
)

// Manifest is one file's committed remote state.
type Manifest struct {
	Epoch   uint64     // the writer epoch that committed it
	Length  uint64     // bytes of the file it covers
	Chunk   uint64     // chunk size
	Chunks  [][32]byte // SHA-256 of each full chunk, in order
	TailLen uint64     // Length - len(Chunks)*Chunk
	TailSHA [32]byte
}

// Full reports the bytes the full chunks cover.
func (m *Manifest) Full() uint64 { return uint64(len(m.Chunks)) * m.Chunk }

// Clone copies m.
func (m *Manifest) Clone() *Manifest {
	c := *m
	c.Chunks = append([][32]byte(nil), m.Chunks...)
	return &c
}

// CutTo drops everything at or past n: full chunks that end past n go, and
// the tail goes unless it ends at or before n. It returns the dropped keys'
// names relative to the file (c/... and t/...).
func (m *Manifest) CutTo(n uint64) []string {
	if n >= m.Length {
		return nil
	}
	var dropped []string
	keep := n / m.Chunk
	if uint64(len(m.Chunks)) > keep {
		for i := keep; i < uint64(len(m.Chunks)); i++ {
			dropped = append(dropped, ChunkName(i, m.Chunks[i]))
		}
		m.Chunks = m.Chunks[:keep]
	}
	if m.TailLen > 0 {
		dropped = append(dropped, TailName(m.TailSHA, m.TailLen))
		m.TailLen, m.TailSHA = 0, [32]byte{}
	}
	m.Length = m.Full()
	return dropped
}

// ChunkName is chunk i's object name relative to its file.
func ChunkName(i uint64, sum [32]byte) string {
	return fmt.Sprintf("c/%08d-%s", i, hex.EncodeToString(sum[:8]))
}

// TailName is a tail's object name relative to its file.
func TailName(sum [32]byte, n uint64) string {
	return fmt.Sprintf("t/%s-%d", hex.EncodeToString(sum[:8]), n)
}

// Encode is the manifest's bytes: little-endian fields, then a SHA-256 of
// everything before it.
func (m *Manifest) Encode() []byte {
	var b bytes.Buffer
	b.WriteString(manifestMagic)
	u64 := func(v uint64) { _ = binary.Write(&b, binary.LittleEndian, v) }
	u64(m.Epoch)
	u64(m.Length)
	u64(m.Chunk)
	u64(uint64(len(m.Chunks)))
	for _, c := range m.Chunks {
		b.Write(c[:])
	}
	u64(m.TailLen)
	b.Write(m.TailSHA[:])
	sum := sha256.Sum256(b.Bytes())
	b.Write(sum[:])
	return b.Bytes()
}

// DecodeManifest parses and checks a manifest.
func DecodeManifest(p []byte) (*Manifest, error) {
	bad := func(why string) (*Manifest, error) { return nil, fmt.Errorf("remotepages: manifest %s", why) }
	if len(p) < len(manifestMagic)+8*5+64 || string(p[:8]) != manifestMagic {
		return bad("is not a manifest")
	}
	body, trailer := p[:len(p)-32], p[len(p)-32:]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:], trailer) {
		return bad("checksum does not match")
	}
	r := bytes.NewReader(body[8:])
	var m Manifest
	var n uint64
	for _, v := range []*uint64{&m.Epoch, &m.Length, &m.Chunk, &n} {
		if err := binary.Read(r, binary.LittleEndian, v); err != nil {
			return bad("is short")
		}
	}
	if m.Chunk == 0 || n > uint64(r.Len())/32 {
		return bad("chunk table is invalid")
	}
	m.Chunks = make([][32]byte, n)
	for i := range m.Chunks {
		if _, err := r.Read(m.Chunks[i][:]); err != nil {
			return bad("is short")
		}
	}
	if err := binary.Read(r, binary.LittleEndian, &m.TailLen); err != nil {
		return bad("is short")
	}
	if _, err := r.Read(m.TailSHA[:]); err != nil || r.Len() != 0 {
		return bad("has trailing bytes")
	}
	if m.TailLen >= m.Chunk || m.Length != m.Full()+m.TailLen {
		return bad("lengths do not add up")
	}
	return &m, nil
}

// Lease is the writer lease: who may write under the prefix, until when, and
// the epoch every manifest that writer commits carries.
type Lease struct {
	Holder    string
	Epoch     uint64
	ExpiresMs int64 // unix ms
}

// Encode is the lease's bytes, checksummed like a manifest.
func (l Lease) Encode() []byte {
	var b bytes.Buffer
	b.WriteString(leaseMagic)
	_ = binary.Write(&b, binary.LittleEndian, l.Epoch)
	_ = binary.Write(&b, binary.LittleEndian, l.ExpiresMs)
	_ = binary.Write(&b, binary.LittleEndian, uint16(len(l.Holder)))
	b.WriteString(l.Holder)
	sum := sha256.Sum256(b.Bytes())
	b.Write(sum[:])
	return b.Bytes()
}

// DecodeLease parses and checks a lease.
func DecodeLease(p []byte) (Lease, error) {
	if len(p) < 8+8+8+2+32 || string(p[:8]) != leaseMagic {
		return Lease{}, errors.New("remotepages: not a lease")
	}
	body, trailer := p[:len(p)-32], p[len(p)-32:]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:], trailer) {
		return Lease{}, errors.New("remotepages: lease checksum does not match")
	}
	var l Lease
	l.Epoch = binary.LittleEndian.Uint64(body[8:])
	l.ExpiresMs = int64(binary.LittleEndian.Uint64(body[16:]))
	n := int(binary.LittleEndian.Uint16(body[24:]))
	if 26+n != len(body) {
		return Lease{}, errors.New("remotepages: lease length is invalid")
	}
	l.Holder = string(body[26:])
	return l, nil
}

// Layout names the objects under one prefix.
type Layout struct{ Prefix string }

func (l Layout) base() string {
	p := strings.Trim(l.Prefix, "/")
	if p == "" {
		return ""
	}
	return p + "/"
}

// LeaseKey is the writer lease's key.
func (l Layout) LeaseKey() string { return l.base() + "lease" }

// FilesPrefix is the prefix every file's objects share.
func (l Layout) FilesPrefix() string { return l.base() + "f/" }

// FileBase is rel's object prefix.
func (l Layout) FileBase(rel string) string { return l.base() + "f/" + rel + "/" }

// ManifestKey is rel's manifest key.
func (l Layout) ManifestKey(rel string) string { return l.FileBase(rel) + "m" }

// RelOf splits a listed key into its file and its name within the file.
func (l Layout) RelOf(key string) (rel, name string, ok bool) {
	rest, found := strings.CutPrefix(key, l.FilesPrefix())
	if !found {
		return "", "", false
	}
	for _, sep := range []string{"/m", "/c/", "/t/"} {
		if i := strings.LastIndex(rest, sep); i > 0 && (sep != "/m" || i == len(rest)-2) {
			return rest[:i], rest[i+1:], true
		}
	}
	return "", "", false
}
