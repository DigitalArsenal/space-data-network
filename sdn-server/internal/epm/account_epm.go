package epm

// The EPMs of the accounts of a node (stack #3982, #4030). There are two:
//
//   - An account's own EPM, signed by the lasting key of its page. The page is
//     a node of the network like any other, so its EPM is the EPM of a peer:
//     the same check, the same source. The account's node keeps it pinned.
//   - One this node signs for an account whose page has no such key: the
//     node's own dashboard. KEYS[0] is the account's signing key, the subject;
//     KEYS[1] is the node's, the issuer. The details are encrypted for the
//     node and the readers the account chose, unless it chose otherwise.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// AccountPinRole marks the pins of the EPMs of a node's accounts.
const AccountPinRole = "account-epm"

var (
	// ErrNoAccountSigningKey is returned when the subject account has no bound
	// signing key. Without one the record would have no subject at all.
	ErrNoAccountSigningKey = errors.New("account has no bound signing key")
	// ErrNoIssuerSigningKey is returned when this node holds no signing key, so
	// it cannot issue a custodial record for anybody.
	ErrNoIssuerSigningKey = errors.New("node holds no signing key to issue an account EPM with")
	// ErrNotTheAccounts refuses an EPM another key signed than the one that
	// sent it.
	ErrNotTheAccounts = errors.New("the profile is not signed by the key of this account's page")
)

// AccountSubject is everything the node is allowed to say about WHO an account
// EPM is about: the literal signing public key the auth store bound to that
// account. Nothing else about the account reaches the record except the profile
// fields the account itself sent.
type AccountSubject struct {
	// SigningPubKeyHex is the account's Ed25519 signing public key, hex, as the
	// auth user store holds it (users.signing_pubkey_hex).
	SigningPubKeyHex string
}

// IsOwnEPM reports whether an account's EPM is signed by its own page, not by
// its node.
func IsOwnEPM(record []byte) bool {
	id, err := PeerIDFromEPM(record)
	return err == nil && id != "" && isSignedEPM(record)
}

// FileAccountEPM files the EPM an account's page signed, with the page's own
// list of who reads it (a $OGR record encrypted for the page, or nil). signer
// is the key the account's page proved to hold.
func (s *Service) FileAccountEPM(record, readers, signer []byte) error {
	verified, err := VerifyPeerEPM(record, "", time.Now().UTC())
	if err != nil {
		return err
	}
	if len(signer) == 0 || verified.SigningAlgorithm != PQSigningAlgorithm || verified.SigningPublicKeyHex != hex.EncodeToString(signer) || verified.PeerID == s.peerID {
		return ErrNotTheAccounts
	}
	if len(readers) > 0 {
		list, err := sds.ParseSealedRecord(readers)
		if err != nil || !bytes.HasPrefix(list.Blanked()[4:], []byte("$OGR")) || list.Verify(signer) != nil {
			return ErrNotTheAccounts
		}
	}
	if err := s.VerifyAndStorePeerEPM(verified.PeerID, record); err != nil {
		return err
	}
	if len(readers) == 0 || s.store == nil {
		return nil
	}
	schema, tags := sds.SealedSchemaName(ogrSchema), peerTags(s.peerID, verified.PeerID)
	kept, err := s.store.StoreWithSourceTags(schema, sds.BareRecord(readers), tags.ProducerPeerID, nil, tags)
	if err != nil {
		return err
	}
	// Only the newest list counts, and this node cannot read which that is.
	earlier, err := s.store.QueryRawRecordMetadata(context.Background(), accountLists(tags))
	for _, list := range earlier {
		if list.CID != kept {
			err = errors.Join(err, s.store.Delete(schema, list.CID))
		}
	}
	return err
}

func accountLists(tags storage.SourceTags) storage.RawRecordQuery {
	return storage.RawRecordQuery{
		SchemaName: sds.SealedSchemaName(ogrSchema),
		ProviderID: tags.ProviderID, SourceName: tags.SourceName, ProducerPeerID: tags.ProducerPeerID,
		Limit: epmPage,
	}
}

