#include "sdn_core_internal.hpp"
#include "sds_mobile_generated.h"

#include <algorithm>
#include <cctype>
#include <cstring>
#include <mutex>
#include <string>
#include <unordered_map>
#include <vector>

namespace sdn::core {
namespace {

using namespace sdn::sds;

std::string str_or_empty(const flatbuffers::String *s) {
  return s ? std::string(s->c_str(), s->size()) : std::string();
}

std::string to_lower_trim(std::string s) {
  while (!s.empty() && std::isspace(static_cast<unsigned char>(s.front()))) s.erase(s.begin());
  while (!s.empty() && std::isspace(static_cast<unsigned char>(s.back()))) s.pop_back();
  for (char &c : s) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
  return s;
}

void compute_dva_signing_digest_from_fields(
    const std::string &delegation_id,
    const std::string &root_pubkey,
    const std::string &root_epm_cid,
    const std::string &device_id,
    const std::string &device_label,
    uint8_t platform,
    uint8_t attestation_format,
    const std::string &signing_alg,
    const std::string &encryption_alg,
    const std::string &root_sig_alg,
    uint8_t max_trust_tier,
    uint64_t not_before_ms,
    uint64_t not_after_ms,
    uint32_t revision_seq,
    bool revoked,
    uint64_t revoked_at_ms,
    const std::string &revocation_reason,
    const uint8_t *del_sign_pub,
    size_t del_sign_pub_len,
    const uint8_t *del_enc_pub,
    size_t del_enc_pub_len,
    const uint8_t *hw_p256,
    size_t hw_p256_len,
    const uint8_t *att_blob,
    size_t att_blob_len,
    const uint8_t *att_nonce,
    size_t att_nonce_len,
    const uint8_t *scopes,
    size_t scopes_len,
    uint8_t out_digest[32]) {
  std::vector<uint8_t> buf;
  buf.reserve(512 + del_sign_pub_len + del_enc_pub_len + hw_p256_len + att_blob_len);
  static constexpr uint8_t kDomain[5] = {'$', 'D', 'V', 'A', 0x00};
  buf.insert(buf.end(), kDomain, kDomain + sizeof(kDomain));

  append_lp(buf, delegation_id);
  append_lp(buf, root_pubkey);
  append_lp(buf, root_epm_cid);
  append_lp(buf, device_id);
  append_lp(buf, device_label);
  append_u8(buf, platform);
  append_u8(buf, attestation_format);
  append_lp(buf, signing_alg);
  append_lp(buf, encryption_alg);
  append_lp(buf, root_sig_alg);
  append_u8(buf, max_trust_tier);
  append_u64_be(buf, not_before_ms);
  append_u64_be(buf, not_after_ms);
  append_u32_be(buf, revision_seq);
  append_u8(buf, revoked ? 1 : 0);
  append_u64_be(buf, revoked_at_ms);
  append_lp(buf, revocation_reason);
  append_lp(buf, del_sign_pub, del_sign_pub_len);
  append_lp(buf, del_enc_pub, del_enc_pub_len);
  append_lp(buf, hw_p256, hw_p256_len);
  append_lp(buf, att_blob, att_blob_len);
  append_lp(buf, att_nonce, att_nonce_len);

  append_u32_be(buf, static_cast<uint32_t>(scopes_len));
  for (size_t i = 0; i < scopes_len; ++i) {
    append_u8(buf, scopes[i]);
  }
  sha256_raw(buf.data(), buf.size(), out_digest);
}

void compute_dva_signing_digest(const DVA *rec, uint8_t out_digest[32]) {
  std::vector<uint8_t> scopes;
  if (rec->ALLOWED_SCOPES()) {
    scopes.reserve(rec->ALLOWED_SCOPES()->size());
    for (auto s : *rec->ALLOWED_SCOPES()) {
      scopes.push_back(static_cast<uint8_t>(s));
    }
  }
  auto vec_ptr = [](const flatbuffers::Vector<uint8_t> *v) -> const uint8_t * {
    return v ? v->data() : nullptr;
  };
  auto vec_len = [](const flatbuffers::Vector<uint8_t> *v) -> size_t {
    return v ? v->size() : 0;
  };

  compute_dva_signing_digest_from_fields(
      str_or_empty(rec->DELEGATION_ID()),
      str_or_empty(rec->ROOT_PUBKEY()),
      str_or_empty(rec->ROOT_EPM_CID()),
      str_or_empty(rec->DEVICE_ID()),
      str_or_empty(rec->DEVICE_LABEL()),
      static_cast<uint8_t>(rec->PLATFORM()),
      static_cast<uint8_t>(rec->ATTESTATION_FORMAT()),
      str_or_empty(rec->SIGNING_ALGORITHM()),
      str_or_empty(rec->ENCRYPTION_ALGORITHM()),
      str_or_empty(rec->ROOT_SIGNATURE_ALGORITHM()),
      rec->MAX_TRUST_TIER(),
      rec->NOT_BEFORE_MS(),
      rec->NOT_AFTER_MS(),
      rec->REVISION_SEQ(),
      rec->REVOKED(),
      rec->REVOKED_AT_MS(),
      str_or_empty(rec->REVOCATION_REASON()),
      vec_ptr(rec->DELEGATED_SIGNING_PUBKEY()),
      vec_len(rec->DELEGATED_SIGNING_PUBKEY()),
      vec_ptr(rec->DELEGATED_ENCRYPTION_PUBKEY()),
      vec_len(rec->DELEGATED_ENCRYPTION_PUBKEY()),
      vec_ptr(rec->HARDWARE_P256_PUBKEY()),
      vec_len(rec->HARDWARE_P256_PUBKEY()),
      vec_ptr(rec->ATTESTATION_BLOB()),
      vec_len(rec->ATTESTATION_BLOB()),
      vec_ptr(rec->ATTESTATION_NONCE()),
      vec_len(rec->ATTESTATION_NONCE()),
      scopes.data(),
      scopes.size(),
      out_digest);
}

std::mutex g_verifier_mu;
sdn_pq_verify_fn g_pq_verify = nullptr;
void *g_pq_ctx = nullptr;
sdn_dva_attestation_verify_fn g_attestation_verify = nullptr;
void *g_attestation_ctx = nullptr;

bool is_hardware_attested_dva(const DVA *rec, uint64_t now_unix_ms) {
  const auto *blob = rec->ATTESTATION_BLOB();
  const auto *hw_key = rec->HARDWARE_P256_PUBKEY();
  const auto *nonce = rec->ATTESTATION_NONCE();
  if (!blob || blob->size() == 0 || !hw_key || hw_key->size() != 65 ||
      hw_key->Get(0) != 0x04 || !nonce || nonce->size() < 16) {
    return false;
  }
  const auto platform = rec->PLATFORM();
  const auto fmt = rec->ATTESTATION_FORMAT();
  bool supported_pair = false;
  switch (platform) {
    case dvaPlatform::APPLE_SECURE_ENCLAVE:
      supported_pair = (fmt == dvaAttestationFormat::APPLE_APP_ATTEST_CBOR);
      break;
    case dvaPlatform::ANDROID_STRONGBOX:
      supported_pair = (fmt == dvaAttestationFormat::ANDROID_KEY_ATTEST_X509);
      break;
    case dvaPlatform::TPM2:
      supported_pair = (fmt == dvaAttestationFormat::TPM2_QUOTE);
      break;
    case dvaPlatform::HARDWARE_TOKEN:
      supported_pair = (fmt == dvaAttestationFormat::WEBAUTHN_ATTESTATION ||
                        fmt == dvaAttestationFormat::TPM2_QUOTE);
      break;
    default:
      return false;
  }
  if (!supported_pair) return false;

  sdn_dva_attestation_verify_fn verify_fn = nullptr;
  void *verify_ctx = nullptr;
  {
    std::lock_guard<std::mutex> lock(g_verifier_mu);
    verify_fn = g_attestation_verify;
    verify_ctx = g_attestation_ctx;
  }
  // Fail closed to Tier <= 4 unless a cryptographic platform attestation
  // verifier validates the X.509/CBOR chain + nonce binding (#3370).
  if (!verify_fn) return false;
  return verify_fn(
      static_cast<sdn_dva_platform_t>(platform),
      static_cast<sdn_dva_attestation_format_t>(fmt),
      blob->data(), blob->size(),
      hw_key->data(), hw_key->size(),
      nonce->data(), nonce->size(),
      now_unix_ms,
      verify_ctx);
}

bool is_all_zero(const uint8_t *buf, size_t len) {
  uint8_t acc = 0;
  for (size_t i = 0; i < len; ++i) acc |= buf[i];
  return acc == 0;
}

sdn_status_t verify_sig_alg(
    const std::string &alg_raw,
    const uint8_t *pub,
    size_t pub_len,
    const uint8_t msg[32],
    const uint8_t *sig,
    size_t sig_len) {
  if (!pub || pub_len == 0 || !sig || sig_len == 0) {
    return SDN_ERR_BAD_ROOT_SIGNATURE;
  }
  if (is_all_zero(pub, pub_len) || is_all_zero(sig, sig_len)) {
    return SDN_ERR_BAD_ROOT_SIGNATURE;
  }
  const std::string alg = to_lower_trim(alg_raw);
  if (alg == "ed25519") {
    if (pub_len != 32 || sig_len != 64) return SDN_ERR_BAD_ROOT_SIGNATURE;
    return ed25519_verify_raw(pub, msg, 32, sig) ? SDN_OK : SDN_ERR_BAD_ROOT_SIGNATURE;
  }
  if (alg.empty() || alg == "ml-dsa-65" || alg == "mldsa65" ||
      alg == "ml-dsa-87" || alg == "mldsa87") {
    const std::string canon_alg =
        (alg == "ml-dsa-87" || alg == "mldsa87") ? "ml-dsa-87" : "ml-dsa-65";
    const size_t want_pub = (canon_alg == "ml-dsa-87") ? 2592 : 1952;
    const size_t want_sig = (canon_alg == "ml-dsa-87") ? 4627 : 3309;
    if (pub_len != want_pub || sig_len != want_sig) return SDN_ERR_BAD_ROOT_SIGNATURE;
    sdn_pq_verify_fn pq_fn = nullptr;
    void *pq_ctx = nullptr;
    {
      std::lock_guard<std::mutex> lock(g_verifier_mu);
      pq_fn = g_pq_verify;
      pq_ctx = g_pq_ctx;
    }
    // Fail closed (#3370): never accept ML-DSA signatures on length alone.
    if (!pq_fn) return SDN_ERR_UNSUPPORTED_ALG;
    return pq_fn(canon_alg.c_str(), pub, pub_len, msg, 32, sig, sig_len, pq_ctx)
               ? SDN_OK
               : SDN_ERR_BAD_ROOT_SIGNATURE;
  }
  return SDN_ERR_UNSUPPORTED_ALG;
}

}  // namespace
}  // namespace sdn::core

