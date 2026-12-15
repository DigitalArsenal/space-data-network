// Command stream-signature-e2e checks that the node's signature on a data_proxy
// answer can never serve as another node signature, and that no other node
// signature can serve as one (stack #2414; Seal Council 2026-12-15, the
// HEPHAESTUS condition).
//
//	go run ./cmd/stream-signature-e2e
//
// One ML-DSA-65 key, made fresh for this run, signs everything, as the node's
// one publication key does in production:
//   - an answer stream, as its $SSG trailer (internal/streamseal);
//   - a module artifact (internal/modulesign, SDN-MODULE-PUBLICATION-V1);
//   - an update manifest (internal/updatesign, SDN-UPDATE-MANIFEST-V1);
//   - an update signal (SDN-UPDATE-SIGNAL-V1).
//
// Each genuine signature verifies through its own real verifier, the control.
// Then:
//   - the stream signature is presented to the module, manifest and signal
//     verifiers in place of theirs, and each refuses it;
//   - each of their signatures is presented to the stream verifier in place of
//     the stream signature, and it refuses each one.
//
// Also checked:
//   - sigdomain.Statement refuses the stream label;
//   - no registered domain equals or prefixes the label;
//   - the stream verifier refuses a tampered byte, another request-target,
//     and another key.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	MBL "github.com/DigitalArsenal/spacedatastandards.org/lib/go/MBL"
	SSG "github.com/DigitalArsenal/spacedatastandards.org/lib/go/SSG"
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/spacedatanetwork/sdn-server/internal/modulert"
	"github.com/spacedatanetwork/sdn-server/internal/modulesign"
	"github.com/spacedatanetwork/sdn-server/internal/pqcrypto"
	"github.com/spacedatanetwork/sdn-server/internal/sigdomain"
	"github.com/spacedatanetwork/sdn-server/internal/streamseal"
	"github.com/spacedatanetwork/sdn-server/internal/update"
	"github.com/spacedatanetwork/sdn-server/internal/updatesign"
)

var failures int

func check(ok bool, format string, args ...any) {
	if !ok {
		failures++
	}
	verdict := "PASS"
	if !ok {
		verdict = "FAIL"
	}
	fmt.Printf("%s %s\n", verdict, fmt.Sprintf(format, args...))
}

// refused reports whether err is a refusal, and how it reads.
func refused(err error) (bool, string) {
	if err == nil {
		return false, "ACCEPTED"
	}
	msg := err.Error()
	if len(msg) > 140 {
		msg = msg[:140] + "..."
	}
	return true, msg
}

func must[T any](v T, err error) T {
	if err != nil {
		fmt.Printf("FAIL setup: %v\n", err)
		os.Exit(1)
	}
	return v
}

func sizePrefixed(payload []byte) []byte {
	return append(binary.LittleEndian.AppendUint32(nil, uint32(len(payload))), payload...)
}

// signatureOf is the SIGNATURE of a stream's final $SSG frame.
func signatureOf(stream []byte) []byte {
	last := 0
	for at := 0; at < len(stream); at += 4 + int(binary.LittleEndian.Uint32(stream[at:])) {
		last = at
	}
	return SSG.GetRootAsSSG(stream[last+4:], 0).SIGNATUREBytes()
}

// withSignature is stream with its trailer's SIGNATURE bytes replaced by sig
// (every ML-DSA-65 signature is 3309 bytes, so it is replaced in place).
func withSignature(stream, sig []byte) []byte {
	own := signatureOf(stream)
	at := bytes.LastIndex(stream, own)
	out := bytes.Clone(stream)
	copy(out[at:at+len(own)], sig)
	return out
}

// signedModule is wasm with a publication trailer, the SDS $REC record
// collection whose MBL bundle carries entry as its signature entry:
// wasm || REC || uint32le(len REC) || "$REC".
func signedModule(wasm []byte, entry modulesign.SignatureEntry) []byte {
	payload := must(json.Marshal(entry))
	b := flatbuffers.NewBuilder(4096)
	entryID := b.CreateString("module-signature")
	payloadOff := b.CreateByteVector(payload)
	MBL.ModuleBundleEntryStart(b)
	MBL.ModuleBundleEntryAddEntryId(b, entryID)
	MBL.ModuleBundleEntryAddRole(b, MBL.ModuleBundleEntryRoleSIGNATURE)
	MBL.ModuleBundleEntryAddPayload(b, payloadOff)
	entryOff := MBL.ModuleBundleEntryEnd(b)
	MBL.MBLStartEntriesVector(b, 1)
	b.PrependUOffsetT(entryOff)
	entries := b.EndVector(1)
	MBL.MBLStart(b)
	MBL.MBLAddBundleVersion(b, 1)
	MBL.MBLAddEntries(b, entries)
	mbl := MBL.MBLEnd(b)
	// One REC record: slot 0 its union type, slot 1 the MBL table, slot 2 its standard.
	standard := b.CreateString("MBL")
	b.StartObject(3)
	b.PrependByteSlot(0, 1, 0)
	b.PrependUOffsetTSlot(1, mbl, 0)
	b.PrependUOffsetTSlot(2, standard, 0)
	record := b.EndObject()
	b.StartVector(4, 1, 4)
	b.PrependUOffsetT(record)
	records := b.EndVector(1)
	b.StartObject(2)
	b.PrependUOffsetTSlot(1, records, 0)
	b.FinishWithFileIdentifier(b.EndObject(), []byte("$REC"))
	rec := b.FinishedBytes()
	out := append(bytes.Clone(wasm), rec...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(rec)))
	return append(out, "$REC"...)
}

