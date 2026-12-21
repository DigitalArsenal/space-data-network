package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// A publication's shard, index, and manifest are stored once in the node's
// IPFS repository (the shard and index as UnixFS files, the manifest as a raw
// block or UnixFS file) addressed by SHARD_CID, INDEX_CID, and MANIFEST_CID
// (stack #3251). Export writes staging files under the publication folder and
// removes them once Kubo holds the complete DAG, so the node does not carry a
// second copy on disk alongside Kubo's blockstore. When no IPFS repository is
// installed (standalone store), local files under the publication folder remain
// the backing store. Every read surface (availability, read-shard, read-index,
// MaterializedDatasetBatch, channel stream restore, index repair) reads from
// the local file if present and otherwise directly from Kubo without any
// network fetch.

// PublicationContent reads publication content from the node's IPFS
// repository, without any network fetch.
type PublicationContent interface {
	// Held reports whether the repository holds the whole content of cid
	// (every block of its DAG), and its byte size.
	Held(cid string) (size int64, ok bool)
	// Open reads the content of cid; Held must report it held.
	Open(cid string) (io.ReadSeekCloser, int64, error)
}

type publicationContentHolder struct{ content PublicationContent }

// SetPublicationContent installs the node's IPFS repository as the content
// backend for publication shards, indexes, and manifests (nil removes it).
func (s *FlatSQLStore) SetPublicationContent(content PublicationContent) {
	if s == nil {
		return
	}
	if content == nil {
		s.publicationContent.Store(nil)
		return
	}
	s.publicationContent.Store(&publicationContentHolder{content: content})
}

// HasPublicationContent reports whether an IPFS repository is installed for
// publication content.
func (s *FlatSQLStore) HasPublicationContent() bool {
	if s == nil {
		return false
	}
	holder := s.publicationContent.Load()
	return holder != nil && holder.content != nil
}

// PublicationContentHeld reports whether the repository holds the content of
// cid in full, with its size; false without a repository.
func (s *FlatSQLStore) PublicationContentHeld(cid string) (int64, bool) {
	if s == nil || strings.TrimSpace(cid) == "" {
		return 0, false
	}
	holder := s.publicationContent.Load()
	if holder == nil || holder.content == nil {
		return 0, false
	}
	return holder.content.Held(strings.TrimSpace(cid))
}

// OpenPublicationContent reads the content of cid from the repository.
func (s *FlatSQLStore) OpenPublicationContent(cid string) (io.ReadSeekCloser, int64, error) {
	if s == nil {
		return nil, 0, errNoPublicationContent
	}
	holder := s.publicationContent.Load()
	if holder == nil || holder.content == nil {
		return nil, 0, errNoPublicationContent
	}
	return holder.content.Open(strings.TrimSpace(cid))
}

// readHeldPublicationContent reads the complete bytes of cid from the local
// IPFS repository, verifying wantSize when > 0.
func (s *FlatSQLStore) readHeldPublicationContent(cid string, wantSize int64) ([]byte, error) {
	size, held := s.PublicationContentHeld(cid)
	if !held {
		return nil, fmt.Errorf("publication content %s is not held in IPFS repository", cid)
	}
	if wantSize > 0 && size != wantSize {
		return nil, fmt.Errorf("publication content %s size = %d, want %d", cid, size, wantSize)
	}
	reader, _, err := s.OpenPublicationContent(cid)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if wantSize > 0 && int64(len(data)) != wantSize {
		return nil, fmt.Errorf("publication content %s read %d bytes, want %d", cid, len(data), wantSize)
	}
	return data, nil
}

// ReadDatasetPublicationShard reads a publication's shard bytes from its local
// staging file if present, or directly from the node's local IPFS repository,
// verifying recorded ByteCount and ShardSHA256.
func (s *FlatSQLStore) ReadDatasetPublicationShard(pub DatasetShardPublication) ([]byte, error) {
	if s == nil {
		return nil, errors.New("store is required")
	}
	var data []byte
	var err error
	if shardPath, pathErr := s.DatasetPublicationShardPath(pub); pathErr == nil {
		data, err = os.ReadFile(shardPath)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("read dataset shard %s: %w", shardPath, err)
		}
		if os.IsNotExist(err) {
			data, err = s.readHeldPublicationContent(pub.ShardCID, pub.ByteCount)
		}
	} else {
		data, err = s.readHeldPublicationContent(pub.ShardCID, pub.ByteCount)
	}
	if err != nil {
		return nil, err
	}
	if pub.ByteCount > 0 && int64(len(data)) != pub.ByteCount {
		return nil, fmt.Errorf("dataset shard %s size = %d, want %d", pub.ShardCID, len(data), pub.ByteCount)
	}
	if expected := strings.TrimSpace(pub.ShardSHA256); expected != "" && sha256Hex(data) != expected {
		return nil, fmt.Errorf("dataset shard %s SHA-256 mismatch", pub.ShardCID)
	}
	return data, nil
}

var errNoPublicationContent = errors.New("no IPFS repository is installed for publication content")
