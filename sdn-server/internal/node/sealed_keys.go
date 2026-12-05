package node

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
)

// PQIdentity derives this node's sdn-pq-hd-purpose-v2 identity from its
// recovery phrase (DigitalArsenal/spacedatanetwork-stack#1629). The caller
// zeroes it with Identity.Zero once done. The first derivation is cached (the
// node already holds its classical private keys in memory the same way), so
// signing a module does not re-run the WASM derivation every time.
func (n *Node) PQIdentity() (*pqcrypto.Identity, error) {
	if n == nil {
		return nil, errors.New("node identity is not loaded")
	}
	n.pqIdentityMu.Lock()
	defer n.pqIdentityMu.Unlock()
	if n.pqIdentity != nil {
		return n.pqIdentity.Clone(), nil
	}
	id, err := n.derivePQIdentity()
	if err != nil {
		return nil, err
	}
	n.pqIdentity = id
	return id.Clone(), nil
}

func (n *Node) derivePQIdentity() (*pqcrypto.Identity, error) {
	if n.identityBundle == nil || n.hdwallet == nil {
		return nil, errors.New("node identity is not loaded")
	}
	bundle := n.identityBundle
	if strings.TrimSpace(bundle.Mnemonic) == "" {
		return nil, errors.New("node identity has no seed")
	}
	seed, err := n.hdwallet.MnemonicToSeed(n.ctx, bundle.Mnemonic, "")
	if err != nil {
		return nil, fmt.Errorf("derive seed: %w", err)
	}
	defer func() {
		for i := range seed {
			seed[i] = 0
		}
	}()
	account := uint32(0)
	if bundle.Identity != nil {
		account = bundle.Identity.Account
	}
	return n.hdwallet.DerivePQIdentity(seed, account)
}

// SealedTransportKeys returns what the $RPC admin transport needs from this
// node's seed: the 96-byte X25519+ML-KEM-768 seed of the encryption key the
// node advertises and the 32-byte ML-DSA-65 seed that signs every response,
// both from sdn-pq-hd-purpose-v2 (purposes 1 and 0). The classical
// secp256k1-at-xpub-path transport key is gone (#1629): there is no fallback.
func (n *Node) SealedTransportKeys() (id *pqcrypto.Identity, err error) {
	return n.PQIdentity()
}

// PublicationSeed is the node's 32-byte ML-DSA-65 publication seed
// (sdn-pq-hd-purpose-v2 purpose 2): the publisher key internal/modulesign
// signs modules with and the module signature policy self-trusts. Nil when
// the identity cannot be derived. The caller zeroes it.
func (n *Node) PublicationSeed() []byte {
	id, err := n.PQIdentity()
	if err != nil {
		return nil
	}
	defer id.Zero()
	return append([]byte(nil), id.PublicationSeed...)
}
