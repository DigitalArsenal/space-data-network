package api

// Dataset publications of a private schema (storage.private_schemas), stack
// #3271.
//
// A schema in private_schemas is never published, and the refusal comes
// before the publication selects, exports or pins anything. Until #3271 the
// only refusal was the pubsub one (Node.Publish), at the announce step: by
// then the shard, index and manifest were pinned and the $PNM stored, and the
// unfinished window was listed by flatsql-sync list-published.
//
// The one exemption is storage.public_epm_providers: a dataset publication of
// EPM.fbs by a named provider, the organization directory. It is admitted
// only when every record it selects is an ENTITY_TYPE Organization $EPM, and
// that is checked twice, over the whole selection before anything is
// exported, and over every exported shard before it is pinned. Its
// announcement goes on the PNM topic only (announcementSchemas): the EPM.fbs
// topic stays closed, as Node.Publish keeps it.
//
// The node reads one field of these records, ENTITY_TYPE, to classify them.
// It does not read any identity from them (keys, names, signatures).

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"

	standardsEPM "github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/config"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// epmEntityTypeOrganization is SDS $EPM 1.0.13's EntityType.Organization
// (spacedatastandards.org #120). The node's Go binding names only User (0)
// and Node (1); the value is read from the same ENTITY_TYPE slot.
const epmEntityTypeOrganization standardsEPM.EntityType = 2

// errPrivatePublication marks a publication refused by private_schemas.
var errPrivatePublication = errors.New("is private and cannot be published")

// SetPrivacy applies storage.private_schemas and storage.public_epm_providers
// to this node's dataset publications. Unset, the service refuses nothing on
// privacy grounds and Node.Publish stays the only refusal (tests and tools
// that build a bare service).
func (s *ConcreteDatasetPublicationService) SetPrivacy(cfg config.StorageConfig) {
	if s == nil {
		return
	}
	c := cfg
	s.privacy = &c
}

// admitPublicationLane decides whether the request's lane may be published.
// organizationOnly is true for the public_epm_providers exemption: the
// publication must then hold Organization $EPM records only.
func (s *ConcreteDatasetPublicationService) admitPublicationLane(schema string, req DatasetPublicationRequest) (organizationOnly bool, err error) {
	if s == nil || s.privacy == nil || !s.privacy.IsPrivateSchema(schema) {
		return false, nil
	}
	provider := strings.TrimSpace(req.ProviderID)
	if !s.privacy.IsPublicOrganizationEPMLane(schema, provider) {
		return false, fmt.Errorf("schema %s %w (storage.private_schemas; provider %q is not in storage.public_epm_providers)", schema, errPrivatePublication, provider)
	}
	if strings.TrimSpace(req.DatastoreKey) != "" {
		return false, fmt.Errorf("schema %s %w from datastore %q: the organization exemption covers this node's own store only", schema, errPrivatePublication, req.DatastoreKey)
	}
	if req.AnnounceExisting {
		return false, fmt.Errorf("schema %s %w by announceExisting: an organization lane is announced by a publication, which checks its records", schema, errPrivatePublication)
	}
	return true, nil
}