// AccountReaders is the list FileAccountEPM filed last with an account's own
// EPM, or nil.
func (s *Service) AccountReaders(record []byte) ([]byte, error) {
	verified, err := VerifyPeerEPM(record, "", time.Time{})
	if err != nil || s.store == nil {
		return nil, err
	}
	lists, err := s.store.QueryRawRecords(accountLists(peerTags(s.peerID, verified.PeerID)))
	if err != nil || len(lists) == 0 {
		return nil, err
	}
	return lists[0].Data, nil
}

// AccountEPMTags are the source tags of an account's EPM: those of a peer's
// when its page signed it.
func AccountEPMTags(node, subjectKeyHex string, record []byte) storage.SourceTags {
	if IsOwnEPM(record) {
		id, _ := PeerIDFromEPM(record)
		return storage.SourceTags{ProviderID: node, SourceName: PeersSource, ProducerPeerID: id}
	}
	return accountTags(node, subjectKeyHex)
}

// accountTags mark what this node signed for an account.
func accountTags(node, subjectKeyHex string) storage.SourceTags {
	name := strings.ToLower(strings.TrimSpace(subjectKeyHex))
	if len(name) > 16 {
		name = name[:16]
	}
	return storage.SourceTags{ProviderID: "account", SourceName: name, ProducerPeerID: node}
}

// IssueAccountEPM is an account's EPM signed by this node, its details
// encrypted unless sharing says otherwise.
func (s *Service) IssueAccountEPM(profile *Profile, subject AccountSubject, sharing Sharing) ([]byte, error) {
	record, err := s.BuildAccountEPM(profile, subject)
	if err != nil || sharing.Clear {
		return record, err
	}
	if s.store == nil || s.postQuantum() == nil {
		return nil, ErrCannotEncryptProfile
	}
	_, record, err = s.store.SealRecord(epmSchema, record, sharing.keys())
	return record, err
}

// SaveAccountSharing files who reads the EPM this node signed for an account.
// Every such EPM has the list, one in the clear too.
func (s *Service) SaveAccountSharing(subject AccountSubject, sharing Sharing) error {
	pq := s.postQuantum()
	if s.store == nil || pq == nil {
		return nil
	}
	owner := strings.ToLower(strings.TrimSpace(subject.SigningPubKeyHex))
	return saveReaders(s.store, accountTags(s.peerID.String(), owner), owner, pq, uint64(time.Now().UnixMilli()), sharing.Readers)
}

// OpenAccountEPM is an EPM this node signed for an account, in the clear, and
// who reads its details. listed is false for one without that list.
func (s *Service) OpenAccountEPM(record []byte, subject AccountSubject) (open []byte, sharing Sharing, listed bool, err error) {
	open, sharing.Clear = record, !IsSealedEPM(record)
	if s.store == nil {
		return open, sharing, true, nil
	}
	if !sharing.Clear {
		bare, err := s.store.OpenRecord(epmSchema, record)
		if err != nil {
			return nil, sharing, false, err
		}
		if bare == nil {
			return nil, sharing, false, errors.New("it is encrypted for other keys than this node's")
		}
		open = sds.EPMView(bare)
	}
	pq := s.postQuantum()
	if pq == nil {
		return open, sharing, true, nil
	}
	owner := strings.ToLower(strings.TrimSpace(subject.SigningPubKeyHex))
	sharing.Readers, _, err = loadReaders(s.store, accountTags(s.peerID.String(), owner), owner, pq, math.MaxUint64)
	if errors.Is(err, errNoReaders) {
		return open, sharing, false, nil
	}
	return open, sharing, true, err
}

func (s *Service) postQuantum() *pqcrypto.Identity {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pq
}

