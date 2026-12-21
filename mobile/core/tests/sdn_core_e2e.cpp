#include "sdn_core.h"
#include "sdn_core_internal.hpp"
#include "sds_mobile_generated.h"

#include <cassert>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <fstream>
#include <iostream>
#include <string>
#include <vector>

namespace {

void write_file(const std::string &dir, const std::string &name, const uint8_t *data, size_t len) {
  if (dir.empty()) return;
  const std::string full = dir + "/" + name;
  std::ofstream ofs(full, std::ios::binary | std::ios::trunc);
  if (!ofs) {
    std::cerr << "Failed to open output vector file: " << full << "\n";
    std::exit(1);
  }
  ofs.write(reinterpret_cast<const char *>(data), static_cast<std::streamsize>(len));
}

void require(bool cond, const char *msg) {
  if (!cond) {
    std::cerr << "[FAIL] " << msg << "\n";
    std::exit(1);
  }
}

// Build a canonical $OMM FlatBuffer for ISS (NORAD 25544, 51.64 deg inc, ~418 km LEO)
std::vector<uint8_t> build_iss_omm() {
  using namespace sdn::sds;
  flatbuffers::FlatBufferBuilder fbb(512);
  auto name_off = fbb.CreateString("ISS (ZARYA)");
  auto id_off = fbb.CreateString("1998-067A");
  auto center_off = fbb.CreateString("EARTH");
  auto epoch_off = fbb.CreateString("2026-12-20T12:00:00.000Z");

  OMMBuilder ob(fbb);
  ob.add_CCSDS_OMM_VERS(2.0);
  ob.add_OBJECT_NAME(name_off);
  ob.add_OBJECT_ID(id_off);
  ob.add_CENTER_NAME(center_off);
  ob.add_EPOCH(epoch_off);
  ob.add_MEAN_MOTION(15.5015);
  ob.add_ECCENTRICITY(0.00067);
  ob.add_INCLINATION(51.6416);
  ob.add_RA_OF_ASC_NODE(247.4627);
  ob.add_ARG_OF_PERICENTER(130.5360);
  ob.add_MEAN_ANOMALY(229.58);
  ob.add_NORAD_CAT_ID(25544);
  ob.add_BSTAR(0.00012);
  ob.add_MEAN_MOTION_DOT(0.000167);
  FinishSizePrefixedOMMBuffer(fbb, ob.Finish());
  return std::vector<uint8_t>(fbb.GetBufferPointer(), fbb.GetBufferPointer() + fbb.GetSize());
}

// Build a canonical $SNR FlatBuffer with a nadir CONIC sensor (outer half-angle configurable)
std::vector<uint8_t> build_conic_snr(double outer_half_deg) {
  using namespace sdn::sds;
  flatbuffers::FlatBufferBuilder fbb(512);
  SCVSensorShapeContractBuilder sb(fbb);
  sb.add_SHAPE_KIND(scvSensorShapeKind::CONIC);
  sb.add_OUTER_HALF_ANGLE_DEG(outer_half_deg);
  sb.add_INNER_HALF_ANGLE_DEG(0.0);
  sb.add_MAX_RANGE_M(2500000.0);
  auto fov_off = sb.Finish();

  auto sid_off = fbb.CreateString("iss-eo-imager");
  auto name_off = fbb.CreateString("ISS Nadir EO Swath");
  SNRBuilder nb(fbb);
  nb.add_SENSOR_ID(sid_off);
  nb.add_NAME(name_off);
  nb.add_NORAD_CAT_ID(25544);
  nb.add_TYPE(SensorType::MULTISPECTRAL_IMAGER);
  nb.add_FIELD_OF_VIEW(fov_off);
  FinishSizePrefixedSNRBuffer(fbb, nb.Finish());
  return std::vector<uint8_t>(fbb.GetBufferPointer(), fbb.GetBufferPointer() + fbb.GetSize());
}

}  // namespace