// checkOrganizationSelection checks every record the request selects before
// anything is exported: one record that is not an Organization $EPM of the
// request's provider refuses the whole publication.
func (s *ConcreteDatasetPublicationService) checkOrganizationSelection(store *storage.FlatSQLStore, schema string, req DatasetPublicationRequest) error {
	provider := strings.TrimSpace(req.ProviderID)
	if s.selection != nil {
		_, count := s.selection.Fingerprint()
		for i := 0; i < count; i++ {
			record, err := s.selection.Record(i)
			if err != nil {
				return fmt.Errorf("read selected record %d: %w", i, err)
			}
			if record.SourceTags.ProviderID != provider {
				return fmt.Errorf("selected record %s is provider %q, not %q", record.CID, record.SourceTags.ProviderID, provider)
			}
			if err := organizationEPM(record.Data); err != nil {
				return fmt.Errorf("record %s: %w", record.CID, err)
			}
		}
		return nil
	}
	if store == nil {
		return errors.New("no store to check the records in")
	}
	records, err := store.QueryIndexedRecords(storage.IndexedRecordQuery{
		SchemaName:          schema,
		ProviderID:          provider,
		SourceName:          strings.TrimSpace(req.SourceName),
		BatchID:             strings.TrimSpace(req.BatchID),
		AllowLargeResultSet: true,
	})
	if err != nil {
		return fmt.Errorf("read the selected records: %w", err)
	}
	for _, record := range records {
		if record.SourceTags.ProviderID != "" && record.SourceTags.ProviderID != provider {
			return fmt.Errorf("selected record %s is provider %q, not %q", record.CID, record.SourceTags.ProviderID, provider)
		}
		if err := organizationEPM(record.Data); err != nil {
			return fmt.Errorf("record %s: %w", record.CID, err)
		}
	}
	return nil
}

// checkOrganizationExport checks an exported shard before it is pinned, when
// the publication is the organization exemption.
func (s *ConcreteDatasetPublicationService) checkOrganizationExport(export *storage.DatasetExport) error {
	if s == nil || !s.organizationEPMOnly {
		return nil
	}
	if export == nil || strings.TrimSpace(export.ShardPath) == "" {
		return errors.New("the export has no shard to check")
	}
	shard, err := os.ReadFile(export.ShardPath)
	if err != nil {
		return fmt.Errorf("read shard: %w", err)
	}
	frames := 0
	for at := 0; at < len(shard); {
		if at+4 > len(shard) {
			return fmt.Errorf("shard %s: truncated frame at byte %d", export.ShardCID, at)
		}
		end := at + 4 + int(binary.LittleEndian.Uint32(shard[at:at+4]))
		if end > len(shard) || end < at+4 {
			return fmt.Errorf("shard %s: frame at byte %d overruns the shard", export.ShardCID, at)
		}
		if err := organizationEPM(shard[at+4 : end]); err != nil {
			return fmt.Errorf("shard frame %d: %w", frames, err)
		}
		frames++
		at = end
	}
	if frames != export.RecordCount {
		return fmt.Errorf("shard holds %d frames, the export %d records", frames, export.RecordCount)
	}
	return nil
}

// organizationEPM refuses anything but an $EPM whose ENTITY_TYPE is
// Organization: User, Node, an absent field (User by default) and any
// ordinal this node does not know.
func organizationEPM(record []byte) (err error) {
	body := record
	if len(body) >= 12 && int(binary.LittleEndian.Uint32(body[:4])) == len(body)-4 && string(body[8:12]) == "$EPM" {
		body = body[4:]
	}
	if len(body) < 8 || !flatbuffers.BufferHasIdentifier(body, "$EPM") {
		return errors.New("not an $EPM record")
	}
	defer func() {
		if recover() != nil {
			err = errors.New("malformed $EPM record")
		}
	}()
	if kind := standardsEPM.GetRootAsEPM(body, 0).ENTITY_TYPE(); kind != epmEntityTypeOrganization {
		return fmt.Errorf("ENTITY_TYPE %d is not Organization (%d): only organization $EPM records are published from a private EPM.fbs", int8(kind), int8(epmEntityTypeOrganization))
	}
	return nil
}

// announcementSchemas are the schema topics a publication's $PNM is announced
// on besides PNM.fbs. The organization exemption announces on PNM.fbs alone:
// its own schema's topic is private.
func (s *ConcreteDatasetPublicationService) announcementSchemas(schema string, req DatasetPublicationRequest) []string {
	if s != nil && s.organizationEPMOnly {
		return append([]string(nil), req.AnnouncementSchemas...)
	}
	return append([]string{schema}, req.AnnouncementSchemas...)
}
