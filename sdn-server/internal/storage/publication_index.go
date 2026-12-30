package storage

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/ipfs/go-cid"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"unsafe"
)

const maxPublicationEntries = 100000
const maxPublicationSelectionRecords = 100000
const maxPublicationRecordBytes = 16 << 20

// MaxPublicationBatches bounds pending batches per retained source and the
// publisher's in-memory working set across sources.
const MaxPublicationBatches = 4096

// References contain immutable file offsets; exported payload memory is one record.
type publicationRefFile struct {
	Path          string
	Tags          SourceTags
	Identities    []string
	Products      [][32]byte
	ProductsError error
}
type publicationRecordRef struct {
	Digest, FramedDigest [32]byte
	Offset               int64
	Size, identity       uint32
	file                 *publicationRefFile
}

func publicationDigestCID(d [32]byte) string {
	var raw [36]byte
	copy(raw[:4], []byte{1, 0x55, 0x12, 0x20})
	copy(raw[4:], d[:])
	return "b" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:]))
}
func (r publicationRecordRef) CID() string       { return publicationDigestCID(r.Digest) }
func (r publicationRecordRef) FramedCID() string { return publicationDigestCID(r.FramedDigest) }
func (r publicationRecordRef) Path() string      { return r.file.Path }
func (r publicationRecordRef) Tags() SourceTags  { return r.file.Tags }
func (r publicationRecordRef) Identity() string {
	if r.identity == 0 {
		return ""
	}
	return r.file.Identities[r.identity-1]
}

// Compare binary digests without allocating CID strings. Preserve the existing
// lowercase base32 lexical order: digits precede letters in ASCII. A raw byte
// comparison would change shard identities for the same selection.
func publicationDigestLess(a, b [32]byte) bool {
	for i := range a {
		if a[i] == b[i] {
			continue
		}
		// The common CID header occupies 32 bits. Find the first differing
		// base32 symbol, including the symbol shared with the header.
		start := ((32+i*8+bits.LeadingZeros8(a[i]^b[i]))/5)*5 - 32
		symbol := func(d [32]byte) byte {
			var v byte
			for bit := start; bit < start+5; bit++ {
				v <<= 1
				if bit >= 0 && bit < 256 {
					v |= (d[bit/8] >> (7 - uint(bit%8))) & 1
				}
			}
			return (v + 6) % 32
		}
		return symbol(a) < symbol(b)
	}
	return false
}

// Admission and recovery grow the same slices, including spare capacity.
// Only the journal reader needs to hash the payload and record offsets.
type publicationIndexBuilder struct {
	*publicationRefFile
	identityBytes int64
}

func (f *publicationIndexBuilder) addRecord(schema string, data []byte) (uint32, error) {
	identity, err := publicationIdentity(schema, data)
	if err != nil {
		return 0, err
	}
	var index uint32
	if identity != "" {
		f.Identities = append(f.Identities, identity)
		f.identityBytes += int64(len(identity))
		index = uint32(len(f.Identities))
	}
	if schema == "CAT.fbs" {
		cat, parseErr := parseCAT(data)
		if parseErr != nil {
			f.ProductsError = parseErr
		} else {
			for i := 0; i < cat.PRODUCTSLength(); i++ {
				id, err := catalogProductCID(cat, i)
				if err != nil {
					f.ProductsError = err
					continue
				}
				c, err := cid.Decode(id)
				if err != nil || len(c.Hash()) != 34 {
					f.ProductsError = errors.New("invalid catalog product identifier")
					continue
				}
				var digest [32]byte
				copy(digest[:], c.Hash()[2:])
				f.Products = append(f.Products, digest)
			}
		}
	}
	return index, nil
}

func newPublicationReference(file *publicationRefFile, data []byte, offset int64, identity uint32) publicationRecordRef {
	var framed [4]byte
	binary.LittleEndian.PutUint32(framed[:], uint32(len(data)))
	h := sha256.New()
	h.Write(framed[:])
	h.Write(data)
	r := publicationRecordRef{Digest: sha256.Sum256(data), Offset: offset, Size: uint32(len(data)), file: file}
	copy(r.FramedDigest[:], h.Sum(nil))
	r.identity = identity
	return r
}

func (r publicationRecordRef) read() ([]byte, error) {
	f, err := os.Open(r.Path())
	if err != nil {
		return nil, publicationReadError(err)
	}
	defer f.Close()
	data := make([]byte, r.Size)
	if _, err = f.ReadAt(data, r.Offset); err != nil {
		return nil, publicationReadError(err)
	}
	if sha256.Sum256(data) != r.Digest {
		return nil, publicationContentError(errors.New("publication record checksum mismatch"))
	}
	return data, nil
}
func (s *FlatSQLStore) publicationIndex(e publicationEntry) publicationIndexBuilder {
	return publicationIndexBuilder{publicationRefFile: &publicationRefFile{Path: filepath.Join(s.publicationEntryDir(e.Sequence), "records.sds"), Tags: e.Tags}}
}

