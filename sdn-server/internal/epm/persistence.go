package epm

import "strings"

// Profile holds the user-editable fields of an EPM.
// Cryptographic keys and multiformat addresses are auto-populated from
// the node's DerivedIdentity and are not stored in the profile.
type Profile struct {
	DN              string   `json:"dn,omitempty"`
	LegalName       string   `json:"legal_name,omitempty"`
	FamilyName      string   `json:"family_name,omitempty"`
	GivenName       string   `json:"given_name,omitempty"`
	AdditionalName  string   `json:"additional_name,omitempty"`
	HonorificPrefix string   `json:"honorific_prefix,omitempty"`
	HonorificSuffix string   `json:"honorific_suffix,omitempty"`
	JobTitle        string   `json:"job_title,omitempty"`
	Occupation      string   `json:"occupation,omitempty"`
	Email           string   `json:"email,omitempty"`
	Telephone       string   `json:"telephone,omitempty"`
	PhotoDataURL    string   `json:"photo_data_url,omitempty"`
	Address         *Address `json:"address,omitempty"`
	AlternateNames  []string `json:"alternate_names,omitempty"`

	// SigningKeyPath / EncryptionKeyPath are the operator-editable BIP-32
	// derivation paths behind the SIGNING PATH / ENCRYPTION PATH fields and
	// their GEN KEY buttons (§18 of graph/tasks/nst-node-admin-contract.md).
	//
	// EMPTY MEANS "use this node's default", never "delete". PUT /api/node/epm
	// is a whole-profile replace (§6), so a client that omits these must not
	// thereby wipe the node's key layout — the resolver treats empty as unset
	// and falls back to the derived defaults.
	//
	// Both are XPUB-DERIVABLE secp256k1 slots and are validated as such:
	// hardened BIP-44 account prefix, NON-hardened below it. A hardened
	// component here would make the key underivable from the published xpub,
	// which is the entire paradigm (§17.8).
	SigningKeyPath    string `json:"signing_key_path,omitempty"`
	EncryptionKeyPath string `json:"encryption_key_path,omitempty"`
}

// Address holds geographic address fields.
type Address struct {
	Country    string `json:"country,omitempty"`
	Region     string `json:"region,omitempty"`
	Locality   string `json:"locality,omitempty"`
	PostalCode string `json:"postal_code,omitempty"`
	Street     string `json:"street,omitempty"`
	POBox      string `json:"po_box,omitempty"`
}

// IsEmpty returns true if all address fields are empty.
func (a *Address) IsEmpty() bool {
	return a.Country == "" && a.Region == "" && a.Locality == "" &&
		a.PostalCode == "" && a.Street == "" && a.POBox == ""
}

// IsEmpty reports that the profile says nothing: the EPM then holds only the
// node's public keys and addresses.
func (p *Profile) IsEmpty() bool {
	return p == nil || p.DN == "" && p.LegalName == "" && p.FamilyName == "" && p.GivenName == "" &&
		p.AdditionalName == "" && p.HonorificPrefix == "" && p.HonorificSuffix == "" &&
		p.JobTitle == "" && p.Occupation == "" && p.Email == "" && p.Telephone == "" &&
		strings.TrimSpace(p.PhotoDataURL) == "" && len(p.AlternateNames) == 0 &&
		(p.Address == nil || p.Address.IsEmpty())
}
