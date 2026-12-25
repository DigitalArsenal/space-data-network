package epm

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	"github.com/spacedatanetwork/sdn-server/internal/peers"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sds"
)

// IsPlaceholderNodeName reports whether a name is a synthetic default rather
// than an operator-chosen node name (matches api.isPlaceholderNodeName and
// dashboard nodes.js isPlaceholderName).
func IsPlaceholderNodeName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || strings.EqualFold(trimmed, "unnamed node") {
		return true
	}
	for _, prefix := range []string{"SDN Node <peer.ID ", "SDN Node 16Uiu", "SDN Node 12D3Koo", "SDN Node Qm"} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// ExtractPeerNameOrg extracts the operator-chosen display name (DN, else
// LEGAL_NAME, else person name) and organization (LEGAL_NAME) from a verified
// size-prefixed $EPM buffer. Placeholder names are ignored.
func ExtractPeerNameOrg(epmBytes []byte) (name string, org string) {
	if len(epmBytes) == 0 || VerifyEPMBuffer(epmBytes) != nil || !EPM.SizePrefixedEPMBufferHasIdentifier(epmBytes) {
		return "", ""
	}
	rec := EPM.GetSizePrefixedRootAsEPM(epmBytes, 0)
	if rec == nil {
		return "", ""
	}
	dn := strings.TrimSpace(string(rec.DN()))
	legal := strings.TrimSpace(string(rec.LEGAL_NAME()))
	if !IsPlaceholderNodeName(legal) {
		org = legal
	}
	if !IsPlaceholderNodeName(dn) {
		name = dn
	} else if !IsPlaceholderNodeName(legal) {
		name = legal
	} else {
		parts := make([]string, 0, 5)
		for _, raw := range [][]byte{
			rec.HONORIFIC_PREFIX(),
			rec.GIVEN_NAME(),
			rec.ADDITIONAL_NAME(),
			rec.FAMILY_NAME(),
			rec.HONORIFIC_SUFFIX(),
		} {
			if s := strings.TrimSpace(string(raw)); s != "" {
				parts = append(parts, s)
			}
		}
		if full := strings.Join(parts, " "); !IsPlaceholderNodeName(full) {
			name = full
		}
	}
	return name, org
}

// ApplyEPMIdentityToPeer copies operator-chosen DN and Organization fields from
// a verified EPM onto a TrustedPeer when present, returning true if either field
// changed.
func ApplyEPMIdentityToPeer(tp *peers.TrustedPeer, epmBytes []byte) bool {
	if tp == nil || len(epmBytes) == 0 {
		return false
	}
	name, org := ExtractPeerNameOrg(epmBytes)
	changed := false
	if name != "" && tp.Name != name {
		tp.Name = name
		changed = true
	}
	if org != "" && tp.Organization != org {
		tp.Organization = org
		changed = true
	}
	return changed
}

