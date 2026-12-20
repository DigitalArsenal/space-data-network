#include "sdn_core_internal.hpp"
#include "sds_mobile_generated.h"

#include <algorithm>
#include <cctype>
#include <cstdio>
#include <cstring>
#include <string>
#include <vector>

namespace sdn::core {
namespace {

using namespace sdn::sds;

std::string str_or(const flatbuffers::String *s) {
  return s ? std::string(s->c_str(), s->size()) : std::string();
}

std::string trim(const std::string &s) {
  size_t b = 0;
  while (b < s.size() && std::isspace(static_cast<unsigned char>(s[b]))) ++b;
  size_t e = s.size();
  while (e > b && std::isspace(static_cast<unsigned char>(s[e - 1]))) --e;
  return s.substr(b, e - b);
}

std::string to_lower(std::string s) {
  for (char &c : s) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
  return s;
}

std::string escape_vcard_text(const std::string &v) {
  std::string out;
  out.reserve(v.size() + 8);
  for (char c : v) {
    if (c == '\\') out += "\\\\";
    else if (c == '\r') continue;
    else if (c == '\n') out += "\\n";
    else if (c == ',') out += "\\,";
    else if (c == ';') out += "\\;";
    else out.push_back(c);
  }
  return out;
}

std::string unescape_vcard_text(const std::string &v) {
  std::string out;
  out.reserve(v.size());
  for (size_t i = 0; i < v.size(); ++i) {
    if (v[i] == '\\' && i + 1 < v.size()) {
      char n = v[++i];
      if (n == 'n' || n == 'N') out.push_back('\n');
      else out.push_back(n);
    } else {
      out.push_back(v[i]);
    }
  }
  return trim(out);
}

std::string fold_vcard_line(const std::string &line) {
  constexpr size_t kLimit = 74;
  if (line.size() <= kLimit) return line;
  std::string out;
  out.reserve(line.size() + (line.size() / kLimit) * 3);
  for (size_t off = 0; off < line.size(); off += kLimit) {
    if (off > 0) out += "\r\n ";
    out += line.substr(off, std::min(kLimit, line.size() - off));
  }
  return out;
}

std::string unfold_vcard(const std::string &raw) {
  std::string out;
  out.reserve(raw.size());
  for (size_t i = 0; i < raw.size(); ++i) {
    if (raw[i] == '\r' && i + 2 < raw.size() && raw[i + 1] == '\n' && (raw[i + 2] == ' ' || raw[i + 2] == '\t')) {
      i += 2;
      continue;
    }
    if (raw[i] == '\n' && i + 1 < raw.size() && (raw[i + 1] == ' ' || raw[i + 1] == '\t')) {
      i += 1;
      continue;
    }
    out.push_back(raw[i]);
  }
  return out;
}

void compute_epm_signing_digest(
    const sdn_epm_input_t *in,
    uint8_t out_digest[32]) {
  std::vector<uint8_t> buf;
  static constexpr uint8_t kDom[5] = {'$', 'E', 'P', 'M', 0x00};
  buf.insert(buf.end(), kDom, kDom + sizeof(kDom));
  auto add_s = [&](const char *s) { append_lp(buf, std::string(s ? s : "")); };
  add_s(in->dn);
  add_s(in->legal_name);
  add_s(in->family_name);
  add_s(in->given_name);
  add_s(in->email);
  add_s(in->telephone);
  add_s(in->job_title);
  add_s(in->signing_pubkey_hex);
  add_s(in->signing_algorithm);
  add_s(in->encryption_pubkey_hex);
  add_s(in->encryption_algorithm);
  append_u64_be(buf, static_cast<uint64_t>(in->signature_timestamp_sec));
  sha256_raw(buf.data(), buf.size(), out_digest);
}

void compute_aba_signing_digest(
    const std::string &entry_id,
    const std::string &node_peer_id,
    const uint8_t *pub,
    size_t pub_len,
    const std::string &sig_alg,
    const uint8_t profile_sha256[32],
    uint8_t visibility,
    uint64_t created_at_ms,
    uint64_t updated_at_ms,
    bool deleted,
    const std::string &note,
    uint8_t out_digest[32]) {
  std::vector<uint8_t> buf;
  static constexpr uint8_t kDom[5] = {'$', 'A', 'B', 'A', 0x00};
  buf.insert(buf.end(), kDom, kDom + sizeof(kDom));
  append_lp(buf, entry_id);
  append_lp(buf, node_peer_id);
  append_lp(buf, pub, pub_len);
  append_lp(buf, sig_alg);
  append_lp(buf, profile_sha256, 32);
  append_u8(buf, visibility);
  append_u64_be(buf, created_at_ms);
  append_u64_be(buf, updated_at_ms);
  append_u8(buf, deleted ? 1 : 0);
  append_lp(buf, note);
  sha256_raw(buf.data(), buf.size(), out_digest);
}

void compute_console_login_digest(
    const char *origin,
    const uint8_t nonce[32],
    const char *device_id,
    const char *dva_cid,
    uint64_t signed_at_ms,
    uint8_t out_digest[32]) {
  std::vector<uint8_t> buf;
  static constexpr char kDom[] = "SDN-CONSOLE-LOGIN-V1";
  buf.insert(buf.end(), kDom, kDom + sizeof(kDom));  // includes NUL
  append_lp(buf, std::string(origin ? origin : ""));
  append_lp(buf, nonce, 32);
  append_lp(buf, std::string(device_id ? device_id : ""));
  append_lp(buf, std::string(dva_cid ? dva_cid : ""));
  append_u64_be(buf, signed_at_ms);
  sha256_raw(buf.data(), buf.size(), out_digest);
}

}  // namespace
}  // namespace sdn::core