// BuildAccountEPM builds and signs an EPM about subject with the profile
// fields of profile, in the clear. It builds the record once unsigned, signs
// the canonical payload of those bytes and builds it again with the signature.
func (s *Service) BuildAccountEPM(profile *Profile, subject AccountSubject) ([]byte, error) {
	if profile == nil {
		profile = &Profile{}
	}
	// The photo goes on the record as on the node's own card (PHOTO, SDS
	// 1.239.0). One the node cannot put there is left out, not an error: an
	// editor sends whatever picture it has along with the names.
	if photo, err := NodePhotoDataURL(profile.PhotoDataURL); photo != profile.PhotoDataURL || err != nil {
		kept := *profile
		kept.PhotoDataURL = photo
		profile = &kept
	}
	// §18 validation runs on account input too: a rejected derivation path is
	// operator input and must be reported verbatim, exactly as on the node lane.
	if err := ValidateProfileKeyPaths(profile); err != nil {
		return nil, err
	}

	subjectKeyHex := strings.ToLower(strings.TrimSpace(subject.SigningPubKeyHex))
	if subjectKeyHex == "" {
		return nil, ErrNoAccountSigningKey
	}
	if raw, err := hex.DecodeString(subjectKeyHex); err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: signing_pubkey_hex is not a 32-byte Ed25519 key", ErrNoAccountSigningKey)
	}

	s.mu.RLock()
	algorithm, issuerKeyHex, signer := s.issuerSigningMaterialLocked()
	s.mu.RUnlock()
	if issuerKeyHex == "" || signer == nil {
		return nil, ErrNoIssuerSigningKey
	}

	signatureTimestamp := time.Now().Unix()
	unsigned, err := buildAccountEPMBytes(profile, subjectKeyHex, algorithm, issuerKeyHex, "", signatureTimestamp)
	if err != nil {
		return nil, err
	}
	payload, err := EPMSigningPayload(unsigned)
	if err != nil {
		return nil, fmt.Errorf("derive account EPM signing payload: %w", err)
	}
	signature, err := signer(payload)
	if err != nil {
		return nil, fmt.Errorf("sign account EPM: %w", err)
	}
	return buildAccountEPMBytes(profile, subjectKeyHex, algorithm, issuerKeyHex, hex.EncodeToString(signature), signatureTimestamp)
}

// issuerSigningMaterialLocked is the key that signs the node's own EPM, and a
// function that signs with it. Caller holds s.mu.
func (s *Service) issuerSigningMaterialLocked() (algorithm, publicHex string, sign func([]byte) ([]byte, error)) {
	algorithm, publicHex = s.outerSignerInfoLocked()
	switch {
	case s.pq != nil:
		seed := s.pq.AuthSeed
		sign = func(payload []byte) ([]byte, error) { return pqcrypto.MLDSA65Sign(seed, payload) }
	case s.identity != nil && s.identity.SigningPrivKey != nil:
		sign = s.identity.SigningPrivKey.Sign
	case len(s.runtimeSigningKey) == ed25519.PrivateKeySize:
		key := s.runtimeSigningKey
		sign = func(payload []byte) ([]byte, error) { return ed25519.Sign(key, payload), nil }
	}
	return algorithm, publicHex, sign
}

// AccountEPMSubjectKeyHex reads the subject key back out of an account EPM: the
// FIRST signing key in KEYS, which is the account by construction above. The
// reconciler uses it to confirm a stored record still belongs to the binding it
// is filed under.
func AccountEPMSubjectKeyHex(epmData []byte) string {
	record := sds.ReadEPM(epmData)
	if record == nil {
		return ""
	}
	key := new(EPM.CryptoKey)
	for i := 0; i < record.KEYSLength(); i++ {
		if record.KEYS(key, i) && key.KEY_TYPE() == EPM.KeyTypeSigning {
			return strings.ToLower(strings.TrimSpace(string(key.PUBLIC_KEY())))
		}
	}
	return ""
}

// SameAccountEPM reports whether two account EPMs say the same: the same
// profile about the same keys, whenever each was signed.
func SameAccountEPM(a, b []byte) bool {
	pa, err := DecodeProfileEPM(a)
	if err != nil {
		return false
	}
	pb, err := DecodeProfileEPM(b)
	return err == nil && reflect.DeepEqual(pa, pb) && slices.Equal(accountEPMKeys(a), accountEPMKeys(b))
}

func accountEPMKeys(epmData []byte) []string {
	record := EPM.GetSizePrefixedRootAsEPM(epmData, 0)
	key := new(EPM.CryptoKey)
	var keys []string
	for i := 0; i < record.KEYSLength(); i++ {
		if record.KEYS(key, i) {
			keys = append(keys, string(key.PUBLIC_KEY()))
		}
	}
	return keys
}

// AccountEPMJSON projects an account's EPM as the node EPM JSON endpoint does.
func AccountEPMJSON(epmData []byte) map[string]interface{} {
	record := sds.ReadEPM(epmData)
	if record == nil {
		return nil
	}
	result := EPMRecordJSON(record)
	if photo := string(record.PHOTO()); photo != "" {
		result["photo_data_url"] = photo
	}
	result["directory_kind"] = "account"
	result["entity_type"] = "user"
	return result
}