// DirectoryRecordJSONFromEPM normalizes a signed EPM into the directory JSON
// shape used by FlatSQL directory records.
func DirectoryRecordJSONFromEPM(epmBytes []byte, fallbackPeerID string) (map[string]any, error) {
	if len(epmBytes) == 0 {
		return nil, ErrEmptyEPMData
	}
	if !EPM.SizePrefixedEPMBufferHasIdentifier(epmBytes) {
		return nil, ErrInvalidEPMData
	}

	epmRecord := EPM.GetSizePrefixedRootAsEPM(epmBytes, 0)
	var kind string
	switch epmRecord.ENTITY_TYPE() {
	case EPM.EntityTypeUser:
		kind = "user"
	case EPM.EntityTypeNode:
		kind = "node"
	case EPM.EntityTypeOrganization:
		kind = "organization"
	default:
		return nil, fmt.Errorf("%w: unknown ENTITY_TYPE %d", ErrInvalidEPMData, epmRecord.ENTITY_TYPE())
	}
	peerID := strings.TrimSpace(fallbackPeerID)
	if peerID == "" {
		peerID = peerIDFromEPM(epmRecord)
	}
	if peerID == "" && kind == "organization" {
		peerID = strings.TrimSpace(string(epmRecord.ORGANIZATION_ID()))
	}
	if peerID == "" {
		return nil, fmt.Errorf("peer_id is required for EPM directory record")
	}

	info := map[string]any{
		"directory_kind": kind,
		"entity_type":    kind,
		"epm_base64":     base64.StdEncoding.EncodeToString(epmBytes),
		"peer_id":        peerID,
	}

	addLowerString(info, "dn", epmRecord.DN())
	addLowerString(info, "legal_name", epmRecord.LEGAL_NAME())
	addLowerString(info, "family_name", epmRecord.FAMILY_NAME())
	addLowerString(info, "given_name", epmRecord.GIVEN_NAME())
	addLowerString(info, "additional_name", epmRecord.ADDITIONAL_NAME())
	addLowerString(info, "honorific_prefix", epmRecord.HONORIFIC_PREFIX())
	addLowerString(info, "honorific_suffix", epmRecord.HONORIFIC_SUFFIX())
	addLowerString(info, "job_title", epmRecord.JOB_TITLE())
	addLowerString(info, "occupation", epmRecord.OCCUPATION())
	addLowerString(info, "email", epmRecord.EMAIL())
	addLowerString(info, "telephone", epmRecord.TELEPHONE())
	addLowerString(info, "organization_id", epmRecord.ORGANIZATION_ID())
	addLowerString(info, "website", epmRecord.WEBSITE())
	addLowerString(info, "parent_organization_id", epmRecord.PARENT_ORGANIZATION_ID())
	if status := epmRecord.ORGANIZATION_STATUS(); status != 0 {
		statusName, ok := EPM.EnumNamesepmOrganizationStatus[status]
		if !ok || statusName == "" {
			return nil, fmt.Errorf("%w: unknown ORGANIZATION_STATUS %d", ErrInvalidEPMData, status)
		}
		info["organization_status"] = statusName
	}
	if n := epmRecord.ORGANIZATION_ROLESLength(); n > 0 {
		roles := make([]string, 0, n)
		for i := 0; i < n; i++ {
			r := epmRecord.ORGANIZATION_ROLES(i)
			roleName, ok := EPM.EnumNamesepmOrganizationRole[r]
			if !ok || roleName == "" {
				return nil, fmt.Errorf("%w: unknown ORGANIZATION_ROLE %d", ErrInvalidEPMData, r)
			}
			roles = append(roles, roleName)
		}
		if len(roles) > 0 {
			info["organization_roles"] = roles
		}
	}
	extID := new(EPM.EPMExternalIdentifier)
	if n := epmRecord.EXTERNAL_IDENTIFIERSLength(); n > 0 {
		exts := make([]map[string]any, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.EXTERNAL_IDENTIFIERS(extID, i) {
				continue
			}
			entry := make(map[string]any)
			addLowerString(entry, "registry", extID.REGISTRY())
			addLowerString(entry, "record_id", extID.RECORD_ID())
			addLowerString(entry, "url", extID.URL())
			if len(entry) > 0 {
				exts = append(exts, entry)
			}
		}
		if len(exts) > 0 {
			info["external_identifiers"] = exts
		}
	}
	logoProv := new(EPM.EPMLogoProvenance)
	if epmRecord.LOGO_PROVENANCE(logoProv) != nil {
		lp := make(map[string]any)
		addLowerString(lp, "source_url", logoProv.SOURCE_URL())
		addLowerString(lp, "retrieved_at", logoProv.RETRIEVED_AT())
		addLowerString(lp, "source_sha256", logoProv.SOURCE_SHA256())
		addLowerString(lp, "license", logoProv.LICENSE())
		addLowerString(lp, "trademark_note", logoProv.TRADEMARK_NOTE())
		addLowerString(lp, "attribution", logoProv.ATTRIBUTION())
		if len(lp) > 0 {
			info["logo_provenance"] = lp
		}
	}
	cp := new(EPM.EPMContactPoint)
	if n := epmRecord.CONTACT_POINTSLength(); n > 0 {
		cps := make([]map[string]any, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.CONTACT_POINTS(cp, i) {
				continue
			}
			entry := make(map[string]any)
			if cpKind := cp.KIND(); cpKind != 0 {
				kindName, ok := EPM.EnumNamesepmContactKind[cpKind]
				if !ok || kindName == "" {
					return nil, fmt.Errorf("%w: unknown CONTACT_POINT KIND %d", ErrInvalidEPMData, cpKind)
				}
				entry["kind"] = kindName
			}
			addLowerString(entry, "label", cp.LABEL())
			addLowerString(entry, "email", cp.EMAIL())
			addLowerString(entry, "telephone", cp.TELEPHONE())
			addLowerString(entry, "url", cp.URL())
			addLowerString(entry, "language", cp.LANGUAGE())
			addLowerString(entry, "source_url", cp.SOURCE_URL())
			cpAddr := new(EPM.Address)
			if cp.ADDRESS(cpAddr) != nil {
				address := make(map[string]any)
				addLowerString(address, "country", cpAddr.COUNTRY())
				addLowerString(address, "region", cpAddr.REGION())
				addLowerString(address, "locality", cpAddr.LOCALITY())
				addLowerString(address, "postal_code", cpAddr.POSTAL_CODE())
				addLowerString(address, "street", cpAddr.STREET())
				addLowerString(address, "post_office_box_number", cpAddr.POST_OFFICE_BOX_NUMBER())
				if len(address) > 0 {
					entry["address"] = address
				}
			}
			if len(entry) > 0 {
				cps = append(cps, entry)
			}
		}
		if len(cps) > 0 {
			info["contact_points"] = cps
		}
	}
	orgSize := new(EPM.EPMOrganizationSize)
	if epmRecord.ORGANIZATION_SIZE(orgSize) != nil {
		osMap := make(map[string]any)
		if tier := orgSize.TIER(); tier != 0 {
			tierName, ok := EPM.EnumNamesepmSizeTier[tier]
			if !ok || tierName == "" {
				return nil, fmt.Errorf("%w: unknown ORGANIZATION_SIZE.TIER %d", ErrInvalidEPMData, tier)
			}
			osMap["tier"] = tierName
		}
		if basis := orgSize.BASIS(); basis != 0 {
			basisName, ok := EPM.EnumNamesepmSizeBasis[basis]
			if !ok || basisName == "" {
				return nil, fmt.Errorf("%w: unknown ORGANIZATION_SIZE.BASIS %d", ErrInvalidEPMData, basis)
			}
			osMap["basis"] = basisName
		}
		if bv := orgSize.BASIS_VALUE(); bv > 0 {
			osMap["basis_value"] = bv
		}
		addLowerString(osMap, "stated_value", orgSize.STATED_VALUE())
		addLowerString(osMap, "as_of", orgSize.AS_OF())
		addLowerString(osMap, "source_url", orgSize.SOURCE_URL())
		addLowerString(osMap, "retrieved_at", orgSize.RETRIEVED_AT())
		if len(osMap) > 0 {
			info["organization_size"] = osMap
		}
	}
	founding := new(EPM.EPMFounding)
	if epmRecord.FOUNDING(founding) != nil {
		fMap := make(map[string]any)
		if year := founding.YEAR(); year > 0 {
			fMap["year"] = year
		}
		addLowerString(fMap, "stated_value", founding.STATED_VALUE())
		addLowerString(fMap, "source_url", founding.SOURCE_URL())
		addLowerString(fMap, "retrieved_at", founding.RETRIEVED_AT())
		if len(fMap) > 0 {
			info["founding"] = fMap
		}
	}

	key := new(EPM.CryptoKey)
	if n := epmRecord.KEYSLength(); n > 0 {
		keys := make([]map[string]any, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.KEYS(key, i) {
				continue
			}
			entry := make(map[string]any)
			addLowerString(entry, "public_key", key.PUBLIC_KEY())
			// §21 (2026-08-19): XPUB, KEY_ADDRESS and KEY_PATH are private/operational
			// and omitted from published directory projections.
			addLowerString(entry, "address_type", key.ADDRESS_TYPE())
			addLowerString(entry, "algorithm", key.ALGORITHM())
			addLowerString(entry, "encoding", key.ENCODING())
			switch key.KEY_TYPE() {
			case EPM.KeyTypeSigning:
				entry["key_type"] = "signing"
			case EPM.KeyTypeEncryption:
				entry["key_type"] = "encryption"
			}
			if len(entry) > 0 {
				keys = append(keys, entry)
			}
		}
		if len(keys) > 0 {
			info["keys"] = keys
		}
	}

	proof := new(EPM.ChainProof)
	if n := epmRecord.CHAIN_PROOFSLength(); n > 0 {
		proofs := make([]map[string]any, 0, n)
		for i := 0; i < n; i++ {
			if !epmRecord.CHAIN_PROOFS(proof, i) {
				continue
			}
			entry := make(map[string]any)
			chain := strings.ToLower(strings.TrimSpace(string(proof.CHAIN())))
			if chain != "" {
				entry["chain"] = chain
			}
			address := strings.TrimSpace(string(proof.ADDRESS()))
			if address != "" {
				entry["address"] = address
				switch chain {
				case "bitcoin":
					info["bitcoin_address"] = address
					addLowerString(info, "bitcoin_key_path", proof.KEY_PATH())
				case "ethereum":
					info["ethereum_address"] = address
					addLowerString(info, "ethereum_key_path", proof.KEY_PATH())
				case "solana":
					info["solana_address"] = address
					addLowerString(info, "solana_key_path", proof.KEY_PATH())
				}
			}
			addLowerString(entry, "public_key", proof.PUBLIC_KEY())
			addLowerString(entry, "key_path", proof.KEY_PATH())
			addLowerString(entry, "signature", proof.SIGNATURE())
			addLowerString(entry, "signed_payload", proof.SIGNED_PAYLOAD())
			addLowerString(entry, "algorithm", proof.ALGORITHM())
			addLowerString(entry, "encoding", proof.ENCODING())
			if len(entry) > 0 {
				proofs = append(proofs, entry)
			}
		}
		if len(proofs) > 0 {
			info["chain_proofs"] = proofs
		}
	}

	if n := epmRecord.MULTIFORMAT_ADDRESSLength(); n > 0 {
		addrs := make([]string, 0, n)
		for i := 0; i < n; i++ {
			if value := strings.TrimSpace(string(epmRecord.MULTIFORMAT_ADDRESS(i))); value != "" {
				addrs = append(addrs, value)
			}
		}
		if len(addrs) > 0 {
			info["multiformat_address"] = addrs
		}
	}

	return info, nil
}