// setSignature is a manifest or signal document with signing.signature set.
func setSignature(raw []byte, signature string) []byte {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var doc map[string]any
	must(0, decoder.Decode(&doc))
	doc["signing"].(map[string]any)["signature"] = signature
	return must(json.Marshal(doc))
}

func main() {
	work := must(os.MkdirTemp("", "stream-signature-e2e-"))
	defer os.RemoveAll(work)
	seed := make([]byte, pqcrypto.MLDSASeedSize)
	must(rand.Read(seed))
	pub := must(pqcrypto.MLDSA65PublicKey(seed))
	otherSeed := make([]byte, pqcrypto.MLDSASeedSize)
	must(rand.Read(otherSeed))
	otherPub := must(pqcrypto.MLDSA65PublicKey(otherSeed))
	keySum := sha256.Sum256(pub)
	fmt.Printf("PASS one fresh ML-DSA-65 key signs every statement (public key sha256 %x...)\n", keySum[:8])

	// ---- the answer stream and its $SSG trailer -------------------------------------------------------------------
	target := "/api/v1/source/test-proxy/records?schema=OMM&limit=2"
	answer := append(sizePrefixed([]byte("page header frame...")), sizePrefixed([]byte("record frame........"))...)
	signer := must(streamseal.NewSigner(seed))
	trailer := must(signer.Trailer(target, uint64(len(answer)), sha256.Sum256(answer), time.Now()))
	stream := append(bytes.Clone(answer), trailer...)
	verified, err := streamseal.Verify(stream, target, pub)
	check(err == nil && verified != nil && bytes.Equal(verified.Covered, answer),
		"a signed answer verifies (%d covered bytes, %d-byte $SSG trailer): %v", len(answer), len(trailer), err)
	tampered := bytes.Clone(stream)
	tampered[len(answer)-3] ^= 0x01
	ok, why := refused(func() error { _, err := streamseal.Verify(tampered, target, pub); return err }())
	check(ok, "one tampered byte is refused: %s", why)
	ok, why = refused(func() error {
		_, err := streamseal.Verify(stream, strings.Replace(target, "limit=2", "limit=3", 1), pub)
		return err
	}())
	check(ok, "another request-target is refused: %s", why)
	ok, why = refused(func() error { _, err := streamseal.Verify(stream, target, otherPub); return err }())
	check(ok, "another key is refused: %s", why)
	streamSig := signatureOf(stream)

	// ---- the label is outside the Statement() registry ------------------------------------------------------------
	sum := sha256.Sum256(answer)
	_, err = sigdomain.Statement(streamseal.Domain, sum[:])
	check(errors.Is(err, sigdomain.ErrUnregisteredDomain), "sigdomain.Statement refuses %s: %v", streamseal.Domain, err)
	prefixes := []string{}
	for _, d := range sigdomain.Domains() {
		if strings.HasPrefix(streamseal.Domain, d) {
			prefixes = append(prefixes, d)
		}
	}
	check(len(prefixes) == 0, "no registered domain equals or prefixes %s (registered: %s)", streamseal.Domain, strings.Join(sigdomain.Domains(), ", "))

	// ---- module artifacts -----------------------------------------------------------------------------------------
	wasm := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	moduleSigner := must(modulesign.NewSigner(seed, "e2e-node", modulesign.NewAuditLog(filepath.Join(work, "module-signing.audit.jsonl"))))
	moduleResult := must(moduleSigner.Sign(modulesign.Request{Artifact: wasm, Requester: "stream-signature-e2e"}))
	policy := &modulert.ModuleSignaturePolicy{TrustedSigners: []modulert.PublisherKey{pub}}
	_, status, err := modulert.EnforceModuleSignaturePolicy(policy, signedModule(wasm, moduleResult.Entry))
	check(err == nil && status.Verified, "control: the module signature verifies through modulert (%s, domain %s): %v", status.Reason, moduleResult.StatementDomain, err)
	for _, domain := range []string{sigdomain.DomainModulePublicationV1, "", streamseal.Domain} {
		forged := moduleResult.Entry
		forged.SignatureHex = hex.EncodeToString(streamSig)
		forged.StatementDomain = domain
		_, status, err := modulert.EnforceModuleSignaturePolicy(policy, signedModule(wasm, forged))
		ok, why := refused(err)
		check(ok && !status.Verified, "the stream signature as a module signature (statementDomain %q) is refused: %s", domain, why)
	}
	moduleSig := must(hex.DecodeString(moduleResult.SignatureHex))

	// ---- update manifests -----------------------------------------------------------------------------------------
	updateSigner := must(updatesign.NewSigner(seed, updatesign.NewAuditLog(filepath.Join(work, "update-signing.audit.jsonl"))))
	bundleSum := sha256.Sum256([]byte("bundle payload"))
	wasmSum := sha256.Sum256([]byte("carrier payload"))
	manifestRaw := must(json.Marshal(map[string]any{
		"schema": update.ManifestSchema, "update_id": "stream-signature-e2e", "version": "1.2.3", "sequence": 7, "channel": "beta",
		"created_at": "2026-12-01T00:00:00Z", "expires_at": "2027-12-01T00:00:00Z",
		"target":  map[string]any{"platform": "linux", "arch": "amd64", "kind": "cli-bundle"},
		"bundle":  map[string]any{"hash": hex.EncodeToString(bundleSum[:]), "size": 14, "format": "tar.gz"},
		"wasm":    map[string]any{"hash": hex.EncodeToString(wasmSum[:])},
		"signing": map[string]any{"key_id": updateSigner.KeyID(), "algorithm": updatesign.SignatureAlgorithm, "statement_domain": sigdomain.DomainUpdateManifestV1},
	}))
	manifestResult := must(updateSigner.Sign(updatesign.Request{Manifest: manifestRaw, Requester: "stream-signature-e2e"}))
	roots := update.TrustedRoots{updateSigner.KeyID(): manifestResult.PublicKeyB64}
	verifyManifest := func(signature string) error {
		manifest, err := update.ParseManifest(setSignature(manifestRaw, signature))
		if err != nil {
			return err
		}
		return manifest.VerifySignature(roots)
	}
	err = verifyManifest(manifestResult.SignatureB64)
	check(err == nil, "control: the manifest signature verifies through update.Manifest.VerifySignature: %v", err)
	ok, why = refused(verifyManifest(base64.StdEncoding.EncodeToString(streamSig)))
	check(ok, "the stream signature as a manifest signature is refused: %s", why)
	manifestSig := must(base64.StdEncoding.DecodeString(manifestResult.SignatureB64))

	// ---- update signals -------------------------------------------------------------------------------------------
	signal := &update.Signal{
		UpdateID: "stream-signature-e2e", Version: "1.2.3", Sequence: 7, Channel: "beta",
		Target:      update.ManifestTarget{Platform: "linux", Arch: "amd64", Kind: "cli-bundle"},
		ManifestURL: "https://updates.example.org/beta/manifest.json", CarrierURL: "https://updates.example.org/beta/carrier.wasm",
		PublishedAt: time.Now().UTC().Format(time.RFC3339), ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		Signing: update.SignalSigning{KeyID: updateSigner.KeyID()},
	}
	unsignedSignal := must(signal.Marshal())
	statement := must(update.SignalStatement(unsignedSignal))
	signalResult := must(updateSigner.SignSignal(updatesign.SignalRequest{Signal: unsignedSignal, Statement: statement, Requester: "stream-signature-e2e"}))
	verifySignal := func(signature string) error {
		parsed, err := update.ParseSignal(setSignature(unsignedSignal, signature))
		if err != nil {
			return err
		}
		return parsed.Verify(update.SignalVerifyOptions{TrustedRoots: roots})
	}
	err = verifySignal(signalResult.SignatureB64)
	check(err == nil, "control: the signal signature verifies through update.Signal.Verify: %v", err)
	ok, why = refused(verifySignal(base64.StdEncoding.EncodeToString(streamSig)))
	check(ok, "the stream signature as a signal signature is refused: %s", why)
	signalSig := must(base64.StdEncoding.DecodeString(signalResult.SignatureB64))

	// ---- the other direction: their signatures as the stream signature ---------------------------------------------
	for _, foreign := range []struct {
		name string
		sig  []byte
	}{{"module", moduleSig}, {"manifest", manifestSig}, {"signal", signalSig}} {
		valid := pqcrypto.MLDSA65Verify(pub, streamseal.Statement(target, 1, uint64(len(answer)), sum[:], keySum[:]), foreign.sig) == nil
		ok, why := refused(func() error { _, err := streamseal.Verify(withSignature(stream, foreign.sig), target, pub); return err }())
		check(ok && !valid && len(foreign.sig) == len(streamSig), "the %s signature (%d bytes, same key) as the stream signature is refused: %s", foreign.name, len(foreign.sig), why)
	}

	if failures > 0 {
		fmt.Printf("\nSTREAM-SIGNATURE-E2E FAIL: %d check(s)\n", failures)
		os.Exit(1)
	}
	fmt.Println("\nSTREAM-SIGNATURE-E2E PASS: a data_proxy answer's $SSG signature verifies, refuses tampering, another target and another key, and is disjoint from the module, update-manifest and update-signal signatures of the same key in both directions")
}