// buildAccountEPMBytes serializes the account EPM wire bytes. Deterministic for
// a fixed profile, subject, issuer, signature and timestamp — which is what
// makes the unsigned pre-image pass and the signed pass agree.
func buildAccountEPMBytes(profile *Profile, subjectKeyHex, issuerAlgorithm, issuerKeyHex, signatureHex string, signatureTimestamp int64) ([]byte, error) {
	builder := flatbuffers.NewBuilder(1024)

	// Every string offset must be created BEFORE the tables that reference it.
	fields := createProfileFieldOffsets(builder, profile)

	subjectPubOff := builder.CreateString(subjectKeyHex)
	issuerPubOff := builder.CreateString(issuerKeyHex)
	ed25519AlgOff := builder.CreateString("ed25519")
	issuerAlgOff := builder.CreateString(issuerAlgorithm)
	hexEncodingOff := builder.CreateString("hex")

	EPM.CryptoKeyStart(builder)
	EPM.CryptoKeyAddPUBLIC_KEY(builder, subjectPubOff)
	EPM.CryptoKeyAddADDRESS_TYPE(builder, ed25519AlgOff)
	EPM.CryptoKeyAddALGORITHM(builder, ed25519AlgOff)
	EPM.CryptoKeyAddENCODING(builder, hexEncodingOff)
	EPM.CryptoKeyAddKEY_TYPE(builder, EPM.KeyTypeSigning)
	subjectKeyOff := EPM.CryptoKeyEnd(builder)

	EPM.CryptoKeyStart(builder)
	EPM.CryptoKeyAddPUBLIC_KEY(builder, issuerPubOff)
	EPM.CryptoKeyAddADDRESS_TYPE(builder, issuerAlgOff)
	EPM.CryptoKeyAddALGORITHM(builder, issuerAlgOff)
	EPM.CryptoKeyAddENCODING(builder, hexEncodingOff)
	EPM.CryptoKeyAddKEY_TYPE(builder, EPM.KeyTypeSigning)
	issuerKeyOff := EPM.CryptoKeyEnd(builder)

	// Subject first, issuer second: KEYS[0] is who the record is ABOUT.
	keyOffsets := []flatbuffers.UOffsetT{subjectKeyOff, issuerKeyOff}
	if subjectKeyHex == issuerKeyHex {
		// The node signing in as itself: one key, stated once.
		keyOffsets = keyOffsets[:1]
	}
	EPM.EPMStartKEYSVector(builder, len(keyOffsets))
	for i := len(keyOffsets) - 1; i >= 0; i-- {
		builder.PrependUOffsetT(keyOffsets[i])
	}
	keysOff := builder.EndVector(len(keyOffsets))

	var signatureOff, photoOff flatbuffers.UOffsetT
	if signatureHex != "" {
		signatureOff = builder.CreateString(signatureHex)
	}
	if profile.PhotoDataURL != "" {
		photoOff = builder.CreateString(profile.PhotoDataURL)
	}

	EPM.EPMStart(builder)
	EPM.EPMAddENTITY_TYPE(builder, EPM.EntityTypeUser)
	if photoOff != 0 {
		EPM.EPMAddPHOTO(builder, photoOff)
	}
	addProfileFieldOffsets(builder, fields)
	EPM.EPMAddKEYS(builder, keysOff)
	if signatureOff != 0 {
		EPM.EPMAddSIGNATURE(builder, signatureOff)
	}
	EPM.EPMAddSIGNATURE_ALGORITHM(builder, issuerAlgOff)
	EPM.EPMAddSIGNATURE_TIMESTAMP(builder, signatureTimestamp)
	epmOff := EPM.EPMEnd(builder)

	EPM.FinishSizePrefixedEPMBuffer(builder, epmOff)

	result := make([]byte, len(builder.FinishedBytes()))
	copy(result, builder.FinishedBytes())
	return result, nil
}