struct sdn_dva_registry_t {
  std::mutex mu;
  std::unordered_map<std::string, uint32_t> device_revisions;
  std::unordered_map<std::string, sdn_dva_eval_t> active_devices;
};

extern "C" {

sdn_status_t sdn_dva_build_signed(
    const sdn_dva_build_params_t *params,
    sdn_buffer_t *out_dva_frame) {
  if (!params || !out_dva_frame) return SDN_ERR_INVALID_ARG;
  if (!params->delegation_id || !params->root_pubkey_hex || !params->device_id ||
      !params->signing_algorithm || !params->encryption_algorithm ||
      !params->delegated_signing_pubkey || params->delegated_signing_pubkey_len == 0 ||
      !params->delegated_encryption_pubkey || params->delegated_encryption_pubkey_len == 0) {
    return SDN_ERR_INVALID_ARG;
  }

  const std::string delegation_id = params->delegation_id;
  const std::string root_pubkey = params->root_pubkey_hex;
  const std::string root_epm_cid = params->root_epm_cid ? params->root_epm_cid : "";
  const std::string device_id = params->device_id;
  const std::string device_label = params->device_label ? params->device_label : "";
  const std::string signing_alg = params->signing_algorithm;
  const std::string encryption_alg = params->encryption_algorithm;
  const std::string root_sig_alg =
      (params->root_signature_algorithm && params->root_signature_algorithm[0])
          ? std::string(params->root_signature_algorithm)
          : signing_alg;
  const std::string revocation_reason = params->revocation_reason ? params->revocation_reason : "";
  const uint8_t max_tier = params->max_trust_tier == 0 ? 4 : params->max_trust_tier;
  const uint32_t rev_seq = params->revision_seq == 0 ? 1 : params->revision_seq;

  uint8_t digest[32];
  sdn::core::compute_dva_signing_digest_from_fields(
      delegation_id,
      root_pubkey,
      root_epm_cid,
      device_id,
      device_label,
      static_cast<uint8_t>(params->platform),
      static_cast<uint8_t>(params->attestation_format),
      signing_alg,
      encryption_alg,
      root_sig_alg,
      max_tier,
      params->not_before_ms,
      params->not_after_ms,
      rev_seq,
      params->revoked,
      params->revoked_at_ms,
      revocation_reason,
      params->delegated_signing_pubkey,
      params->delegated_signing_pubkey_len,
      params->delegated_encryption_pubkey,
      params->delegated_encryption_pubkey_len,
      params->hardware_p256_pubkey,
      params->hardware_p256_pubkey_len,
      params->attestation_blob,
      params->attestation_blob_len,
      params->attestation_nonce,
      params->attestation_nonce_len,
      params->allowed_scopes,
      params->allowed_scopes_len,
      digest);

  std::vector<uint8_t> root_sig;
  if (params->root_ed25519_seed) {
    root_sig.resize(64);
    sdn::core::ed25519_sign_raw(params->root_ed25519_seed, digest, sizeof(digest), root_sig.data());
  } else if (params->precomputed_root_sig && params->precomputed_root_sig_len > 0) {
    root_sig.assign(params->precomputed_root_sig,
                    params->precomputed_root_sig + params->precomputed_root_sig_len);
  }

  std::vector<uint8_t> dev_sig;
  if (!params->revoked) {
    if (params->device_ed25519_seed) {
      dev_sig.resize(64);
      sdn::core::ed25519_sign_raw(params->device_ed25519_seed, digest, sizeof(digest), dev_sig.data());
    } else if (params->precomputed_device_sig && params->precomputed_device_sig_len > 0) {
      dev_sig.assign(params->precomputed_device_sig,
                     params->precomputed_device_sig + params->precomputed_device_sig_len);
    }
  }

  using namespace sdn::sds;
  flatbuffers::FlatBufferBuilder fbb(1024);
  auto del_id_off = fbb.CreateString(delegation_id);
  auto root_pub_off = fbb.CreateString(root_pubkey);
  auto root_cid_off = root_epm_cid.empty() ? 0 : fbb.CreateString(root_epm_cid);
  auto dev_id_off = fbb.CreateString(device_id);
  auto dev_lbl_off = device_label.empty() ? 0 : fbb.CreateString(device_label);
  auto sign_alg_off = fbb.CreateString(signing_alg);
  auto enc_alg_off = fbb.CreateString(encryption_alg);
  auto root_alg_off = fbb.CreateString(root_sig_alg);
  auto reason_off = revocation_reason.empty() ? 0 : fbb.CreateString(revocation_reason);

  auto del_sign_off = fbb.CreateVector(params->delegated_signing_pubkey, params->delegated_signing_pubkey_len);
  auto del_enc_off = fbb.CreateVector(params->delegated_encryption_pubkey, params->delegated_encryption_pubkey_len);
  auto hw_off = (params->hardware_p256_pubkey && params->hardware_p256_pubkey_len > 0)
                    ? fbb.CreateVector(params->hardware_p256_pubkey, params->hardware_p256_pubkey_len)
                    : 0;
  auto att_off = (params->attestation_blob && params->attestation_blob_len > 0)
                     ? fbb.CreateVector(params->attestation_blob, params->attestation_blob_len)
                     : 0;
  auto nonce_off = (params->attestation_nonce && params->attestation_nonce_len > 0)
                       ? fbb.CreateVector(params->attestation_nonce, params->attestation_nonce_len)
                       : 0;
  flatbuffers::Offset<flatbuffers::Vector<dvaScope>> scopes_off = 0;
  if (params->allowed_scopes && params->allowed_scopes_len > 0) {
    std::vector<dvaScope> sc(params->allowed_scopes_len);
    for (size_t i = 0; i < params->allowed_scopes_len; ++i) {
      sc[i] = static_cast<dvaScope>(params->allowed_scopes[i]);
    }
    scopes_off = fbb.CreateVector(sc);
  }
  auto rsig_off = root_sig.empty() ? 0 : fbb.CreateVector(root_sig);
  auto dsig_off = dev_sig.empty() ? 0 : fbb.CreateVector(dev_sig);

  DVABuilder b(fbb);
  b.add_DELEGATION_ID(del_id_off);
  b.add_ROOT_PUBKEY(root_pub_off);
  if (!root_cid_off.IsNull()) b.add_ROOT_EPM_CID(root_cid_off);
  b.add_DEVICE_ID(dev_id_off);
  if (!dev_lbl_off.IsNull()) b.add_DEVICE_LABEL(dev_lbl_off);
  b.add_PLATFORM(static_cast<dvaPlatform>(params->platform));
  b.add_ATTESTATION_FORMAT(static_cast<dvaAttestationFormat>(params->attestation_format));
  b.add_SIGNING_ALGORITHM(sign_alg_off);
  b.add_ENCRYPTION_ALGORITHM(enc_alg_off);
  b.add_ROOT_SIGNATURE_ALGORITHM(root_alg_off);
  b.add_MAX_TRUST_TIER(max_tier);
  b.add_NOT_BEFORE_MS(params->not_before_ms);
  b.add_NOT_AFTER_MS(params->not_after_ms);
  b.add_REVISION_SEQ(rev_seq);
  b.add_REVOKED(params->revoked);
  b.add_REVOKED_AT_MS(params->revoked_at_ms);
  if (!reason_off.IsNull()) b.add_REVOCATION_REASON(reason_off);
  b.add_DELEGATED_SIGNING_PUBKEY(del_sign_off);
  b.add_DELEGATED_ENCRYPTION_PUBKEY(del_enc_off);
  if (!hw_off.IsNull()) b.add_HARDWARE_P256_PUBKEY(hw_off);
  if (!att_off.IsNull()) b.add_ATTESTATION_BLOB(att_off);
  if (!nonce_off.IsNull()) b.add_ATTESTATION_NONCE(nonce_off);
  if (!scopes_off.IsNull()) b.add_ALLOWED_SCOPES(scopes_off);
  if (!rsig_off.IsNull()) b.add_ROOT_SIGNATURE(rsig_off);
  if (!dsig_off.IsNull()) b.add_DEVICE_COUNTERSIGNATURE(dsig_off);

  FinishSizePrefixedDVABuffer(fbb, b.Finish());
  return sdn::core::copy_to_buffer(fbb.GetBufferPointer(), fbb.GetSize(), out_dva_frame);
}

sdn_status_t sdn_dva_revoke(
    const uint8_t *existing_dva_frame,
    size_t existing_dva_len,
    uint64_t revoked_at_ms,
    const char *reason,
    const uint8_t root_ed25519_seed[32],
    sdn_buffer_t *out_revoked_dva_frame) {
  if (!existing_dva_frame || !root_ed25519_seed || !out_revoked_dva_frame) {
    return SDN_ERR_INVALID_ARG;
  }
  const auto kind = sdn::core::detect_sds_frame(existing_dva_frame, existing_dva_len, "$DVA");
  if (kind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
  flatbuffers::Verifier verifier(existing_dva_frame, existing_dva_len);
  const sdn::sds::DVA *rec = nullptr;
  if (kind == sdn::core::FrameKind::SizePrefixed) {
    if (!sdn::sds::VerifySizePrefixedDVABuffer(verifier)) return SDN_ERR_MALFORMED_BUFFER;
    rec = sdn::sds::GetSizePrefixedDVA(existing_dva_frame);
  } else {
    if (!sdn::sds::VerifyDVABuffer(verifier)) return SDN_ERR_MALFORMED_BUFFER;
    rec = sdn::sds::GetDVA(existing_dva_frame);
  }

  std::vector<uint8_t> scopes;
  if (rec->ALLOWED_SCOPES()) {
    for (auto s : *rec->ALLOWED_SCOPES()) scopes.push_back(static_cast<uint8_t>(s));
  }

  sdn_dva_build_params_t p{};
  const std::string del_id = sdn::core::str_or_empty(rec->DELEGATION_ID());
  const std::string root_pub = sdn::core::str_or_empty(rec->ROOT_PUBKEY());
  const std::string root_cid = sdn::core::str_or_empty(rec->ROOT_EPM_CID());
  const std::string dev_id = sdn::core::str_or_empty(rec->DEVICE_ID());
  const std::string dev_lbl = sdn::core::str_or_empty(rec->DEVICE_LABEL());
  const std::string sign_alg = sdn::core::str_or_empty(rec->SIGNING_ALGORITHM());
  const std::string enc_alg = sdn::core::str_or_empty(rec->ENCRYPTION_ALGORITHM());
  const std::string root_alg = sdn::core::str_or_empty(rec->ROOT_SIGNATURE_ALGORITHM());

  p.delegation_id = del_id.c_str();
  p.root_pubkey_hex = root_pub.c_str();
  p.root_epm_cid = root_cid.c_str();
  p.device_id = dev_id.c_str();
  p.device_label = dev_lbl.c_str();
  p.platform = static_cast<sdn_dva_platform_t>(rec->PLATFORM());
  p.attestation_format = static_cast<sdn_dva_attestation_format_t>(rec->ATTESTATION_FORMAT());
  p.signing_algorithm = sign_alg.c_str();
  p.encryption_algorithm = enc_alg.c_str();
  p.root_signature_algorithm = root_alg.empty() ? "ed25519" : root_alg.c_str();
  p.max_trust_tier = rec->MAX_TRUST_TIER();
  p.not_before_ms = rec->NOT_BEFORE_MS();
  p.not_after_ms = rec->NOT_AFTER_MS();
  p.revision_seq = rec->REVISION_SEQ() + 1;
  p.revoked = true;
  p.revoked_at_ms = revoked_at_ms;
  p.revocation_reason = (reason && reason[0]) ? reason : "DEVICE_REVOKED";
  p.delegated_signing_pubkey = rec->DELEGATED_SIGNING_PUBKEY() ? rec->DELEGATED_SIGNING_PUBKEY()->data() : nullptr;
  p.delegated_signing_pubkey_len = rec->DELEGATED_SIGNING_PUBKEY() ? rec->DELEGATED_SIGNING_PUBKEY()->size() : 0;
  p.delegated_encryption_pubkey = rec->DELEGATED_ENCRYPTION_PUBKEY() ? rec->DELEGATED_ENCRYPTION_PUBKEY()->data() : nullptr;
  p.delegated_encryption_pubkey_len = rec->DELEGATED_ENCRYPTION_PUBKEY() ? rec->DELEGATED_ENCRYPTION_PUBKEY()->size() : 0;
  p.hardware_p256_pubkey = rec->HARDWARE_P256_PUBKEY() ? rec->HARDWARE_P256_PUBKEY()->data() : nullptr;
  p.hardware_p256_pubkey_len = rec->HARDWARE_P256_PUBKEY() ? rec->HARDWARE_P256_PUBKEY()->size() : 0;
  p.attestation_blob = rec->ATTESTATION_BLOB() ? rec->ATTESTATION_BLOB()->data() : nullptr;
  p.attestation_blob_len = rec->ATTESTATION_BLOB() ? rec->ATTESTATION_BLOB()->size() : 0;
  p.attestation_nonce = rec->ATTESTATION_NONCE() ? rec->ATTESTATION_NONCE()->data() : nullptr;
  p.attestation_nonce_len = rec->ATTESTATION_NONCE() ? rec->ATTESTATION_NONCE()->size() : 0;
  p.allowed_scopes = scopes.empty() ? nullptr : scopes.data();
  p.allowed_scopes_len = scopes.size();
  p.root_ed25519_seed = root_ed25519_seed;

  return sdn_dva_build_signed(&p, out_revoked_dva_frame);
}

void sdn_dva_set_verifiers(
    sdn_pq_verify_fn pq_verify,
    void *pq_ctx,
    sdn_dva_attestation_verify_fn attestation_verify,
    void *attestation_ctx) {
  std::lock_guard<std::mutex> lock(sdn::core::g_verifier_mu);
  sdn::core::g_pq_verify = pq_verify;
  sdn::core::g_pq_ctx = pq_ctx;
  sdn::core::g_attestation_verify = attestation_verify;
  sdn::core::g_attestation_ctx = attestation_ctx;
}

sdn_status_t sdn_dva_verify_and_evaluate(
    const uint8_t *dva_frame,
    size_t dva_len,
    uint64_t now_unix_ms,
    bool verify_signatures,
    sdn_dva_eval_t *out_eval) {
  if (!dva_frame || !out_eval) return SDN_ERR_INVALID_ARG;
  std::memset(out_eval, 0, sizeof(*out_eval));

  const auto kind = sdn::core::detect_sds_frame(dva_frame, dva_len, "$DVA");
  if (kind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
  flatbuffers::Verifier verifier(dva_frame, dva_len);
  const sdn::sds::DVA *rec = nullptr;
  if (kind == sdn::core::FrameKind::SizePrefixed) {
    if (!sdn::sds::VerifySizePrefixedDVABuffer(verifier)) return SDN_ERR_MALFORMED_BUFFER;
    rec = sdn::sds::GetSizePrefixedDVA(dva_frame);
  } else {
    if (!sdn::sds::VerifyDVABuffer(verifier)) return SDN_ERR_MALFORMED_BUFFER;
    rec = sdn::sds::GetDVA(dva_frame);
  }

  const std::string del_id = sdn::core::str_or_empty(rec->DELEGATION_ID());
  const std::string root_hex = sdn::core::to_lower_trim(sdn::core::str_or_empty(rec->ROOT_PUBKEY()));
  const std::string dev_id = sdn::core::str_or_empty(rec->DEVICE_ID());
  if (del_id.empty() || root_hex.empty() || dev_id.empty()) {
    return SDN_ERR_MALFORMED_BUFFER;
  }
  if (!rec->DELEGATED_SIGNING_PUBKEY() || rec->DELEGATED_SIGNING_PUBKEY()->size() == 0 ||
      !rec->DELEGATED_ENCRYPTION_PUBKEY() || rec->DELEGATED_ENCRYPTION_PUBKEY()->size() == 0) {
    return SDN_ERR_MALFORMED_BUFFER;
  }

  std::vector<uint8_t> root_pub;
  if (!sdn::core::from_hex(root_hex, root_pub) || root_pub.empty()) {
    return SDN_ERR_MALFORMED_BUFFER;
  }

  bool sigs_ok = false;
  if (verify_signatures) {
    uint8_t digest[32];
    sdn::core::compute_dva_signing_digest(rec, digest);
    std::string root_alg = sdn::core::str_or_empty(rec->ROOT_SIGNATURE_ALGORITHM());
    if (root_alg.empty()) root_alg = sdn::core::str_or_empty(rec->SIGNING_ALGORITHM());
    const auto *rsig = rec->ROOT_SIGNATURE();
    sdn_status_t rrc = sdn::core::verify_sig_alg(
        root_alg, root_pub.data(), root_pub.size(), digest,
        rsig ? rsig->data() : nullptr, rsig ? rsig->size() : 0);
    if (rrc != SDN_OK) return rrc == SDN_ERR_UNSUPPORTED_ALG ? SDN_ERR_UNSUPPORTED_ALG : SDN_ERR_BAD_ROOT_SIGNATURE;

    if (!rec->REVOKED()) {
      const auto *dsig = rec->DEVICE_COUNTERSIGNATURE();
      const auto *dpub = rec->DELEGATED_SIGNING_PUBKEY();
      sdn_status_t drc = sdn::core::verify_sig_alg(
          sdn::core::str_or_empty(rec->SIGNING_ALGORITHM()),
          dpub->data(), dpub->size(), digest,
          dsig ? dsig->data() : nullptr, dsig ? dsig->size() : 0);
      if (drc != SDN_OK) return drc == SDN_ERR_UNSUPPORTED_ALG ? SDN_ERR_UNSUPPORTED_ALG : SDN_ERR_BAD_DEVICE_SIGNATURE;

      if (now_unix_ms > 0) {
        if (rec->NOT_BEFORE_MS() > 0 && now_unix_ms < rec->NOT_BEFORE_MS()) return SDN_ERR_EXPIRED;
        if (rec->NOT_AFTER_MS() > 0 && now_unix_ms > rec->NOT_AFTER_MS()) return SDN_ERR_EXPIRED;
      }
    }
    sigs_ok = true;
  }

  const bool revoked = rec->REVOKED();
  const bool hw_attested = sdn::core::is_hardware_attested_dva(rec, now_unix_ms);
  const uint8_t requested = std::min<uint8_t>(5, rec->MAX_TRUST_TIER());
  const int8_t effective = revoked
                               ? static_cast<int8_t>(-1)
                               : (hw_attested ? static_cast<int8_t>(requested)
                                              : static_cast<int8_t>(std::min<uint8_t>(4, requested)));

  sdn::core::copy_cstr(out_eval->delegation_id, sizeof(out_eval->delegation_id), del_id);
  sdn::core::copy_cstr(out_eval->root_pubkey_hex, sizeof(out_eval->root_pubkey_hex), root_hex);
  sdn::core::copy_cstr(out_eval->root_epm_cid, sizeof(out_eval->root_epm_cid), sdn::core::str_or_empty(rec->ROOT_EPM_CID()));
  sdn::core::copy_cstr(out_eval->device_id, sizeof(out_eval->device_id), dev_id);
  sdn::core::copy_cstr(out_eval->device_label, sizeof(out_eval->device_label), sdn::core::str_or_empty(rec->DEVICE_LABEL()));
  out_eval->platform = static_cast<sdn_dva_platform_t>(rec->PLATFORM());
  out_eval->attestation_format = static_cast<sdn_dva_attestation_format_t>(rec->ATTESTATION_FORMAT());
  out_eval->revision_seq = rec->REVISION_SEQ();
  out_eval->revoked = revoked;
  out_eval->hardware_attested = hw_attested;
  out_eval->signatures_verified = sigs_ok;
  out_eval->requested_max_tier = requested;
  out_eval->effective_max_trust_tier = effective;
  out_eval->not_before_ms = rec->NOT_BEFORE_MS();
  out_eval->not_after_ms = rec->NOT_AFTER_MS();
  return SDN_OK;
}

sdn_dva_registry_t *sdn_dva_registry_create(void) { return new sdn_dva_registry_t(); }

void sdn_dva_registry_destroy(sdn_dva_registry_t *registry) { delete registry; }

sdn_status_t sdn_dva_registry_apply(
    sdn_dva_registry_t *registry,
    const uint8_t *dva_frame,
    size_t dva_len,
    uint64_t now_unix_ms,
    bool verify_signatures,
    sdn_dva_eval_t *out_eval) {
  if (!registry || !dva_frame) return SDN_ERR_INVALID_ARG;
  sdn_dva_eval_t ev{};
  sdn_status_t st = sdn_dva_verify_and_evaluate(dva_frame, dva_len, now_unix_ms, verify_signatures, &ev);
  if (st != SDN_OK) return st;

  std::lock_guard<std::mutex> lock(registry->mu);
  const std::string dev_id(ev.device_id);
  auto it = registry->device_revisions.find(dev_id);
  if (it != registry->device_revisions.end()) {
    if (ev.revision_seq < it->second) {
      return SDN_ERR_STALE_REVISION;
    }
    if (ev.revision_seq == it->second) {
      auto prev_it = registry->active_devices.find(dev_id);
      const bool prev_revoked = (prev_it != registry->active_devices.end() && prev_it->second.revoked);
      if (!ev.revoked || prev_revoked) {
        return SDN_ERR_STALE_REVISION;
      }
    }
  }
  registry->device_revisions[dev_id] = ev.revision_seq;
  registry->active_devices[dev_id] = ev;
  if (out_eval) *out_eval = ev;
  return SDN_OK;
}

/* ============================================================================
 * QR + X-Wing + SAS Device Pairing Payload (compact binary TLV inside sdn-pair:)
 * ============================================================================ */

sdn_status_t sdn_pairing_encode_uri(
    const sdn_pairing_payload_t *payload,
    sdn_buffer_t *out_uri_utf8,
    sdn_sas_t *out_sas) {
  if (!payload || !out_uri_utf8) return SDN_ERR_INVALID_ARG;
  std::vector<uint8_t> bin;
  bin.reserve(256);
  bin.push_back(0x01);  // version 1
  sdn::core::append_lp(bin, std::string(payload->root_epm_cid));
  sdn::core::append_lp(bin, std::string(payload->root_pubkey_hex));
  sdn::core::append_lp(bin, std::string(payload->relay_multiaddr));
  bin.insert(bin.end(), payload->ephemeral_x25519_pub, payload->ephemeral_x25519_pub + 32);
  bin.insert(bin.end(), payload->mlkem768_pub_sha256, payload->mlkem768_pub_sha256 + 32);
  bin.insert(bin.end(), payload->challenge_nonce, payload->challenge_nonce + 32);
  sdn::core::append_u64_be(bin, payload->expires_at_ms);

  if (out_sas) {
    sdn_status_t sst = sdn_derive_sas(bin.data(), bin.size(), out_sas);
    if (sst != SDN_OK) return sst;
  }
  const std::string uri = std::string("sdn-pair:v1/") + sdn::core::to_base64url(bin.data(), bin.size());
  return sdn::core::copy_to_buffer(uri, out_uri_utf8);
}

sdn_status_t sdn_pairing_decode_uri(
    const char *uri,
    sdn_pairing_payload_t *out_payload,
    sdn_sas_t *out_sas) {
  if (!uri || !out_payload) return SDN_ERR_INVALID_ARG;
  static constexpr const char kPrefix[] = "sdn-pair:v1/";
  const size_t prefix_len = sizeof(kPrefix) - 1;
  if (std::strncmp(uri, kPrefix, prefix_len) != 0) return SDN_ERR_MALFORMED_BUFFER;

  std::vector<uint8_t> bin;
  if (!sdn::core::from_base64url(std::string(uri + prefix_len), bin)) {
    return SDN_ERR_MALFORMED_BUFFER;
  }
  size_t off = 0;
  auto read_u32 = [&](uint32_t &v) -> bool {
    if (off + 4 > bin.size()) return false;
    v = (static_cast<uint32_t>(bin[off]) << 24) |
        (static_cast<uint32_t>(bin[off + 1]) << 16) |
        (static_cast<uint32_t>(bin[off + 2]) << 8) |
        static_cast<uint32_t>(bin[off + 3]);
    off += 4;
    return true;
  };
  auto read_lp_str = [&](char *dst, size_t cap) -> bool {
    uint32_t n = 0;
    if (!read_u32(n) || off + n > bin.size()) return false;
    std::string s(reinterpret_cast<const char *>(bin.data() + off), n);
    off += n;
    sdn::core::copy_cstr(dst, cap, s);
    return true;
  };

  if (bin.empty() || bin[off++] != 0x01) return SDN_ERR_MALFORMED_BUFFER;
  std::memset(out_payload, 0, sizeof(*out_payload));
  if (!read_lp_str(out_payload->root_epm_cid, sizeof(out_payload->root_epm_cid))) return SDN_ERR_MALFORMED_BUFFER;
  if (!read_lp_str(out_payload->root_pubkey_hex, sizeof(out_payload->root_pubkey_hex))) return SDN_ERR_MALFORMED_BUFFER;
  if (!read_lp_str(out_payload->relay_multiaddr, sizeof(out_payload->relay_multiaddr))) return SDN_ERR_MALFORMED_BUFFER;
  if (off + 32 + 32 + 32 + 8 != bin.size()) return SDN_ERR_MALFORMED_BUFFER;
  std::memcpy(out_payload->ephemeral_x25519_pub, bin.data() + off, 32); off += 32;
  std::memcpy(out_payload->mlkem768_pub_sha256, bin.data() + off, 32); off += 32;
  std::memcpy(out_payload->challenge_nonce, bin.data() + off, 32); off += 32;
  uint64_t exp = 0;
  for (int i = 0; i < 8; ++i) exp = (exp << 8) | bin[off++];
  out_payload->expires_at_ms = exp;

  if (out_sas) {
    return sdn_derive_sas(bin.data(), bin.size(), out_sas);
  }
  return SDN_OK;
}

}  // extern "C"