int main(int argc, char **argv) {
  std::string out_dir;
  if (argc >= 3 && std::string(argv[1]) == "--export-dir") {
    out_dir = argv[2];
  }

  // -------------------------------------------------------------------------
  // 1. Cryptographic KATs: RFC 8032 Ed25519 Test Vector 1, RFC 7748 X25519, AES-256-GCM
  // -------------------------------------------------------------------------
  {
    // RFC 8032 §7.1 TEST 1 (empty message)
    std::vector<uint8_t> seed, expected_pub, expected_sig;
    require(sdn::core::from_hex("9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60", seed), "seed hex");
    require(sdn::core::from_hex("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a", expected_pub), "pub hex");
    require(
        sdn::core::from_hex(
            "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e06522490155"
            "5fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b",
            expected_sig),
        "sig hex");

    uint8_t pub[32], sig[64];
    require(sdn_ed25519_public_key(seed.data(), pub) == SDN_OK, "ed25519 pubkey");
    require(std::memcmp(pub, expected_pub.data(), 32) == 0, "RFC 8032 Test 1 pubkey mismatch");
    require(sdn_ed25519_sign(seed.data(), nullptr, 0, sig) == SDN_OK, "ed25519 sign");
    require(std::memcmp(sig, expected_sig.data(), 64) == 0, "RFC 8032 Test 1 sig mismatch");
    require(sdn_ed25519_verify(pub, nullptr, 0, sig), "RFC 8032 Test 1 verify failed");
    sig[0] ^= 0x01;
    require(!sdn_ed25519_verify(pub, nullptr, 0, sig), "RFC 8032 tampered sig must fail");

    // RFC 7748 §6.1 X25519 test vector
    std::vector<uint8_t> a_priv, b_priv, expected_ss;
    require(sdn::core::from_hex("77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a", a_priv), "a_priv");
    require(sdn::core::from_hex("5dab087e624a8a4b79e17f8b83800ee66f3bb1292618b6fd1c2f8b27ff88e0eb", b_priv), "b_priv");
    require(sdn::core::from_hex("4a5d9d5ba4ce2de1728e3bf480350f25e07e21c947d19e3376f09b3c1e161742", expected_ss), "ss");
    uint8_t a_pub[32], b_pub[32], ss_ab[32], ss_ba[32];
    require(sdn_x25519_public_key(a_priv.data(), a_pub) == SDN_OK, "x25519 a_pub");
    require(sdn_x25519_public_key(b_priv.data(), b_pub) == SDN_OK, "x25519 b_pub");
    require(sdn_x25519_shared_secret(a_priv.data(), b_pub, ss_ab) == SDN_OK, "x25519 ss_ab");
    require(sdn_x25519_shared_secret(b_priv.data(), a_pub, ss_ba) == SDN_OK, "x25519 ss_ba");
    require(std::memcmp(ss_ab, expected_ss.data(), 32) == 0, "RFC 7748 shared secret mismatch");
    require(std::memcmp(ss_ab, ss_ba, 32) == 0, "X25519 DH symmetry mismatch");
  }
  std::cout << "[PASS] 1. RFC 8032 Ed25519 + RFC 7748 X25519 KATs verified\n";

  // -------------------------------------------------------------------------
  // 2. $DVA Hardware Enclave Tier 5 vs Software Tier 4 Cap vs Instant Revocation
  // -------------------------------------------------------------------------
  uint8_t root_seed[32], dev_seed[32], root_pub[32], dev_pub[32];
  for (int i = 0; i < 32; ++i) {
    root_seed[i] = static_cast<uint8_t>(0x10 + i);
    dev_seed[i] = static_cast<uint8_t>(0x50 + i);
  }
  sdn_ed25519_public_key(root_seed, root_pub);
  sdn_ed25519_public_key(dev_seed, dev_pub);
  const std::string root_pub_hex = sdn::core::to_hex_lower(root_pub, 32);

  uint8_t enc_pub[32];
  sdn_x25519_public_key(dev_seed, enc_pub);
  uint8_t hw_p256[65];
  hw_p256[0] = 0x04;
  for (int i = 1; i < 65; ++i) hw_p256[i] = static_cast<uint8_t>(0xA0 + (i & 0x3F));
  uint8_t att_blob[48];
  for (int i = 0; i < 48; ++i) att_blob[i] = static_cast<uint8_t>(0xC0 + i);
  uint8_t att_nonce[32];
  for (int i = 0; i < 32; ++i) att_nonce[i] = static_cast<uint8_t>(0x30 + i);
  const uint8_t scopes[] = {
      SDN_DVA_SCOPE_CHAT_AND_PRESENCE,
      SDN_DVA_SCOPE_LIVE_COT_POSITION,
      SDN_DVA_SCOPE_CONSOLE_LOGIN_APPROVE,
  };
  const uint64_t now_ms = 1797772800000ULL;  // 2026-12-20T12:00:00Z

  sdn_dva_build_params_t hw_params{};
  hw_params.delegation_id = "dva-ios-se-001";
  hw_params.root_pubkey_hex = root_pub_hex.c_str();
  hw_params.root_epm_cid = "bafkreirootepmcid0001";
  hw_params.device_id = "iphone-17-pro-field-01";
  hw_params.device_label = "iPhone 17 Pro - Secure Enclave";
  hw_params.platform = SDN_DVA_PLATFORM_APPLE_SECURE_ENCLAVE;
  hw_params.attestation_format = SDN_DVA_ATTEST_APPLE_APP_ATTEST_CBOR;
  hw_params.signing_algorithm = "ed25519";
  hw_params.encryption_algorithm = "x25519-ml-kem-768";
  hw_params.root_signature_algorithm = "ed25519";
  hw_params.max_trust_tier = 5;
  hw_params.not_before_ms = now_ms - 60000ULL;
  hw_params.not_after_ms = now_ms + 86400000ULL * 90;
  hw_params.revision_seq = 1;
  hw_params.delegated_signing_pubkey = dev_pub;
  hw_params.delegated_signing_pubkey_len = 32;
  hw_params.delegated_encryption_pubkey = enc_pub;
  hw_params.delegated_encryption_pubkey_len = 32;
  hw_params.hardware_p256_pubkey = hw_p256;
  hw_params.hardware_p256_pubkey_len = sizeof(hw_p256);
  hw_params.attestation_blob = att_blob;
  hw_params.attestation_blob_len = sizeof(att_blob);
  hw_params.attestation_nonce = att_nonce;
  hw_params.attestation_nonce_len = sizeof(att_nonce);
  hw_params.allowed_scopes = scopes;
  hw_params.allowed_scopes_len = sizeof(scopes);
  hw_params.root_ed25519_seed = root_seed;
  hw_params.device_ed25519_seed = dev_seed;

  sdn_buffer_t dva_hw{};
  require(sdn_dva_build_signed(&hw_params, &dva_hw) == SDN_OK, "build hardware DVA");
  sdn_dva_eval_t ev_hw{};
  sdn_status_t st_hw = sdn_dva_verify_and_evaluate(dva_hw.data, dva_hw.len, now_ms, true, &ev_hw);
  if (st_hw != SDN_OK) {
    std::cerr << "verify hardware DVA returned: " << st_hw << " (" << sdn_status_string(st_hw) << ")\n";
  }
  require(st_hw == SDN_OK, "verify hardware DVA");
  // Phase 0 (#3370 / T-07): unverified raw attestation blob MUST fail closed to Tier 4.
  require(!ev_hw.hardware_attested && ev_hw.effective_max_trust_tier == 4 && ev_hw.signatures_verified,
          "unverified raw DVA blob must fail closed to Tier 4");
  write_file(out_dir, "dva_hw_tier5.bin", dva_hw.data, dva_hw.len);

  // Android StrongBox with unverified blob also fails closed to Tier 4 until verified.
  sdn_dva_build_params_t sb_params = hw_params;
  sb_params.delegation_id = "dva-android-strongbox-002";
  sb_params.device_id = "pixel-10-pro-strongbox";
  sb_params.device_label = "Pixel 10 Pro - StrongBox";
  sb_params.platform = SDN_DVA_PLATFORM_ANDROID_STRONGBOX;
  sb_params.attestation_format = SDN_DVA_ATTEST_ANDROID_KEY_ATTEST_X509;
  sdn_buffer_t dva_sb{};
  require(sdn_dva_build_signed(&sb_params, &dva_sb) == SDN_OK, "build StrongBox DVA");
  sdn_dva_eval_t ev_sb{};
  require(sdn_dva_verify_and_evaluate(dva_sb.data, dva_sb.len, now_ms, true, &ev_sb) == SDN_OK, "verify StrongBox DVA");
  require(!ev_sb.hardware_attested && ev_sb.effective_max_trust_tier == 4, "unverified StrongBox blob capped at Tier 4");
  write_file(out_dir, "dva_strongbox_tier5.bin", dva_sb.data, dva_sb.len);

  // Phase 0/E (#3370 / #3361 / T-08): forged length-only AND all-zero 3,309B ML-DSA-65 signatures MUST NEVER return SDN_OK.
  {
    std::vector<uint8_t> fake_pq_pub(1952, 0x42);
    std::vector<uint8_t> fake_pq_sig(3309, 0xAA);
    std::vector<uint8_t> zero_pq_sig(3309, 0x00);
    const std::string fake_pq_hex = sdn::core::to_hex_lower(fake_pq_pub.data(), fake_pq_pub.size());
    sdn_dva_build_params_t pq_forged = hw_params;
    pq_forged.delegation_id = "dva-forged-mldsa";
    pq_forged.root_pubkey_hex = fake_pq_hex.c_str();
    pq_forged.signing_algorithm = "ml-dsa-65";
    pq_forged.root_signature_algorithm = "ml-dsa-65";
    pq_forged.delegated_signing_pubkey = fake_pq_pub.data();
    pq_forged.delegated_signing_pubkey_len = fake_pq_pub.size();
    pq_forged.root_ed25519_seed = nullptr;
    pq_forged.device_ed25519_seed = nullptr;
    pq_forged.precomputed_root_sig = fake_pq_sig.data();
    pq_forged.precomputed_root_sig_len = fake_pq_sig.size();
    pq_forged.precomputed_device_sig = fake_pq_sig.data();
    pq_forged.precomputed_device_sig_len = fake_pq_sig.size();
    sdn_buffer_t dva_pq_forged{};
    require(sdn_dva_build_signed(&pq_forged, &dva_pq_forged) == SDN_OK, "build forged ML-DSA DVA");
    sdn_dva_eval_t ev_pq{};
    sdn_status_t st_pq = sdn_dva_verify_and_evaluate(dva_pq_forged.data, dva_pq_forged.len, now_ms, true, &ev_pq);
    require(st_pq == SDN_ERR_UNSUPPORTED_ALG, "forged ML-DSA-65 without verifier must fail closed");
    sdn_buffer_free(&dva_pq_forged);

    // T-08: 3,309 zero-byte ML-DSA-65 signature MUST be rejected immediately as SDN_ERR_BAD_ROOT_SIGNATURE
    pq_forged.delegation_id = "dva-zero-mldsa";
    pq_forged.precomputed_root_sig = zero_pq_sig.data();
    pq_forged.precomputed_root_sig_len = zero_pq_sig.size();
    pq_forged.precomputed_device_sig = zero_pq_sig.data();
    pq_forged.precomputed_device_sig_len = zero_pq_sig.size();
    sdn_buffer_t dva_pq_zero{};
    require(sdn_dva_build_signed(&pq_forged, &dva_pq_zero) == SDN_OK, "build zero-sig ML-DSA DVA");
    sdn_status_t st_zero = sdn_dva_verify_and_evaluate(dva_pq_zero.data, dva_pq_zero.len, now_ms, true, &ev_pq);
    require(st_zero == SDN_ERR_BAD_ROOT_SIGNATURE, "T-08: 3,309 zero-byte ML-DSA-65 sig must fail closed");
    sdn_buffer_free(&dva_pq_zero);
  }

  // Software-backed device requesting Tier 5 -> strictly capped at Tier 4
  sdn_dva_build_params_t sw_params = hw_params;
  sw_params.delegation_id = "dva-software-003";
  sw_params.device_id = "software-emulator-03";
  sw_params.platform = SDN_DVA_PLATFORM_SOFTWARE;
  sw_params.attestation_format = SDN_DVA_ATTEST_NONE;
  sw_params.attestation_blob = nullptr;
  sw_params.attestation_blob_len = 0;
  sw_params.hardware_p256_pubkey = nullptr;
  sw_params.hardware_p256_pubkey_len = 0;
  sw_params.max_trust_tier = 5;
  sdn_buffer_t dva_sw{};
  require(sdn_dva_build_signed(&sw_params, &dva_sw) == SDN_OK, "build software DVA");
  sdn_dva_eval_t ev_sw{};
  require(sdn_dva_verify_and_evaluate(dva_sw.data, dva_sw.len, now_ms, true, &ev_sw) == SDN_OK, "verify software DVA");
  require(!ev_sw.hardware_attested && ev_sw.effective_max_trust_tier == 4, "software DVA capped at Tier 4");
  write_file(out_dir, "dva_sw_tier4.bin", dva_sw.data, dva_sw.len);

  // Instant monotonic revocation of device without rotating root key + equal-seq un-revoke block
  sdn_buffer_t dva_rev{};
  require(sdn_dva_revoke(dva_hw.data, dva_hw.len, now_ms + 5000ULL, "DEVICE_LOST", root_seed, &dva_rev) == SDN_OK, "revoke DVA");
  sdn_dva_build_params_t eq_unrevoke_params = hw_params;
  eq_unrevoke_params.revision_seq = 2;
  eq_unrevoke_params.revoked = false;
  sdn_buffer_t dva_eq_unrevoke{};
  require(sdn_dva_build_signed(&eq_unrevoke_params, &dva_eq_unrevoke) == SDN_OK, "build equal-seq non-revoked DVA");

  sdn_dva_registry_t *reg = sdn_dva_registry_create();
  sdn_dva_eval_t ev_reg{};
  require(sdn_dva_registry_apply(reg, dva_hw.data, dva_hw.len, now_ms, true, &ev_reg) == SDN_OK, "apply rev 1");
  require(ev_reg.effective_max_trust_tier == 4, "registry rev 1 fail-closed Tier 4");
  require(sdn_dva_registry_apply(reg, dva_rev.data, dva_rev.len, now_ms + 5000ULL, true, &ev_reg) == SDN_OK, "apply rev 2");
  require(ev_reg.revoked && ev_reg.revision_seq == 2 && ev_reg.effective_max_trust_tier == -1, "revoked Tier -1");
  // Replay of stale rev 1 AND equal-seq non-revoked rev 2 MUST both be rejected (anti-rollback)
  require(sdn_dva_registry_apply(reg, dva_hw.data, dva_hw.len, now_ms + 6000ULL, true, &ev_reg) == SDN_ERR_STALE_REVISION, "stale rev rejected");
  require(sdn_dva_registry_apply(reg, dva_eq_unrevoke.data, dva_eq_unrevoke.len, now_ms + 6000ULL, true, &ev_reg) == SDN_ERR_STALE_REVISION, "equal-seq un-revoke rejected");
  sdn_buffer_free(&dva_eq_unrevoke);
  sdn_dva_registry_destroy(reg);
  write_file(out_dir, "dva_revoked.bin", dva_rev.data, dva_rev.len);

  // QR + X-Wing + SAS pairing payload round-trip
  sdn_pairing_payload_t pair_in{};
  sdn::core::copy_cstr(pair_in.root_epm_cid, sizeof(pair_in.root_epm_cid), "bafkreirootepmcid0001");
  sdn::core::copy_cstr(pair_in.root_pubkey_hex, sizeof(pair_in.root_pubkey_hex), root_pub_hex);
  sdn::core::copy_cstr(pair_in.relay_multiaddr, sizeof(pair_in.relay_multiaddr), "/dns4/sdn.spaceaware.io/tcp/443/wss");
  std::memcpy(pair_in.ephemeral_x25519_pub, enc_pub, 32);
  std::memcpy(pair_in.mlkem768_pub_sha256, root_pub, 32);
  std::memcpy(pair_in.challenge_nonce, att_nonce, 32);
  pair_in.expires_at_ms = now_ms + 300000ULL;
  sdn_buffer_t pair_uri{};
  sdn_sas_t sas_a{}, sas_b{};
  require(sdn_pairing_encode_uri(&pair_in, &pair_uri, &sas_a) == SDN_OK, "encode pairing URI");
  sdn_pairing_payload_t pair_out{};
  require(sdn_pairing_decode_uri(reinterpret_cast<const char *>(pair_uri.data), &pair_out, &sas_b) == SDN_OK, "decode pairing URI");
  require(std::strcmp(sas_a.numeric_6, sas_b.numeric_6) == 0, "SAS numeric mismatch");
  require(std::strcmp(sas_a.emoji_4, sas_b.emoji_4) == 0, "SAS emoji mismatch");
  require(std::strcmp(pair_out.root_epm_cid, pair_in.root_epm_cid) == 0, "pairing CID mismatch");
  std::cout << "[PASS] 2. $DVA Tier 5/4/Revoked + anti-rollback + QR/X-Wing/SAS (" << sas_a.numeric_6 << " " << sas_a.phonetic_4 << ")\n";

  // -------------------------------------------------------------------------
  // 3. 6-Surface Identity Sharing ($EPM, $VCF vCard 3.0, Wallet, NFC NDEF, $ABA, Console Login)
  // -------------------------------------------------------------------------
  const std::string enc_pub_hex = sdn::core::to_hex_lower(enc_pub, 32);
  sdn_epm_input_t epm_in{};
  epm_in.dn = "Cmdr. Vega";
  epm_in.legal_name = "Orbital Watch Detachment";
  epm_in.family_name = "Vega";
  epm_in.given_name = "Elena";
  epm_in.email = "vega@ops.example";
  epm_in.telephone = "+1-555-0199";
  epm_in.job_title = "Flight Dynamics Lead";
  epm_in.signing_pubkey_hex = root_pub_hex.c_str();
  epm_in.signing_algorithm = "ed25519";
  epm_in.encryption_pubkey_hex = enc_pub_hex.c_str();
  epm_in.encryption_algorithm = "x25519-ml-kem-768";
  epm_in.signature_timestamp_sec = 1797772800LL;
  epm_in.ed25519_seed = root_seed;

  sdn_buffer_t epm_buf{};
  char epm_cid[128] = {};
  require(sdn_epm_build_signed(&epm_in, &epm_buf, epm_cid, sizeof(epm_cid)) == SDN_OK, "build signed EPM");
  require(epm_cid[0] == 'b' && std::strlen(epm_cid) > 50, "CIDv1 format");
  write_file(out_dir, "epm_signed.bin", epm_buf.data, epm_buf.len);

  sdn_buffer_t vcf_buf{}, vcard_text{};
  require(
      sdn_epm_to_vcf(epm_buf.data, epm_buf.len, SDN_VCF_FORM_FULL, 2048, "https://spaceaware.io/id", &vcf_buf, &vcard_text) == SDN_OK,
      "EPM to VCF");
  sdn_vcf_parsed_t parsed_vcf{};
  require(sdn_vcf_parse_vcard(reinterpret_cast<const char *>(vcard_text.data), vcard_text.len, &parsed_vcf) == SDN_OK, "parse vCard");
  require(parsed_vcf.carries_verification_chain, "vCard verification chain");
  require(std::string(parsed_vcf.sign_pubkey_hex) == root_pub_hex, "vCard sign key roundtrip");
  require(std::string(parsed_vcf.encrypt_pubkey_hex) == enc_pub_hex, "vCard encrypt key roundtrip");
  require(std::string(parsed_vcf.epm_cid) == epm_cid, "vCard epmcid roundtrip");
  write_file(out_dir, "vcf_full.bin", vcf_buf.data, vcf_buf.len);
  write_file(out_dir, "contact_card.vcf", vcard_text.data, vcard_text.len);

  // Wallet pass payload (zero private keys)
  sdn_wallet_pass_t pass{};
  require(sdn_identity_wallet_pass(epm_buf.data, epm_buf.len, 5, &pass) == SDN_OK, "wallet pass");
  require(std::string(pass.epm_cid) == epm_cid && pass.trust_tier == 5, "wallet pass fields");

  // NFC NDEF round-trip
  sdn_nfc_handshake_t nfc_in{};
  sdn::core::copy_cstr(nfc_in.epm_cid, sizeof(nfc_in.epm_cid), epm_cid);
  for (int i = 0; i < 16; ++i) {
    nfc_in.epm_fingerprint[i] = static_cast<uint8_t>(0x11 + i);
    nfc_in.invite_nonce[i] = static_cast<uint8_t>(0x22 + i);
    nfc_in.mlkem_commitment[i] = static_cast<uint8_t>(0x33 + i);
  }
  std::memcpy(nfc_in.ephemeral_x25519_pub, enc_pub, 32);
  sdn_buffer_t ndef_buf{};
  require(sdn_nfc_ndef_encode(&nfc_in, &ndef_buf) == SDN_OK, "NFC NDEF encode");
  sdn_nfc_handshake_t nfc_out{};
  require(sdn_nfc_ndef_decode(ndef_buf.data, ndef_buf.len, &nfc_out) == SDN_OK, "NFC NDEF decode");
  require(std::strcmp(nfc_out.epm_cid, nfc_in.epm_cid) == 0, "NFC CID roundtrip");
  require(std::memcmp(nfc_out.ephemeral_x25519_pub, nfc_in.ephemeral_x25519_pub, 32) == 0, "NFC x25519 roundtrip");

  // $ABA Address Book Attestation
  sdn_buffer_t aba_buf{};
  require(
      sdn_aba_build_signed("entry-vega-01", "12D3KooWFieldPhone01", epm_buf.data, epm_buf.len, false, now_ms, now_ms, false, "Verified via NFC tap", dev_seed, &aba_buf) == SDN_OK,
      "ABA build");
  bool aba_digest_ok = false, aba_sig_ok = false;
  require(sdn_aba_verify(aba_buf.data, aba_buf.len, &aba_digest_ok, &aba_sig_ok) == SDN_OK, "ABA verify");
  require(aba_digest_ok && aba_sig_ok, "ABA digest and sig");
  write_file(out_dir, "aba_signed.bin", aba_buf.data, aba_buf.len);

  // One-tap signed console login challenge response
  sdn_console_login_response_t login_resp{};
  char dva_cid[128] = {};
  sdn_cidv1_raw_sha256(dva_hw.data, dva_hw.len, dva_cid, sizeof(dva_cid));
  require(
      sdn_console_login_sign("https://spaceaware.io", att_nonce, hw_params.device_id, dva_cid, now_ms, dev_seed, &login_resp) == SDN_OK,
      "console login sign");
  require(sdn_console_login_verify(&login_resp, "https://spaceaware.io", att_nonce, now_ms + 5000ULL, 60000ULL), "console login verify");
  require(!sdn_console_login_verify(&login_resp, "https://evil.example", att_nonce, now_ms + 5000ULL, 60000ULL), "console login wrong origin refused");
  std::cout << "[PASS] 3. 6-surface identity ($EPM/$VCF/Wallet/NFC NDEF/$ABA/Console Login) round-tripped\n";

  // -------------------------------------------------------------------------
  // 4. 100% Offline On-Device Overflight & Swath-Aware Predictor ($OMM + $SNR)
  // -------------------------------------------------------------------------
  const auto iss_omm = build_iss_omm();
  const auto wide_snr = build_conic_snr(55.0);    // wide nadir cone -> swath HIT
  const auto narrow_snr = build_conic_snr(0.05);  // pinhole 0.05 deg cone -> swath MISS
  write_file(out_dir, "iss_omm.bin", iss_omm.data(), iss_omm.size());

  sdn_observer_t obs{};
  obs.lat_deg = 38.8977;   // Washington, DC (well inside 51.64 deg ISS inclination)
  obs.lon_deg = -77.0365;
  obs.alt_m = 25.0;
  obs.min_elevation_deg = 10.0;

  sdn_overflight_pass_t passes_wide[16] = {};
  size_t count_wide = 0;
  require(
      sdn_overflight_predict(iss_omm.data(), iss_omm.size(), wide_snr.data(), wide_snr.size(), 0.0, &obs, static_cast<int64_t>(now_ms), 86400.0, passes_wide, 16, &count_wide) == SDN_OK,
      "overflight predict wide");
  require(count_wide >= 1, "expected at least one ISS pass in 24h over 38.9N");
  bool saw_swath_hit = false;
  for (size_t i = 0; i < count_wide; ++i) {
    require(passes_wide[i].aos_unix_ms < passes_wide[i].tca_unix_ms, "AOS < TCA");
    require(passes_wide[i].tca_unix_ms < passes_wide[i].los_unix_ms, "TCA < LOS");
    require(passes_wide[i].max_elevation_deg >= 10.0, "max elevation >= mask");
    require(passes_wide[i].min_slant_range_km > 350.0 && passes_wide[i].min_slant_range_km < 2500.0, "plausible LEO slant range");
    if (passes_wide[i].swath_hit) saw_swath_hit = true;
  }
  require(saw_swath_hit, "expected wide 55-deg sensor swath hit on ISS pass");

  sdn_overflight_pass_t passes_narrow[16] = {};
  size_t count_narrow = 0;
  require(
      sdn_overflight_predict(iss_omm.data(), iss_omm.size(), narrow_snr.data(), narrow_snr.size(), 0.0, &obs, static_cast<int64_t>(now_ms), 86400.0, passes_narrow, 16, &count_narrow) == SDN_OK,
      "overflight predict narrow");
  require(count_narrow == count_wide, "geometric horizon passes equal regardless of sensor swath");
  bool any_narrow_hit = false;
  for (size_t i = 0; i < count_narrow; ++i) {
    if (passes_narrow[i].swath_hit) any_narrow_hit = true;
  }
  require(!any_narrow_hit, "pinhole 0.05-deg sensor swath should report miss");
  std::cout << "[PASS] 4. Offline ISS overflight & swath predictor (" << count_wide
            << " passes in 24h, pass[0] maxEl=" << passes_wide[0].max_elevation_deg
            << " deg, range=" << passes_wide[0].min_slant_range_km << " km, swathHit=true/false verified)\n";

  // -------------------------------------------------------------------------
  // 5. OPSEC-Gated Live GNSS $COT & $TRK Emitter
  // -------------------------------------------------------------------------
  sdn_gnss_sample_t gnss{};
  gnss.uid = "mobile-op-vega-01";
  gnss.cot_type = "a-f-G-U-C";
  gnss.callsign = "VEGA-1";
  gnss.room_id = "ops-field-alpha";
  gnss.author_pubkey_hex = root_pub_hex.c_str();
  gnss.device_attestation_cid = dva_cid;
  gnss.lat_deg = 38.897712;
  gnss.lon_deg = -77.036529;
  gnss.hae_m = 42.5;
  gnss.ce_m = 4.0;
  gnss.le_m = 6.0;
  gnss.speed_mps = 1.4;
  gnss.course_deg = 125.0;
  gnss.timestamp_ms = static_cast<int64_t>(now_ms);
  gnss.ephemeral_ttl_ms = 30000;

  // 5a. Default LOCAL_ONLY MUST refuse external emission
  gnss.opsec_mode = SDN_OPSEC_LOCAL_ONLY;
  sdn_buffer_t cot_blocked{};
  require(sdn_opsec_emit_cot(&gnss, &cot_blocked) == SDN_ERR_OPSEC_LOCAL_ONLY, "LOCAL_ONLY must refuse $COT");
  require(sdn_opsec_emit_trk(&gnss, &cot_blocked) == SDN_ERR_OPSEC_LOCAL_ONLY, "LOCAL_ONLY must refuse $TRK");

  // 5b. EXACT outside private E2EE compartment MUST fail closed
  gnss.opsec_mode = SDN_OPSEC_EXACT_E2EE_COMPARTMENT;
  gnss.private_room_e2ee = false;
  require(sdn_opsec_emit_cot(&gnss, &cot_blocked) == SDN_ERR_OPSEC_E2EE_REQUIRED, "EXACT outside private E2EE must fail closed");

  // 5c. H3_COARSENED snaps coordinates + sets ce_m uncertainty radius
  gnss.opsec_mode = SDN_OPSEC_H3_COARSENED;
  gnss.h3_resolution = 5;
  sdn_buffer_t cot_h3{};
  require(sdn_opsec_emit_cot(&gnss, &cot_h3) == SDN_OK, "emit H3_COARSENED $COT");
  sdn_cot_decoded_t dec_h3{};
  require(sdn_opsec_decrypt_cot(cot_h3.data, cot_h3.len, nullptr, 0, &dec_h3) == SDN_OK, "decode H3 $COT");
  require(std::abs(dec_h3.lat_deg - gnss.lat_deg) > 1e-4, "H3 must coarsen lat");
  require(dec_h3.ce_m > 1000.0, "H3 must raise ce_m uncertainty radius");
  write_file(out_dir, "cot_h3_coarsened.bin", cot_h3.data, cot_h3.len);

  // 5d. SYNTHETIC_OFFSET shifts coordinates deterministically into training theater
  gnss.opsec_mode = SDN_OPSEC_SYNTHETIC_OFFSET;
  gnss.synthetic_offset_lat_deg = -4.5;
  gnss.synthetic_offset_lon_deg = 12.25;
  sdn_buffer_t cot_syn{};
  require(sdn_opsec_emit_cot(&gnss, &cot_syn) == SDN_OK, "emit SYNTHETIC_OFFSET $COT");
  sdn_cot_decoded_t dec_syn{};
  require(sdn_opsec_decrypt_cot(cot_syn.data, cot_syn.len, nullptr, 0, &dec_syn) == SDN_OK, "decode synthetic $COT");
  require(std::abs(dec_syn.lat_deg - (gnss.lat_deg - 4.5)) < 1e-6, "synthetic lat offset");
  require(std::abs(dec_syn.lon_deg - (gnss.lon_deg + 12.25)) < 1e-6, "synthetic lon offset");
  write_file(out_dir, "cot_synthetic_offset.bin", cot_syn.data, cot_syn.len);

  // 5e. EXACT inside PRIVATE_E2EE compartment (plaintext for sdn-js parity AND field-encrypted $ENC+$COT)
  gnss.opsec_mode = SDN_OPSEC_EXACT_E2EE_COMPARTMENT;
  gnss.private_room_e2ee = true;
  gnss.synthetic_offset_lat_deg = 0.0;
  gnss.synthetic_offset_lon_deg = 0.0;
  sdn_buffer_t cot_exact{};
  require(sdn_opsec_emit_cot(&gnss, &cot_exact) == SDN_OK, "emit EXACT $COT in private E2EE");
  write_file(out_dir, "cot_exact_e2ee.bin", cot_exact.data, cot_exact.len);

  uint8_t room_key[32], nonce12[12];
  for (int i = 0; i < 32; ++i) room_key[i] = static_cast<uint8_t>(0x77 ^ i);
  for (int i = 0; i < 12; ++i) nonce12[i] = static_cast<uint8_t>(0x99 ^ i);
  gnss.e2ee_content_key = room_key;
  gnss.e2ee_content_key_len = 32;
  gnss.e2ee_nonce_12 = nonce12;
  gnss.key_epoch = 3;
  sdn_buffer_t cot_sealed{};
  require(sdn_opsec_emit_cot(&gnss, &cot_sealed) == SDN_OK, "emit sealed E2EE $COT");
  sdn_cot_decoded_t dec_sealed{};
  require(sdn_opsec_decrypt_cot(cot_sealed.data, cot_sealed.len, room_key, 32, &dec_sealed) == SDN_OK, "decrypt sealed $COT");
  require(dec_sealed.was_encrypted && std::abs(dec_sealed.lat_deg - gnss.lat_deg) < 1e-9, "sealed $COT exact decrypt");
  uint8_t wrong_key[32];
  std::memcpy(wrong_key, room_key, 32);
  wrong_key[0] ^= 0xFF;
  require(sdn_opsec_decrypt_cot(cot_sealed.data, cot_sealed.len, wrong_key, 32, &dec_sealed) == SDN_ERR_CRYPTO_AUTH_FAILED, "wrong key rejected");

  sdn_buffer_t trk_buf{};
  require(sdn_opsec_emit_trk(&gnss, &trk_buf) == SDN_OK, "emit $TRK");
  write_file(out_dir, "trk_exact.bin", trk_buf.data, trk_buf.len);

  // Anti-spoofing kinematic check (Mach-10 teleport rejected)
  double implied_mps = 0.0;
  require(sdn_opsec_check_kinematics(38.8977, -77.0365, 1000, 38.8978, -77.0365, 11000, 350.0, &implied_mps) == SDN_OK, "normal walk ok");
  require(sdn_opsec_check_kinematics(38.8977, -77.0365, 1000, 48.8977, -77.0365, 2000, 350.0, &implied_mps) == SDN_ERR_KINEMATIC_SPOOF, "teleport spoof flagged");
  std::cout << "[PASS] 5. OPSEC-gated GNSS $COT/$TRK (LOCAL_ONLY/H3/SYNTHETIC/EXACT+E2EE + anti-spoof)\n";

  // -------------------------------------------------------------------------
  // 6. Zero-Knowledge Push Encryptor & Decryptor ($ENC + $CHT / $ORD)
  // -------------------------------------------------------------------------
  const char *secret_chat = "ISS nadir swath overhead in 4 minutes — hold RF silence.";
  sdn_buffer_t push_cht{};
  require(
      sdn_push_encrypt_cht("msg-01", "ops-field-alpha", root_pub_hex.c_str(), secret_chat, 3, 42, now_ms, room_key, nonce12, &push_cht) == SDN_OK,
      "encrypt push $CHT");
  // Verify relay NEVER sees plaintext substring in wire bytes
  const std::string wire_cht(reinterpret_cast<const char *>(push_cht.data), push_cht.len);
  require(wire_cht.find("RF silence") == std::string::npos, "zero-knowledge push leaked plaintext");
  sdn_push_preview_t prev_cht{};
  require(sdn_push_decrypt(push_cht.data, push_cht.len, room_key, &prev_cht) == SDN_OK, "decrypt push $CHT");
  require(prev_cht.kind == SDN_PUSH_KIND_CHT && std::string(prev_cht.body) == secret_chat, "push $CHT body mismatch");
  require(sdn_push_decrypt(push_cht.data, push_cht.len, wrong_key, &prev_cht) == SDN_ERR_CRYPTO_AUTH_FAILED, "push $CHT wrong key rejected");
  write_file(out_dir, "push_cht_encrypted.bin", push_cht.data, push_cht.len);

  const char *secret_ord = "Execute delta-V burn 2.4 m/s prograde at TCA+120s";
  sdn_buffer_t push_ord{};
  require(
      sdn_push_encrypt_ord("ord-07", "sess-alpha", "ops-field-alpha", root_pub_hex.c_str(), "NORAD:25544", secret_ord, 2, 3, 43, now_ms, room_key, nonce12, &push_ord) == SDN_OK,
      "encrypt push $ORD");
  const std::string wire_ord(reinterpret_cast<const char *>(push_ord.data), push_ord.len);
  require(wire_ord.find("delta-V") == std::string::npos, "zero-knowledge push $ORD leaked plaintext");
  sdn_push_preview_t prev_ord{};
  require(sdn_push_decrypt(push_ord.data, push_ord.len, room_key, &prev_ord) == SDN_OK, "decrypt push $ORD");
  require(prev_ord.kind == SDN_PUSH_KIND_ORD && prev_ord.urgent && std::string(prev_ord.body).find("NORAD:25544") != std::string::npos, "push $ORD preview mismatch");
  write_file(out_dir, "push_ord_encrypted.bin", push_ord.data, push_ord.len);
  std::cout << "[PASS] 6. Zero-knowledge $ENC+$CHT/$ORD push decryptor verified (zero plaintext on relay)\n";

  // -------------------------------------------------------------------------
  // 7. 30-Day TTL Local Peer $EPM CID Cache (binary TLV persistence, pin exempt, anti-rollback)
  // -------------------------------------------------------------------------
  {
    const std::string cache_path = out_dir.empty() ? "" : (out_dir + "/epm_cache_snapshot.bin");
    if (!cache_path.empty()) std::remove(cache_path.c_str());

    sdn_epm_cache_t *cache = sdn_epm_cache_open(cache_path.empty() ? nullptr : cache_path.c_str(), 0);
    require(cache != nullptr, "open peer $EPM cache");

    sdn_epm_cache_entry_t e_unpinned{}, e_pinned{};
    require(
        sdn_epm_cache_put(cache, "16Uiu2HAmUnpinnedPeer", epm_buf.data, epm_buf.len, 5, now_ms, false, &e_unpinned) == SDN_OK,
        "cache put unpinned $EPM");
    require(
        sdn_epm_cache_put(cache, "16Uiu2HAmPinnedPeer", epm_buf.data, epm_buf.len, 2, now_ms, true, &e_pinned) == SDN_OK,
        "cache put pinned $EPM");
    require(std::string(e_unpinned.epm_cid) == epm_cid, "cached unpinned CIDv1 match");
    require(e_pinned.pinned && !e_unpinned.pinned, "pin flags preserved");
    require(sdn_epm_cache_count(cache) == 2, "cache count == 2");

    // Anti-rollback: lower revision_seq MUST fail with SDN_ERR_STALE_REVISION
    require(
        sdn_epm_cache_put(cache, "16Uiu2HAmUnpinnedPeer", epm_buf.data, epm_buf.len, 4, now_ms + 1000ULL, false, nullptr) == SDN_ERR_STALE_REVISION,
        "peer $EPM cache anti-rollback");

    // Reopen from disk binary TLV (when --export-dir provided) to verify persistence
    if (!cache_path.empty()) {
      sdn_epm_cache_close(cache);
      cache = sdn_epm_cache_open(cache_path.c_str(), 0);
      require(cache != nullptr && sdn_epm_cache_count(cache) == 2, "reopen persisted binary $EPM cache");
    }

    // Advance clock +31 days -> sweep MUST evict unpinned peer and retain pinned peer
    const uint64_t plus_31d = now_ms + (31ULL * 24ULL * 60ULL * 60ULL * 1000ULL);
    sdn_epm_cache_entry_t got{};
    require(sdn_epm_cache_get(cache, "16Uiu2HAmUnpinnedPeer", plus_31d, &got, nullptr) == SDN_ERR_EXPIRED,
            "expired unpinned $EPM reports SDN_ERR_EXPIRED before sweep");

    size_t evicted = 0;
    require(sdn_epm_cache_sweep(cache, plus_31d, &evicted) == SDN_OK, "sweep +31d");
    require(evicted == 1 && sdn_epm_cache_count(cache) == 1, "sweep evicted exactly unpinned peer");
    require(sdn_epm_cache_get(cache, "16Uiu2HAmUnpinnedPeer", plus_31d, &got, nullptr) == SDN_ERR_NOT_FOUND,
            "swept peer returns SDN_ERR_NOT_FOUND");

    sdn_buffer_t restored_epm{};
    require(sdn_epm_cache_get(cache, "16Uiu2HAmPinnedPeer", plus_31d, &got, &restored_epm) == SDN_OK,
            "pinned peer survives +31d sweep");
    require(got.pinned && restored_epm.len == epm_buf.len &&
                std::memcmp(restored_epm.data, epm_buf.data, epm_buf.len) == 0,
            "pinned peer restored $EPM bytes exact");
    sdn_buffer_free(&restored_epm);
    sdn_epm_cache_close(cache);
  }
  std::cout << "[PASS] 7. 30-day TTL local peer $EPM CID cache (binary TLV, anti-rollback, +31d pin-exempt sweep)\n";

  sdn_buffer_free(&dva_hw);
  sdn_buffer_free(&dva_sb);
  sdn_buffer_free(&dva_sw);
  sdn_buffer_free(&dva_rev);
  sdn_buffer_free(&pair_uri);
  sdn_buffer_free(&epm_buf);
  sdn_buffer_free(&vcf_buf);
  sdn_buffer_free(&vcard_text);
  sdn_buffer_free(&ndef_buf);
  sdn_buffer_free(&aba_buf);
  sdn_buffer_free(&cot_h3);
  sdn_buffer_free(&cot_syn);
  sdn_buffer_free(&cot_exact);
  sdn_buffer_free(&cot_sealed);
  sdn_buffer_free(&trk_buf);
  sdn_buffer_free(&push_cht);
  sdn_buffer_free(&push_ord);

  std::cout << "ALL SDNCore C++17 E2E CHECKS PASSED\n";
  return 0;
}