// profileFieldOffsets holds the built offsets of every operator-editable EPM
// field, so the strings/tables can be created before EPMStart (a FlatBuffers
// requirement) and added after it.
type profileFieldOffsets struct {
	dn, legalName, familyName, givenName   flatbuffers.UOffsetT
	additionalName, prefix, suffix         flatbuffers.UOffsetT
	jobTitle, occupation, email, telephone flatbuffers.UOffsetT
	address, alternateNames                flatbuffers.UOffsetT
}

func createProfileFieldOffsets(builder *flatbuffers.Builder, p *Profile) profileFieldOffsets {
	var out profileFieldOffsets
	if p == nil {
		return out
	}
	create := func(value string) flatbuffers.UOffsetT {
		if strings.TrimSpace(value) == "" {
			return 0
		}
		return builder.CreateString(value)
	}
	out.dn = create(p.DN)
	out.legalName = create(p.LegalName)
	out.familyName = create(p.FamilyName)
	out.givenName = create(p.GivenName)
	out.additionalName = create(p.AdditionalName)
	out.prefix = create(p.HonorificPrefix)
	out.suffix = create(p.HonorificSuffix)
	out.jobTitle = create(p.JobTitle)
	out.occupation = create(p.Occupation)
	out.email = create(p.Email)
	out.telephone = create(p.Telephone)

	if p.Address != nil && !p.Address.IsEmpty() {
		country := create(p.Address.Country)
		region := create(p.Address.Region)
		locality := create(p.Address.Locality)
		postal := create(p.Address.PostalCode)
		street := create(p.Address.Street)
		poBox := create(p.Address.POBox)
		EPM.AddressStart(builder)
		if country != 0 {
			EPM.AddressAddCOUNTRY(builder, country)
		}
		if region != 0 {
			EPM.AddressAddREGION(builder, region)
		}
		if locality != 0 {
			EPM.AddressAddLOCALITY(builder, locality)
		}
		if postal != 0 {
			EPM.AddressAddPOSTAL_CODE(builder, postal)
		}
		if street != 0 {
			EPM.AddressAddSTREET(builder, street)
		}
		if poBox != 0 {
			EPM.AddressAddPOST_OFFICE_BOX_NUMBER(builder, poBox)
		}
		out.address = EPM.AddressEnd(builder)
	}

	names := make([]flatbuffers.UOffsetT, 0, len(p.AlternateNames))
	for _, name := range p.AlternateNames {
		if strings.TrimSpace(name) == "" {
			continue
		}
		names = append(names, builder.CreateString(name))
	}
	if len(names) > 0 {
		EPM.EPMStartALTERNATE_NAMESVector(builder, len(names))
		for i := len(names) - 1; i >= 0; i-- {
			builder.PrependUOffsetT(names[i])
		}
		out.alternateNames = builder.EndVector(len(names))
	}
	return out
}

func addProfileFieldOffsets(builder *flatbuffers.Builder, o profileFieldOffsets) {
	if o.dn != 0 {
		EPM.EPMAddDN(builder, o.dn)
	}
	if o.legalName != 0 {
		EPM.EPMAddLEGAL_NAME(builder, o.legalName)
	}
	if o.familyName != 0 {
		EPM.EPMAddFAMILY_NAME(builder, o.familyName)
	}
	if o.givenName != 0 {
		EPM.EPMAddGIVEN_NAME(builder, o.givenName)
	}
	if o.additionalName != 0 {
		EPM.EPMAddADDITIONAL_NAME(builder, o.additionalName)
	}
	if o.prefix != 0 {
		EPM.EPMAddHONORIFIC_PREFIX(builder, o.prefix)
	}
	if o.suffix != 0 {
		EPM.EPMAddHONORIFIC_SUFFIX(builder, o.suffix)
	}
	if o.jobTitle != 0 {
		EPM.EPMAddJOB_TITLE(builder, o.jobTitle)
	}
	if o.occupation != 0 {
		EPM.EPMAddOCCUPATION(builder, o.occupation)
	}
	if o.email != 0 {
		EPM.EPMAddEMAIL(builder, o.email)
	}
	if o.telephone != 0 {
		EPM.EPMAddTELEPHONE(builder, o.telephone)
	}
	if o.address != 0 {
		EPM.EPMAddADDRESS(builder, o.address)
	}
	if o.alternateNames != 0 {
		EPM.EPMAddALTERNATE_NAMES(builder, o.alternateNames)
	}
}