// PeerIDFromEPM returns the first peer identity advertised in the EPM
// multiformat addresses.
func PeerIDFromEPM(epmBytes []byte) (string, error) {
	if len(epmBytes) == 0 {
		return "", ErrEmptyEPMData
	}
	if !EPM.SizePrefixedEPMBufferHasIdentifier(epmBytes) {
		return "", ErrInvalidEPMData
	}
	return peerIDFromEPM(EPM.GetSizePrefixedRootAsEPM(epmBytes, 0)), nil
}

func peerIDFromEPM(epmRecord *EPM.EPM) string {
	for i := 0; i < epmRecord.MULTIFORMAT_ADDRESSLength(); i++ {
		addr := strings.TrimSpace(string(epmRecord.MULTIFORMAT_ADDRESS(i)))
		for _, marker := range []string{"/ipns/", "/p2p/"} {
			if idx := strings.Index(addr, marker); idx >= 0 {
				peerID := strings.TrimSpace(addr[idx+len(marker):])
				if slash := strings.Index(peerID, "/"); slash >= 0 {
					peerID = peerID[:slash]
				}
				if peerID != "" {
					return peerID
				}
			}
		}
	}
	return ""
}

// EncryptionKey is the public key an EPM's owner reads records with: 1,216
// bytes, X25519 and ML-KEM-768.
func EncryptionKey(epmBytes []byte) ([]byte, error) {
	if err := sds.VerifySizePrefixedStructure("EPM.fbs", epmBytes); err != nil {
		return nil, err
	}
	record := EPM.GetSizePrefixedRootAsEPM(epmBytes, 0)
	var key EPM.CryptoKey
	for i := 0; i < record.KEYSLength(); i++ {
		if record.KEYS(&key, i) && key.KEY_TYPE() == EPM.KeyTypeEncryption && string(key.ALGORITHM()) == PQEncryptionAlgorithm {
			pub, err := hex.DecodeString(string(key.PUBLIC_KEY()))
			if err != nil {
				return nil, err
			}
			return pub, pqcrypto.ValidateHybridPublicKey(pub)
		}
	}
	return nil, errors.New("its EPM holds no X25519 and ML-KEM-768 encryption key")
}

func addLowerString(target map[string]any, key string, value []byte) {
	if trimmed := strings.TrimSpace(string(value)); trimmed != "" {
		target[key] = trimmed
	}
}