extern "C" {

sdn_status_t sdn_epm_build_signed(
    const sdn_epm_input_t *input,
    sdn_buffer_t *out_epm_frame,
    char *out_epm_cid,
    size_t out_epm_cid_cap) {
  if (!input || !out_epm_frame || !input->dn || !input->signing_pubkey_hex) {
    return SDN_ERR_INVALID_ARG;
  }

  std::string sig_hex;
  const std::string sign_alg =
      (input->signing_algorithm && input->signing_algorithm[0]) ? input->signing_algorithm : "ed25519";
  if (input->ed25519_seed) {
    uint8_t digest[32];
    sdn::core::compute_epm_signing_digest(input, digest);
    uint8_t sig[64];
    sdn::core::ed25519_sign_raw(input->ed25519_seed, digest, sizeof(digest), sig);
    sig_hex = sdn::core::to_hex_lower(sig, sizeof(sig));
  } else if (input->precomputed_signature_hex) {
    sig_hex = input->precomputed_signature_hex;
  }

  using namespace sdn::sds;
  flatbuffers::FlatBufferBuilder fbb(1024);

  std::vector<flatbuffers::Offset<CryptoKey>> keys;
  {
    auto pk_off = fbb.CreateString(input->signing_pubkey_hex);
    auto alg_off = fbb.CreateString(sign_alg);
    CryptoKeyBuilder kb(fbb);
    kb.add_PUBLIC_KEY(pk_off);
    kb.add_KEY_TYPE(KeyType::Signing);
    kb.add_ALGORITHM(alg_off);
    keys.push_back(kb.Finish());
  }
  if (input->encryption_pubkey_hex && input->encryption_pubkey_hex[0]) {
    auto pk_off = fbb.CreateString(input->encryption_pubkey_hex);
    auto alg_off = fbb.CreateString(
        (input->encryption_algorithm && input->encryption_algorithm[0])
            ? input->encryption_algorithm
            : "x25519-ml-kem-768");
    CryptoKeyBuilder kb(fbb);
    kb.add_PUBLIC_KEY(pk_off);
    kb.add_KEY_TYPE(KeyType::Encryption);
    kb.add_ALGORITHM(alg_off);
    keys.push_back(kb.Finish());
  }

  auto keys_off = fbb.CreateVector(keys);
  auto dn_off = fbb.CreateString(input->dn);
  auto legal_off = (input->legal_name && input->legal_name[0]) ? fbb.CreateString(input->legal_name) : 0;
  auto fam_off = (input->family_name && input->family_name[0]) ? fbb.CreateString(input->family_name) : 0;
  auto giv_off = (input->given_name && input->given_name[0]) ? fbb.CreateString(input->given_name) : 0;
  auto email_off = (input->email && input->email[0]) ? fbb.CreateString(input->email) : 0;
  auto tel_off = (input->telephone && input->telephone[0]) ? fbb.CreateString(input->telephone) : 0;
  auto title_off = (input->job_title && input->job_title[0]) ? fbb.CreateString(input->job_title) : 0;
  auto sig_off = sig_hex.empty() ? 0 : fbb.CreateString(sig_hex);
  auto salg_off = fbb.CreateString(sign_alg);

  EPMBuilder eb(fbb);
  eb.add_DN(dn_off);
  if (!legal_off.IsNull()) eb.add_LEGAL_NAME(legal_off);
  if (!fam_off.IsNull()) eb.add_FAMILY_NAME(fam_off);
  if (!giv_off.IsNull()) eb.add_GIVEN_NAME(giv_off);
  if (!email_off.IsNull()) eb.add_EMAIL(email_off);
  if (!tel_off.IsNull()) eb.add_TELEPHONE(tel_off);
  if (!title_off.IsNull()) eb.add_JOB_TITLE(title_off);
  eb.add_KEYS(keys_off);
  if (!sig_off.IsNull()) eb.add_SIGNATURE(sig_off);
  eb.add_SIGNATURE_TIMESTAMP(input->signature_timestamp_sec);
  eb.add_ENTITY_TYPE(EntityType::User);
  eb.add_SIGNATURE_ALGORITHM(salg_off);

  FinishSizePrefixedEPMBuffer(fbb, eb.Finish());

  if (out_epm_cid && out_epm_cid_cap > 0) {
    sdn_status_t cid_rc = sdn_cidv1_raw_sha256(
        fbb.GetBufferPointer(), fbb.GetSize(), out_epm_cid, out_epm_cid_cap);
    if (cid_rc != SDN_OK) return cid_rc;
  }
  return sdn::core::copy_to_buffer(fbb.GetBufferPointer(), fbb.GetSize(), out_epm_frame);
}

sdn_status_t sdn_epm_to_vcf(
    const uint8_t *epm_frame,
    size_t epm_len,
    sdn_vcf_form_t form,
    uint32_t byte_budget,
    const char *universal_link_base,
    sdn_buffer_t *out_vcf_frame,
    sdn_buffer_t *out_vcard_text) {
  if (!epm_frame || (!out_vcf_frame && !out_vcard_text)) return SDN_ERR_INVALID_ARG;
  const auto kind = sdn::core::detect_sds_frame(epm_frame, epm_len, "$EPM");
  if (kind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
  flatbuffers::Verifier v(epm_frame, epm_len);
  const sdn::sds::EPM *epm = nullptr;
  if (kind == sdn::core::FrameKind::SizePrefixed) {
    if (!sdn::sds::VerifySizePrefixedEPMBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
    epm = sdn::sds::GetSizePrefixedEPM(epm_frame);
  } else {
    if (!sdn::sds::VerifyEPMBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
    epm = sdn::sds::GetEPM(epm_frame);
  }

  const std::string epm_cid = sdn::core::compute_cidv1_raw_sha256(epm_frame, epm_len);
  uint8_t epm_sha[32];
  sdn::core::sha256_raw(epm_frame, epm_len, epm_sha);
  const std::string epm_sha_hex = sdn::core::to_hex_lower(epm_sha, sizeof(epm_sha));

  std::string fn = sdn::core::trim(sdn::core::str_or(epm->DN()));
  if (fn.empty()) fn = sdn::core::trim(sdn::core::str_or(epm->LEGAL_NAME()));
  if (fn.empty()) fn = "SDN Operator";

  const std::string org = sdn::core::trim(sdn::core::str_or(epm->LEGAL_NAME()));
  const std::string fam = sdn::core::trim(sdn::core::str_or(epm->FAMILY_NAME()));
  const std::string giv = sdn::core::trim(sdn::core::str_or(epm->GIVEN_NAME()));
  const std::string email = sdn::core::trim(sdn::core::str_or(epm->EMAIL()));
  const std::string tel = sdn::core::trim(sdn::core::str_or(epm->TELEPHONE()));
  const std::string title = sdn::core::trim(sdn::core::str_or(epm->JOB_TITLE()));
  const std::string sig_hex = sdn::core::trim(sdn::core::str_or(epm->SIGNATURE()));
  const std::string sig_alg = sdn::core::trim(sdn::core::str_or(epm->SIGNATURE_ALGORITHM()));
  const int64_t sig_ts = epm->SIGNATURE_TIMESTAMP();

  std::string sign_pub_hex, sign_alg_str, enc_pub_hex, enc_alg_str;
  if (epm->KEYS()) {
    for (const auto *k : *epm->KEYS()) {
      if (!k) continue;
      const std::string pk = sdn::core::trim(sdn::core::str_or(k->PUBLIC_KEY()));
      if (pk.empty()) continue;
      if (k->KEY_TYPE() == sdn::sds::KeyType::Signing && sign_pub_hex.empty()) {
        sign_pub_hex = pk;
        sign_alg_str = sdn::core::str_or(k->ALGORITHM());
      } else if (k->KEY_TYPE() == sdn::sds::KeyType::Encryption && enc_pub_hex.empty()) {
        enc_pub_hex = pk;
        enc_alg_str = sdn::core::str_or(k->ALGORITHM());
      }
    }
  }

  // §21 owner ruling: literal key bytes encoded as b64url in EMAIL aliases; never xpub/paths
  std::vector<uint8_t> sign_bytes, enc_bytes, sig_bytes;
  std::string sign_b64, enc_b64, sig_b64;
  if (!sign_pub_hex.empty() && sdn::core::from_hex(sign_pub_hex, sign_bytes) && !sign_bytes.empty()) {
    sign_b64 = sdn::core::to_base64url(sign_bytes.data(), sign_bytes.size());
  }
  if (!enc_pub_hex.empty() && sdn::core::from_hex(enc_pub_hex, enc_bytes) && !enc_bytes.empty()) {
    enc_b64 = sdn::core::to_base64url(enc_bytes.data(), enc_bytes.size());
  }
  if (!sig_hex.empty() && sdn::core::from_hex(sig_hex, sig_bytes) && !sig_bytes.empty()) {
    sig_b64 = sdn::core::to_base64url(sig_bytes.data(), sig_bytes.size());
  }

  struct AliasRow {
    sdn::sds::vcfAliasKind kind;
    std::string kind_token;
    std::string local_part;
    std::string domain;
    std::string encoding;
    std::string algorithm;
    std::string public_key;
    bool on_compact;
  };
  std::vector<AliasRow> aliases;
  if (!sign_b64.empty()) {
    aliases.push_back({
        sdn::sds::vcfAliasKind::SIGNING_KEY,
        "sign",
        sign_b64,
        "sign.spacedatanetwork.org",
        "base64url",
        sign_alg_str.empty() ? "ed25519" : sign_alg_str,
        sign_pub_hex,
        true,
    });
  }
  if (!enc_b64.empty()) {
    aliases.push_back({
        sdn::sds::vcfAliasKind::ENCRYPTION_KEY,
        "encrypt",
        enc_b64,
        "encrypt.spacedatanetwork.org",
        "base64url",
        enc_alg_str.empty() ? "x25519-ml-kem-768" : enc_alg_str,
        enc_pub_hex,
        true,
    });
  }
  if (!sig_b64.empty()) {
    aliases.push_back({
        sdn::sds::vcfAliasKind::PROFILE_SIGNATURE,
        "epmsig",
        sig_b64,
        "epmsig.spacedatanetwork.org",
        "base64url",
        sig_alg.empty() ? "ed25519" : sig_alg,
        "",
        true,
    });
  }
  if (form == SDN_VCF_FORM_FULL) {
    if (sig_ts != 0) {
      aliases.push_back({
          sdn::sds::vcfAliasKind::PROFILE_SIGNATURE_TIMESTAMP,
          "epmts",
          std::to_string(sig_ts),
          "epmts.spacedatanetwork.org",
          "decimal",
          "",
          "",
          false,
      });
    }
    aliases.push_back({
        sdn::sds::vcfAliasKind::PROFILE_CONTENT_ID,
        "epmcid",
        epm_cid,
        "epmcid.spacedatanetwork.org",
        "cidv1-base32",
        "",
        "",
        false,
    });
  }

  std::vector<std::string> unfolded_lines;
  unfolded_lines.push_back("BEGIN:VCARD");
  unfolded_lines.push_back("VERSION:3.0");
  const std::string n_val =
      sdn::core::escape_vcard_text(fam) + ";" +
      sdn::core::escape_vcard_text((fam.empty() && giv.empty()) ? fn : giv) + ";;;";
  unfolded_lines.push_back("N:" + n_val);
  unfolded_lines.push_back("FN:" + sdn::core::escape_vcard_text(fn));
  if (!org.empty() && org != fn) unfolded_lines.push_back("ORG:" + sdn::core::escape_vcard_text(org));
  if (!title.empty()) unfolded_lines.push_back("TITLE:" + sdn::core::escape_vcard_text(title));
  if (!email.empty()) unfolded_lines.push_back("EMAIL:" + sdn::core::escape_vcard_text(email));
  if (!tel.empty()) unfolded_lines.push_back("TEL:" + sdn::core::escape_vcard_text(tel));
  if (form == SDN_VCF_FORM_FULL && universal_link_base && universal_link_base[0]) {
    unfolded_lines.push_back("URL:" + std::string(universal_link_base) + "#" + epm_cid);
  }
  for (const auto &a : aliases) {
    unfolded_lines.push_back(
        "EMAIL;type=INTERNET;type=" + a.kind_token + ":" + a.local_part + "@" + a.domain);
  }
  unfolded_lines.push_back("END:VCARD");

  std::string card_text;
  uint32_t unfolded_bytes = 0;
  for (const auto &line : unfolded_lines) {
    unfolded_bytes += static_cast<uint32_t>(line.size() + 2);
    card_text += sdn::core::fold_vcard_line(line);
    card_text += "\r\n";
  }

  uint8_t card_sha[32];
  sdn::core::sha256_raw(reinterpret_cast<const uint8_t *>(card_text.data()), card_text.size(), card_sha);
  const std::string card_sha_hex = sdn::core::to_hex_lower(card_sha, sizeof(card_sha));
  const bool carries_chain = !sign_b64.empty() && !enc_b64.empty() && !sig_b64.empty();
  const bool within_budget = (byte_budget == 0) || (card_text.size() <= byte_budget);

  if (out_vcard_text) {
    sdn_status_t st = sdn::core::copy_to_buffer(card_text, out_vcard_text);
    if (st != SDN_OK) return st;
  }

  if (out_vcf_frame) {
    using namespace sdn::sds;
    flatbuffers::FlatBufferBuilder fbb(2048 + card_text.size());

    std::vector<flatbuffers::Offset<VCFAlias>> alias_offs;
    for (const auto &a : aliases) {
      const std::string addr = a.local_part + "@" + a.domain;
      auto kt_o = fbb.CreateString(a.kind_token);
      auto lp_o = fbb.CreateString(a.local_part);
      auto dm_o = fbb.CreateString(a.domain);
      auto ad_o = fbb.CreateString(addr);
      auto en_o = fbb.CreateString(a.encoding);
      auto al_o = a.algorithm.empty() ? 0 : fbb.CreateString(a.algorithm);
      auto pk_o = a.public_key.empty() ? 0 : fbb.CreateString(a.public_key);
      VCFAliasBuilder ab(fbb);
      ab.add_KIND(a.kind);
      ab.add_KIND_TOKEN(kt_o);
      ab.add_LOCAL_PART(lp_o);
      ab.add_DOMAIN(dm_o);
      ab.add_ADDRESS(ad_o);
      ab.add_ENCODING(en_o);
      if (!al_o.IsNull()) ab.add_ALGORITHM(al_o);
      if (!pk_o.IsNull()) ab.add_PUBLIC_KEY(pk_o);
      ab.add_ON_COMPACT_CARD(a.on_compact);
      ab.add_OCTET_LENGTH(static_cast<uint32_t>(
          std::string("EMAIL;type=INTERNET;type=" + a.kind_token + ":" + addr).size()));
      alias_offs.push_back(ab.Finish());
    }

    auto dn_s = fbb.CreateString(fn);
    auto cid_s = fbb.CreateString(epm_cid);
    auto sha_s = fbb.CreateString(epm_sha_hex);
    auto sig_s = sig_hex.empty() ? 0 : fbb.CreateString(sig_hex);
    auto salg_s = sig_alg.empty() ? 0 : fbb.CreateString(sig_alg);
    auto spub_s = sign_pub_hex.empty() ? 0 : fbb.CreateString(sign_pub_hex);
    auto epub_s = enc_pub_hex.empty() ? 0 : fbb.CreateString(enc_pub_hex);
    auto std_s = fbb.CreateString("$EPM");
    VCFSubjectBuilder sb(fbb);
    sb.add_DN(dn_s);
    sb.add_PROFILE_CID(cid_s);
    sb.add_PROFILE_SHA256(sha_s);
    if (!sig_s.IsNull()) sb.add_PROFILE_SIGNATURE(sig_s);
    if (!salg_s.IsNull()) sb.add_PROFILE_SIGNATURE_ALGORITHM(salg_s);
    sb.add_PROFILE_SIGNATURE_TIMESTAMP(sig_ts);
    if (!spub_s.IsNull()) sb.add_SIGNING_PUBLIC_KEY(spub_s);
    if (!epub_s.IsNull()) sb.add_ENCRYPTION_PUBLIC_KEY(epub_s);
    sb.add_SOURCE_STANDARD(std_s);
    auto subj_off = sb.Finish();

    auto ver_s = fbb.CreateString("3.0");
    auto prof_s = fbb.CreateString("sdn-vcf-v1.196.0");
    auto csha_s = fbb.CreateString(card_sha_hex);
    VCFConformanceBuilder cb(fbb);
    cb.add_VERSION(ver_s);
    cb.add_PROFILE(prof_s);
    cb.add_LINE_ENDING(vcfLineEnding::CRLF);
    cb.add_FOLD_OCTET_WIDTH(74);
    cb.add_BYTE_LENGTH(static_cast<uint32_t>(card_text.size()));
    cb.add_UNFOLDED_BYTE_LENGTH(unfolded_bytes);
    cb.add_BYTE_BUDGET(byte_budget);
    cb.add_WITHIN_BYTE_BUDGET(within_budget);
    cb.add_CARD_SHA256(csha_s);
    cb.add_PROPERTY_COUNT(static_cast<uint32_t>(unfolded_lines.size()));
    cb.add_CARRIES_VERIFICATION_CHAIN(carries_chain);
    auto conf_off = cb.Finish();

    auto card_id_s = fbb.CreateString(epm_cid);
    auto card_s = fbb.CreateString(card_text);
    auto media_s = fbb.CreateString("text/vcard;charset=utf-8");
    auto aliases_vec = fbb.CreateVector(alias_offs);
    auto prod_s = fbb.CreateString("org.spacedatanetwork.mobile.sdncore");
    auto pver_s = fbb.CreateString("1.0.0");

    VCFBuilder vb(fbb);
    vb.add_CARD_ID(card_id_s);
    vb.add_FORM(form == SDN_VCF_FORM_COMPACT ? vcfCardForm::COMPACT : vcfCardForm::FULL);
    vb.add_CARD(card_s);
    vb.add_MEDIA_TYPE(media_s);
    vb.add_SUBJECT(subj_off);
    vb.add_ALIASES(aliases_vec);
    vb.add_PHOTO_POLICY(vcfPhotoPolicy::ABSENT);
    vb.add_CONFORMANCE(conf_off);
    vb.add_PRODUCER_ID(prod_s);
    vb.add_PRODUCER_VERSION(pver_s);
    FinishSizePrefixedVCFBuffer(fbb, vb.Finish());
    return sdn::core::copy_to_buffer(fbb.GetBufferPointer(), fbb.GetSize(), out_vcf_frame);
  }
  return SDN_OK;
}

sdn_status_t sdn_vcf_parse_vcard(
    const char *vcard_text,
    size_t vcard_len,
    sdn_vcf_parsed_t *out_parsed) {
  if (!vcard_text || vcard_len == 0 || !out_parsed) return SDN_ERR_INVALID_ARG;
  std::memset(out_parsed, 0, sizeof(*out_parsed));

  const std::string raw(vcard_text, vcard_len);
  uint8_t sha[32];
  sdn::core::sha256_raw(reinterpret_cast<const uint8_t *>(raw.data()), raw.size(), sha);
  sdn::core::copy_cstr(out_parsed->card_sha256_hex, sizeof(out_parsed->card_sha256_hex), sdn::core::to_hex_lower(sha, 32));
  out_parsed->byte_length = static_cast<uint32_t>(raw.size());
  out_parsed->within_byte_budget = true;

  const std::string unfolded = sdn::core::unfold_vcard(raw);
  bool saw_begin = false, saw_end = false;
  bool has_sign = false, has_encrypt = false, has_sig = false;

  size_t pos = 0;
  while (pos < unfolded.size()) {
    size_t eol = unfolded.find('\n', pos);
    if (eol == std::string::npos) eol = unfolded.size();
    std::string line = unfolded.substr(pos, eol - pos);
    pos = (eol < unfolded.size()) ? eol + 1 : unfolded.size();
    if (!line.empty() && line.back() == '\r') line.pop_back();
    line = sdn::core::trim(line);
    if (line.empty()) continue;

    if (line == "BEGIN:VCARD") { saw_begin = true; continue; }
    if (line == "END:VCARD") { saw_end = true; continue; }

    size_t colon = line.find(':');
    if (colon == std::string::npos) continue;
    const std::string lhs = line.substr(0, colon);
    const std::string val = line.substr(colon + 1);
    size_t semi = lhs.find(';');
    std::string name = lhs.substr(0, semi);
    for (char &c : name) c = static_cast<char>(std::toupper(static_cast<unsigned char>(c)));

    if (name == "FN") {
      sdn::core::copy_cstr(out_parsed->fn, sizeof(out_parsed->fn), sdn::core::unescape_vcard_text(val));
    } else if (name == "ORG") {
      sdn::core::copy_cstr(out_parsed->org, sizeof(out_parsed->org), sdn::core::unescape_vcard_text(val));
    } else if (name == "TEL") {
      sdn::core::copy_cstr(out_parsed->tel, sizeof(out_parsed->tel), sdn::core::unescape_vcard_text(val));
    } else if (name == "URL") {
      sdn::core::copy_cstr(out_parsed->universal_link, sizeof(out_parsed->universal_link), sdn::core::trim(val));
    } else if (name == "EMAIL") {
      const std::string addr = sdn::core::unescape_vcard_text(val);
      const std::string lower = sdn::core::to_lower(addr);
      auto ends_with = [](const std::string &s, const std::string &sfx) {
        return s.size() > sfx.size() && s.compare(s.size() - sfx.size(), sfx.size(), sfx) == 0;
      };
      if (ends_with(lower, "@sign.spacedatanetwork.org")) {
        const std::string local = addr.substr(0, addr.size() - std::strlen("@sign.spacedatanetwork.org"));
        std::vector<uint8_t> bytes;
        if (sdn::core::from_base64url(local, bytes) && !bytes.empty()) {
          sdn::core::copy_cstr(
              out_parsed->sign_pubkey_hex,
              sizeof(out_parsed->sign_pubkey_hex),
              sdn::core::to_hex_lower(bytes.data(), bytes.size()));
          has_sign = true;
        }
      } else if (ends_with(lower, "@encrypt.spacedatanetwork.org")) {
        const std::string local = addr.substr(0, addr.size() - std::strlen("@encrypt.spacedatanetwork.org"));
        std::vector<uint8_t> bytes;
        if (sdn::core::from_base64url(local, bytes) && !bytes.empty()) {
          sdn::core::copy_cstr(
              out_parsed->encrypt_pubkey_hex,
              sizeof(out_parsed->encrypt_pubkey_hex),
              sdn::core::to_hex_lower(bytes.data(), bytes.size()));
          has_encrypt = true;
        }
      } else if (ends_with(lower, "@epmsig.spacedatanetwork.org")) {
        const std::string local = addr.substr(0, addr.size() - std::strlen("@epmsig.spacedatanetwork.org"));
        std::vector<uint8_t> bytes;
        if (sdn::core::from_base64url(local, bytes) && !bytes.empty()) {
          sdn::core::copy_cstr(
              out_parsed->epm_sig_hex,
              sizeof(out_parsed->epm_sig_hex),
              sdn::core::to_hex_lower(bytes.data(), bytes.size()));
          has_sig = true;
        }
      } else if (ends_with(lower, "@epmts.spacedatanetwork.org")) {
        const std::string local = addr.substr(0, addr.size() - std::strlen("@epmts.spacedatanetwork.org"));
        out_parsed->epm_ts = std::strtoll(local.c_str(), nullptr, 10);
      } else if (ends_with(lower, "@epmcid.spacedatanetwork.org")) {
        const std::string local = addr.substr(0, addr.size() - std::strlen("@epmcid.spacedatanetwork.org"));
        sdn::core::copy_cstr(out_parsed->epm_cid, sizeof(out_parsed->epm_cid), local);
      } else if (out_parsed->email[0] == '\0') {
        sdn::core::copy_cstr(out_parsed->email, sizeof(out_parsed->email), addr);
      }
    }
  }

  if (!saw_begin || !saw_end) return SDN_ERR_MALFORMED_BUFFER;
  out_parsed->carries_verification_chain = has_sign && has_encrypt && has_sig;
  return SDN_OK;
}

sdn_status_t sdn_identity_wallet_pass(
    const uint8_t *epm_frame,
    size_t epm_len,
    uint8_t trust_tier,
    sdn_wallet_pass_t *out_pass) {
  if (!epm_frame || !out_pass) return SDN_ERR_INVALID_ARG;
  std::memset(out_pass, 0, sizeof(*out_pass));

  const auto kind = sdn::core::detect_sds_frame(epm_frame, epm_len, "$EPM");
  if (kind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
  flatbuffers::Verifier v(epm_frame, epm_len);
  const sdn::sds::EPM *epm = nullptr;
  if (kind == sdn::core::FrameKind::SizePrefixed) {
    if (!sdn::sds::VerifySizePrefixedEPMBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
    epm = sdn::sds::GetSizePrefixedEPM(epm_frame);
  } else {
    if (!sdn::sds::VerifyEPMBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
    epm = sdn::sds::GetEPM(epm_frame);
  }

  const std::string cid = sdn::core::compute_cidv1_raw_sha256(epm_frame, epm_len);
  uint8_t digest[32];
  sdn::core::sha256_raw(epm_frame, epm_len, digest);

  char fp[24];
  std::snprintf(
      fp,
      sizeof(fp),
      "%02X%02X-%02X%02X-%02X%02X-%02X%02X",
      digest[0], digest[1], digest[2], digest[3], digest[4], digest[5], digest[6], digest[7]);

  sdn::core::copy_cstr(out_pass->callsign, sizeof(out_pass->callsign), sdn::core::str_or(epm->DN()));
  sdn::core::copy_cstr(out_pass->organization, sizeof(out_pass->organization), sdn::core::str_or(epm->LEGAL_NAME()));
  sdn::core::copy_cstr(out_pass->trust_fingerprint, sizeof(out_pass->trust_fingerprint), fp);
  sdn::core::copy_cstr(out_pass->epm_cid, sizeof(out_pass->epm_cid), cid);
  sdn::core::copy_cstr(out_pass->qr_uri, sizeof(out_pass->qr_uri), "https://spaceaware.io/id#" + cid);
  out_pass->trust_tier = trust_tier;
  return SDN_OK;
}

/* ============================================================================
 * NFC Forum NDEF Message: Record 1 = Well-Known URI (https://spaceaware.io/id#<cid>)
 *                         Record 2 = External org.spacedatanetwork:id Binary TLV
 * ============================================================================ */

sdn_status_t sdn_nfc_ndef_encode(
    const sdn_nfc_handshake_t *hs,
    sdn_buffer_t *out_ndef_bytes) {
  if (!hs || !out_ndef_bytes || hs->epm_cid[0] == '\0') return SDN_ERR_INVALID_ARG;

  std::vector<uint8_t> ndef;
  ndef.reserve(256);

  // Record 1: MB=1, ME=0, CF=0, SR=1, IL=0, TNF=0x01 (Well-Known) -> flags 0x91
  const std::string uri_suffix = std::string("spaceaware.io/id#") + hs->epm_cid;
  const size_t r1_payload_len = 1 + uri_suffix.size();
  if (r1_payload_len > 255) return SDN_ERR_INVALID_ARG;
  ndef.push_back(0x91);
  ndef.push_back(0x01);  // type length "U"
  ndef.push_back(static_cast<uint8_t>(r1_payload_len));
  ndef.push_back('U');
  ndef.push_back(0x04);  // NFC Forum URI prefix 0x04 = "https://"
  ndef.insert(ndef.end(), uri_suffix.begin(), uri_suffix.end());

  // Record 2: MB=0, ME=1, CF=0, SR=1, IL=0, TNF=0x04 (External) -> flags 0x54
  static constexpr const char kExtType[] = "org.spacedatanetwork:id";
  const size_t ext_type_len = sizeof(kExtType) - 1;
  std::vector<uint8_t> tlv;
  const size_t cid_len = std::strlen(hs->epm_cid);
  auto push_tlv = [&](uint8_t tag, const uint8_t *ptr, size_t len) {
    tlv.push_back(tag);
    tlv.push_back(static_cast<uint8_t>(len));
    tlv.insert(tlv.end(), ptr, ptr + len);
  };
  push_tlv(0x01, reinterpret_cast<const uint8_t *>(hs->epm_cid), cid_len);
  push_tlv(0x02, hs->epm_fingerprint, 16);
  push_tlv(0x03, hs->ephemeral_x25519_pub, 32);
  push_tlv(0x04, hs->invite_nonce, 16);
  push_tlv(0x05, hs->mlkem_commitment, 16);
  if (tlv.size() > 255) return SDN_ERR_INVALID_ARG;

  ndef.push_back(0x54);
  ndef.push_back(static_cast<uint8_t>(ext_type_len));
  ndef.push_back(static_cast<uint8_t>(tlv.size()));
  ndef.insert(ndef.end(), kExtType, kExtType + ext_type_len);
  ndef.insert(ndef.end(), tlv.begin(), tlv.end());

  return sdn::core::copy_to_buffer(ndef, out_ndef_bytes);
}

sdn_status_t sdn_nfc_ndef_decode(
    const uint8_t *ndef_bytes,
    size_t ndef_len,
    sdn_nfc_handshake_t *out_hs) {
  if (!ndef_bytes || ndef_len < 6 || !out_hs) return SDN_ERR_INVALID_ARG;
  std::memset(out_hs, 0, sizeof(*out_hs));

  size_t off = 0;
  bool found_ext = false;
  while (off < ndef_len) {
    if (off + 3 > ndef_len) return SDN_ERR_MALFORMED_BUFFER;
    const uint8_t flags = ndef_bytes[off++];
    const bool sr = (flags & 0x10) != 0;
    const bool il = (flags & 0x08) != 0;
    const bool me = (flags & 0x40) != 0;
    const uint8_t tnf = flags & 0x07;
    const uint8_t type_len = ndef_bytes[off++];
    uint32_t payload_len = 0;
    if (sr) {
      if (off >= ndef_len) return SDN_ERR_MALFORMED_BUFFER;
      payload_len = ndef_bytes[off++];
    } else {
      if (off + 4 > ndef_len) return SDN_ERR_MALFORMED_BUFFER;
      payload_len = (static_cast<uint32_t>(ndef_bytes[off]) << 24) |
                    (static_cast<uint32_t>(ndef_bytes[off + 1]) << 16) |
                    (static_cast<uint32_t>(ndef_bytes[off + 2]) << 8) |
                    static_cast<uint32_t>(ndef_bytes[off + 3]);
      off += 4;
    }
    uint8_t id_len = 0;
    if (il) {
      if (off >= ndef_len) return SDN_ERR_MALFORMED_BUFFER;
      id_len = ndef_bytes[off++];
    }
    if (off + type_len + id_len + payload_len > ndef_len) return SDN_ERR_MALFORMED_BUFFER;
    const std::string rtype(reinterpret_cast<const char *>(ndef_bytes + off), type_len);
    off += type_len + id_len;
    const uint8_t *payload = ndef_bytes + off;
    off += payload_len;

    if (tnf == 0x04 && rtype == "org.spacedatanetwork:id") {
      size_t p = 0;
      while (p + 2 <= payload_len) {
        const uint8_t tag = payload[p++];
        const uint8_t l = payload[p++];
        if (p + l > payload_len) return SDN_ERR_MALFORMED_BUFFER;
        switch (tag) {
          case 0x01:
            sdn::core::copy_cstr(
                out_hs->epm_cid,
                sizeof(out_hs->epm_cid),
                std::string(reinterpret_cast<const char *>(payload + p), l));
            break;
          case 0x02:
            if (l == 16) std::memcpy(out_hs->epm_fingerprint, payload + p, 16);
            break;
          case 0x03:
            if (l == 32) std::memcpy(out_hs->ephemeral_x25519_pub, payload + p, 32);
            break;
          case 0x04:
            if (l == 16) std::memcpy(out_hs->invite_nonce, payload + p, 16);
            break;
          case 0x05:
            if (l == 16) std::memcpy(out_hs->mlkem_commitment, payload + p, 16);
            break;
          default:
            break;
        }
        p += l;
      }
      found_ext = true;
    }
    if (me) break;
  }
  return found_ext && out_hs->epm_cid[0] != '\0' ? SDN_OK : SDN_ERR_MALFORMED_BUFFER;
}

/* ============================================================================
 * $ABA Address Book Attestation
 * ============================================================================ */

sdn_status_t sdn_aba_build_signed(
    const char *entry_id,
    const char *node_peer_id,
    const uint8_t *epm_frame,
    size_t epm_len,
    bool is_public,
    uint64_t created_at_ms,
    uint64_t updated_at_ms,
    bool deleted,
    const char *note,
    const uint8_t signer_ed25519_seed[32],
    sdn_buffer_t *out_aba_frame) {
  if (!entry_id || !node_peer_id || !epm_frame || epm_len == 0 || !signer_ed25519_seed || !out_aba_frame) {
    return SDN_ERR_INVALID_ARG;
  }
  uint8_t profile_sha[32];
  sdn::core::sha256_raw(epm_frame, epm_len, profile_sha);

  uint8_t pub[32];
  sdn::core::ed25519_public_key_raw(signer_ed25519_seed, pub);

  const uint8_t vis = is_public ? static_cast<uint8_t>(sdn::sds::abaDisclosure::PUBLIC)
                                : static_cast<uint8_t>(sdn::sds::abaDisclosure::PRIVATE);
  const std::string note_str = note ? note : "";

  uint8_t digest[32];
  sdn::core::compute_aba_signing_digest(
      entry_id, node_peer_id, pub, 32, "ed25519", profile_sha, vis,
      created_at_ms, updated_at_ms, deleted, note_str, digest);

  uint8_t sig[64];
  sdn::core::ed25519_sign_raw(signer_ed25519_seed, digest, sizeof(digest), sig);

  using namespace sdn::sds;
  flatbuffers::FlatBufferBuilder fbb(512 + epm_len);
  auto eid_o = fbb.CreateString(entry_id);
  auto pid_o = fbb.CreateString(node_peer_id);
  auto pk_o = fbb.CreateVector(pub, 32);
  auto alg_o = fbb.CreateString("ed25519");
  auto prof_o = fbb.CreateVector(epm_frame, epm_len);
  auto sha_o = fbb.CreateVector(profile_sha, 32);
  auto note_o = note_str.empty() ? 0 : fbb.CreateString(note_str);
  auto sig_o = fbb.CreateVector(sig, 64);

  ABABuilder ab(fbb);
  ab.add_ENTRY_ID(eid_o);
  ab.add_NODE_PEER_ID(pid_o);
  ab.add_PUBLIC_KEY(pk_o);
  ab.add_SIGNATURE_ALGORITHM(alg_o);
  ab.add_PROFILE_BYTES(prof_o);
  ab.add_PROFILE_SHA256(sha_o);
  ab.add_VISIBILITY(is_public ? abaDisclosure::PUBLIC : abaDisclosure::PRIVATE);
  ab.add_CREATED_AT(created_at_ms);
  ab.add_UPDATED_AT(updated_at_ms);
  ab.add_DELETED(deleted);
  if (!note_o.IsNull()) ab.add_NOTE(note_o);
  ab.add_SIGNATURE(sig_o);

  FinishSizePrefixedABABuffer(fbb, ab.Finish());
  return sdn::core::copy_to_buffer(fbb.GetBufferPointer(), fbb.GetSize(), out_aba_frame);
}

sdn_status_t sdn_aba_verify(
    const uint8_t *aba_frame,
    size_t aba_len,
    bool *out_digest_ok,
    bool *out_signature_ok) {
  if (!aba_frame || !out_digest_ok || !out_signature_ok) return SDN_ERR_INVALID_ARG;
  *out_digest_ok = false;
  *out_signature_ok = false;

  const auto kind = sdn::core::detect_sds_frame(aba_frame, aba_len, "$ABA");
  if (kind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
  flatbuffers::Verifier v(aba_frame, aba_len);
  const sdn::sds::ABA *rec = nullptr;
  if (kind == sdn::core::FrameKind::SizePrefixed) {
    if (!sdn::sds::VerifySizePrefixedABABuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
    rec = sdn::sds::GetSizePrefixedABA(aba_frame);
  } else {
    if (!sdn::sds::VerifyABABuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
    rec = sdn::sds::GetABA(aba_frame);
  }
  if (!rec->PROFILE_BYTES() || !rec->PROFILE_SHA256() || rec->PROFILE_SHA256()->size() != 32 ||
      !rec->PUBLIC_KEY() || !rec->SIGNATURE()) {
    return SDN_ERR_MALFORMED_BUFFER;
  }

  uint8_t calc_sha[32];
  sdn::core::sha256_raw(rec->PROFILE_BYTES()->data(), rec->PROFILE_BYTES()->size(), calc_sha);
  *out_digest_ok = (std::memcmp(calc_sha, rec->PROFILE_SHA256()->data(), 32) == 0);

  if (sdn::core::to_lower(sdn::core::str_or(rec->SIGNATURE_ALGORITHM())) == "ed25519" &&
      rec->PUBLIC_KEY()->size() == 32 && rec->SIGNATURE()->size() == 64) {
    uint8_t digest[32];
    sdn::core::compute_aba_signing_digest(
        sdn::core::str_or(rec->ENTRY_ID()),
        sdn::core::str_or(rec->NODE_PEER_ID()),
        rec->PUBLIC_KEY()->data(),
        rec->PUBLIC_KEY()->size(),
        sdn::core::str_or(rec->SIGNATURE_ALGORITHM()),
        rec->PROFILE_SHA256()->data(),
        static_cast<uint8_t>(rec->VISIBILITY()),
        rec->CREATED_AT(),
        rec->UPDATED_AT(),
        rec->DELETED(),
        sdn::core::str_or(rec->NOTE()),
        digest);
    *out_signature_ok = sdn::core::ed25519_verify_raw(
        rec->PUBLIC_KEY()->data(), digest, sizeof(digest), rec->SIGNATURE()->data());
  }
  return (*out_digest_ok && *out_signature_ok) ? SDN_OK : SDN_ERR_CRYPTO_AUTH_FAILED;
}

/* ============================================================================
 * One-Tap Signed Console Login Challenge Response
 * ============================================================================ */

sdn_status_t sdn_console_login_sign(
    const char *origin,
    const uint8_t challenge_nonce[32],
    const char *device_id,
    const char *dva_cid,
    uint64_t signed_at_ms,
    const uint8_t device_ed25519_seed[32],
    sdn_console_login_response_t *out_resp) {
  if (!origin || !challenge_nonce || !device_id || !dva_cid || !device_ed25519_seed || !out_resp) {
    return SDN_ERR_INVALID_ARG;
  }
  std::memset(out_resp, 0, sizeof(*out_resp));
  sdn::core::copy_cstr(out_resp->origin, sizeof(out_resp->origin), origin);
  sdn::core::copy_cstr(out_resp->device_id, sizeof(out_resp->device_id), device_id);
  sdn::core::copy_cstr(out_resp->dva_cid, sizeof(out_resp->dva_cid), dva_cid);
  std::memcpy(out_resp->challenge_nonce, challenge_nonce, 32);
  out_resp->signed_at_ms = signed_at_ms;
  sdn::core::ed25519_public_key_raw(device_ed25519_seed, out_resp->device_pubkey);

  uint8_t digest[32];
  sdn::core::compute_console_login_digest(origin, challenge_nonce, device_id, dva_cid, signed_at_ms, digest);
  sdn::core::ed25519_sign_raw(device_ed25519_seed, digest, sizeof(digest), out_resp->signature);
  return SDN_OK;
}

bool sdn_console_login_verify(
    const sdn_console_login_response_t *resp,
    const char *expected_origin,
    const uint8_t expected_nonce[32],
    uint64_t now_unix_ms,
    uint64_t max_age_ms) {
  if (!resp || !expected_origin || !expected_nonce) return false;
  if (std::strcmp(resp->origin, expected_origin) != 0) return false;
  if (std::memcmp(resp->challenge_nonce, expected_nonce, 32) != 0) return false;
  if (now_unix_ms > 0 && max_age_ms > 0) {
    if (now_unix_ms + 30000ULL < resp->signed_at_ms) return false;
    if (now_unix_ms > resp->signed_at_ms + max_age_ms) return false;
  }
  uint8_t digest[32];
  sdn::core::compute_console_login_digest(
      resp->origin, resp->challenge_nonce, resp->device_id, resp->dva_cid, resp->signed_at_ms, digest);
  return sdn::core::ed25519_verify_raw(resp->device_pubkey, digest, sizeof(digest), resp->signature);
}

}  // extern "C"