func (s *FlatSQLStore) loadPublicationReferences(e *publicationEntry) error {
	metadata := s.publicationIndex(*e)
	recordLimit, byteLimit := s.publicationRecordLimit(), s.publicationByteLimit()
	f, err := os.Open(metadata.Path)
	if err != nil {
		return publicationReadError(err)
	}
	defer f.Close()
	h := sha256.New()
	reader := io.TeeReader(f, h)
	var refs []publicationRecordRef
	offset := int64(0)
	ordinal := 0
	for {
		var size uint32
		err = binary.Read(reader, binary.LittleEndian, &size)
		if err == io.EOF {
			break
		}
		if err != nil {
			return publicationReadError(err)
		}
		if size < 8 || size > maxPublicationRecordBytes {
			return publicationContentError(errors.New("publication frame outside 8 byte to 16 MiB bounds"))
		}
		data := make([]byte, 4+int(size))
		binary.LittleEndian.PutUint32(data, size)
		if _, err = io.ReadFull(reader, data[4:]); err != nil {
			return publicationReadError(err)
		}
		if _, refused := e.Refused[ordinal]; !refused {
			identity, err := metadata.addRecord(e.Schema, data[4:])
			if err != nil {
				return publicationContentError(err)
			}
			refs = append(refs, newPublicationReference(metadata.publicationRefFile, data[4:], offset+4, identity))
			if len(refs) > recordLimit || metadata.referenceBytes(len(refs)) > byteLimit {
				return errors.New("publication reference index exceeds capacity")
			}
		}
		offset += 4 + int64(size)
		ordinal++
	}
	if hex.EncodeToString(h.Sum(nil)) != e.Digest {
		return publicationContentError(errors.New("publication journal checksum mismatch"))
	}
	e.Refs, e.ReferenceBytes = refs, metadata.referenceBytes(len(refs))
	return nil
}

// Copy index metadata under the lock. All file reads use this pinned view after
// unlocking; neither hashing nor snapshot validation holds the writer's lock.
func (s *FlatSQLStore) publicationView() *FlatSQLStore {
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	v := &FlatSQLStore{basePath: s.basePath, publicationSources: append([]PublicationSource(nil), s.publicationSources...), publicationEntries: append([]publicationEntry(nil), s.publicationEntries...), publicationFailures: map[publicationSourceKey]error{}, publicationGlobalFailure: s.publicationGlobalFailure}
	for k, e := range s.publicationFailures {
		v.publicationFailures[k] = e
	}
	v.publicationRelease = s.pinPublicationEntriesLocked(v.publicationEntries)
	return v
}

func (s *FlatSQLStore) publicationTagAlreadyRetained(schema, cid string, tags SourceTags) bool {
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	if s.publicationFailures[publicationSourceKey{schema, tags.ProviderID, tags.SourceName}] != nil {
		return false
	}
	return s.publicationTags[publicationTagIdentity(schema, cid, tags)] > 0
}

func publicationSourceTagsBytes(t SourceTags) int64 {
	return int64(unsafe.Sizeof(t)) + int64(len(t.ProviderID)+len(t.SourceName)+len(t.SourceURL)+len(t.BatchID)+len(t.ContentKeyID)+len(t.ProducerPeerID)+len(t.ProducerPublicKey)+len(t.License)+len(t.LicenseURL)+len(t.Citation))
}
func (f *publicationIndexBuilder) referenceBytes(count int) int64 {
	if count == 0 {
		return 0
	}
	// Each record also has a conservative 80-byte tag index allowance.
	return int64(count)*(int64(unsafe.Sizeof(publicationRecordRef{}))+80) +
		int64(unsafe.Sizeof(*f.publicationRefFile)+uintptr(cap(f.Identities))*unsafe.Sizeof("")) +
		f.identityBytes + int64(len(f.Path)) + publicationSourceTagsBytes(f.Tags) + int64(cap(f.Products))*32
}

func publicationIdentity(schema string, data []byte) (identity string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("invalid publication identity fields: %v", recovered)
		}
	}()
	return recordSupersedeKey(schema, data), nil
}

type publicationTagKey [32]byte

func publicationTagIdentity(schema, cid string, tags SourceTags) publicationTagKey {
	raw, _ := marshalPublication(tags)
	h := sha256.New()
	h.Write([]byte(schema))
	h.Write([]byte{0})
	h.Write([]byte(cid))
	h.Write([]byte{0})
	h.Write(raw)
	var key publicationTagKey
	copy(key[:], h.Sum(nil))
	return key
}

func (s *FlatSQLStore) indexPublicationTags(e publicationEntry, delta int) {
	s.accountPublicationEntry(e, delta)
	if !e.Applied {
		return
	}
	if s.publicationTags == nil {
		s.publicationTags = map[publicationTagKey]int{}
	}
	for _, r := range e.Refs {
		k := publicationTagIdentity(e.Schema, r.CID(), e.Tags)
		s.publicationTags[k] += delta
		if s.publicationTags[k] <= 0 {
			delete(s.publicationTags, k)
		}
	}
}
