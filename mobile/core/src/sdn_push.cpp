#include "sdn_core_internal.hpp"
#include "sds_mobile_generated.h"

#include <cstring>
#include <string>
#include <vector>

namespace sdn::core {
namespace {

using namespace sdn::sds;

std::string str_or(const flatbuffers::String *s) {
  return s ? std::string(s->c_str(), s->size()) : std::string();
}

std::vector<uint8_t> build_aad_enc_bytes(
    const uint8_t nonce_12[12],
    const std::string &context,
    uint64_t timestamp_ms) {
  flatbuffers::FlatBufferBuilder fbb(256);
  std::vector<uint8_t> ephem(32, 0);
  auto ep_off = fbb.CreateVector(ephem);
  auto ns_off = fbb.CreateVector(nonce_12, 12);
  auto ctx_off = fbb.CreateString(context);
  ENCBuilder eb(fbb);
  eb.add_VERSION(1);
  eb.add_KEY_EXCHANGE(KeyExchange::X25519_MLKEM768);
  eb.add_SYMMETRIC(SymmetricAlgo::AES_256_GCM);
  eb.add_KEY_DERIVATION(KDF::HKDF_SHA256);
  eb.add_EPHEMERAL_PUBLIC_KEY(ep_off);
  eb.add_NONCE_START(ns_off);
  eb.add_CONTEXT(ctx_off);
  eb.add_TIMESTAMP(timestamp_ms);
  FinishENCBuffer(fbb, eb.Finish());
  return std::vector<uint8_t>(fbb.GetBufferPointer(), fbb.GetBufferPointer() + fbb.GetSize());
}

std::vector<uint8_t> reconstruct_aad_from_enc(const ENC *enc) {
  flatbuffers::FlatBufferBuilder fbb(256);
  auto ep_off = fbb.CreateVector(
      enc->EPHEMERAL_PUBLIC_KEY() ? enc->EPHEMERAL_PUBLIC_KEY()->data() : nullptr,
      enc->EPHEMERAL_PUBLIC_KEY() ? enc->EPHEMERAL_PUBLIC_KEY()->size() : 0);
  auto ns_off = fbb.CreateVector(
      enc->NONCE_START() ? enc->NONCE_START()->data() : nullptr,
      enc->NONCE_START() ? enc->NONCE_START()->size() : 0);
  auto ctx_off = fbb.CreateString(str_or(enc->CONTEXT()));
  ENCBuilder eb(fbb);
  eb.add_VERSION(enc->VERSION());
  eb.add_KEY_EXCHANGE(enc->KEY_EXCHANGE());
  eb.add_SYMMETRIC(enc->SYMMETRIC());
  eb.add_KEY_DERIVATION(enc->KEY_DERIVATION());
  eb.add_EPHEMERAL_PUBLIC_KEY(ep_off);
  eb.add_NONCE_START(ns_off);
  eb.add_CONTEXT(ctx_off);
  eb.add_TIMESTAMP(enc->TIMESTAMP());
  FinishENCBuffer(fbb, eb.Finish());
  return std::vector<uint8_t>(fbb.GetBufferPointer(), fbb.GetBufferPointer() + fbb.GetSize());
}

const char *ord_kind_label(ordKind k) {
  switch (k) {
    case ordKind::SCENARIO_PATCH: return "Scenario Patch";
    case ordKind::MANEUVER_BURN: return "Maneuver Burn";
    case ordKind::SENSOR_TASK: return "Sensor Tasking";
    case ordKind::RF_EW_ACTION: return "RF/EW Action";
    case ordKind::WEAPON_ENGAGE: return "Engagement Order";
    case ordKind::CYBER_ACTION: return "TT&C/Cyber Event";
    case ordKind::EXERCISE_INJECT: return "Exercise Inject";
    case ordKind::CLOCK_CONTROL: return "Clock Authority";
    case ordKind::TURN_COMMIT: return "Turn Commit";
    case ordKind::TURN_REVEAL: return "Turn Reveal";
    case ordKind::CANCEL_ORDER: return "Cancel Order";
    default: return "Operational Order";
  }
}

}  // namespace
}  // namespace sdn::core

extern "C" {

sdn_status_t sdn_push_encrypt_cht(
    const char *message_id,
    const char *room_id,
    const char *author_pubkey_hex,
    const char *text,
    uint64_t key_epoch,
    uint64_t lamport_clock,
    uint64_t created_at_ms,
    const uint8_t content_key[32],
    const uint8_t nonce_12[12],
    sdn_buffer_t *out_encrypted_cht_frame) {
  if (!message_id || !room_id || !author_pubkey_hex || !text || !content_key || !nonce_12 || !out_encrypted_cht_frame) {
    return SDN_ERR_INVALID_ARG;
  }
  using namespace sdn::sds;

  // Serialize inner plaintext $CHT carrying CHTBody
  flatbuffers::FlatBufferBuilder inner_fbb(512);
  auto txt_off = inner_fbb.CreateString(text);
  CHTBodyBuilder bb(inner_fbb);
  bb.add_TEXT(txt_off);
  auto body_off = bb.Finish();
  auto mid_i = inner_fbb.CreateString(message_id);
  auto rid_i = inner_fbb.CreateString(room_id);
  auto auth_i = inner_fbb.CreateString(author_pubkey_hex);
  CHTBuilder icb(inner_fbb);
  icb.add_MESSAGE_ID(mid_i);
  icb.add_ROOM_ID(rid_i);
  icb.add_AUTHOR_PUBKEY(auth_i);
  icb.add_KIND(chtMessageKind::TEXT);
  icb.add_KEY_EPOCH(key_epoch);
  icb.add_LAMPORT_CLOCK(lamport_clock);
  icb.add_CREATED_AT(created_at_ms);
  icb.add_BODY(body_off);
  FinishSizePrefixedCHTBuffer(inner_fbb, icb.Finish());

  const std::string ctx = std::string("sdn/push/cht/") + room_id;
  const auto aad = sdn::core::build_aad_enc_bytes(nonce_12, ctx, created_at_ms);

  std::vector<uint8_t> ct_plus_tag;
  if (!sdn::core::aes256_gcm_encrypt(
          content_key,
          nonce_12,
          aad.data(),
          aad.size(),
          inner_fbb.GetBufferPointer(),
          inner_fbb.GetSize(),
          ct_plus_tag)) {
    return SDN_ERR_INTERNAL;
  }

  // Outer zero-knowledge $CHT carries NO plaintext BODY; only ENCRYPTION_HEADER + CIPHERTEXT
  flatbuffers::FlatBufferBuilder fbb(1024 + ct_plus_tag.size());
  std::vector<uint8_t> ephem(32, 0);
  auto ep_off = fbb.CreateVector(ephem);
  auto ns_off = fbb.CreateVector(nonce_12, 12);
  auto ctx_off = fbb.CreateString(ctx);
  auto tag_off = fbb.CreateVector(ct_plus_tag.data() + ct_plus_tag.size() - 16, 16);
  ENCBuilder eb(fbb);
  eb.add_VERSION(1);
  eb.add_KEY_EXCHANGE(KeyExchange::X25519_MLKEM768);
  eb.add_SYMMETRIC(SymmetricAlgo::AES_256_GCM);
  eb.add_KEY_DERIVATION(KDF::HKDF_SHA256);
  eb.add_EPHEMERAL_PUBLIC_KEY(ep_off);
  eb.add_NONCE_START(ns_off);
  eb.add_CONTEXT(ctx_off);
  eb.add_TIMESTAMP(created_at_ms);
  eb.add_AUTH_TAG(tag_off);
  auto enc_off = eb.Finish();

  auto mid_o = fbb.CreateString(message_id);
  auto rid_o = fbb.CreateString(room_id);
  auto auth_o = fbb.CreateString(author_pubkey_hex);
  auto ct_off = fbb.CreateVector(ct_plus_tag);

  CHTBuilder cb(fbb);
  cb.add_MESSAGE_ID(mid_o);
  cb.add_ROOM_ID(rid_o);
  cb.add_AUTHOR_PUBKEY(auth_o);
  cb.add_KIND(chtMessageKind::TEXT);
  cb.add_KEY_EPOCH(key_epoch);
  cb.add_LAMPORT_CLOCK(lamport_clock);
  cb.add_CREATED_AT(created_at_ms);
  cb.add_ENCRYPTION_HEADER(enc_off);
  cb.add_CIPHERTEXT(ct_off);
  FinishSizePrefixedCHTBuffer(fbb, cb.Finish());
  return sdn::core::copy_to_buffer(fbb.GetBufferPointer(), fbb.GetSize(), out_encrypted_cht_frame);
}

sdn_status_t sdn_push_encrypt_ord(
    const char *order_id,
    const char *session_id,
    const char *room_id,
    const char *issuer_pubkey_hex,
    const char *target_entity_id,
    const char *note,
    int8_t ord_kind_val,
    uint64_t key_epoch,
    uint64_t lamport_clock,
    uint64_t created_at_ms,
    const uint8_t content_key[32],
    const uint8_t nonce_12[12],
    sdn_buffer_t *out_encrypted_ord_frame) {
  if (!order_id || !session_id || !room_id || !issuer_pubkey_hex || !content_key || !nonce_12 ||
      !out_encrypted_ord_frame) {
    return SDN_ERR_INVALID_ARG;
  }
  using namespace sdn::sds;

  flatbuffers::FlatBufferBuilder inner_fbb(512);
  auto tgt_off = (target_entity_id && target_entity_id[0]) ? inner_fbb.CreateString(target_entity_id) : 0;
  auto note_off = (note && note[0]) ? inner_fbb.CreateString(note) : 0;
  ORDPayloadBuilder pb(inner_fbb);
  if (!tgt_off.IsNull()) pb.add_TARGET_ENTITY_ID(tgt_off);
  if (!note_off.IsNull()) pb.add_NOTE(note_off);
  auto payload_off = pb.Finish();

  auto oid_i = inner_fbb.CreateString(order_id);
  auto sid_i = inner_fbb.CreateString(session_id);
  auto rid_i = inner_fbb.CreateString(room_id);
  auto iss_i = inner_fbb.CreateString(issuer_pubkey_hex);
  ORDBuilder iob(inner_fbb);
  iob.add_ORDER_ID(oid_i);
  iob.add_SESSION_ID(sid_i);
  iob.add_ROOM_ID(rid_i);
  iob.add_ISSUER_PUBKEY(iss_i);
  iob.add_KIND(static_cast<ordKind>(ord_kind_val));
  iob.add_KEY_EPOCH(key_epoch);
  iob.add_LAMPORT_CLOCK(lamport_clock);
  iob.add_CREATED_AT(created_at_ms);
  iob.add_PAYLOAD(payload_off);
  FinishSizePrefixedORDBuffer(inner_fbb, iob.Finish());

  const std::string ctx = std::string("sdn/push/ord/") + room_id;
  const auto aad = sdn::core::build_aad_enc_bytes(nonce_12, ctx, created_at_ms);

  std::vector<uint8_t> ct_plus_tag;
  if (!sdn::core::aes256_gcm_encrypt(
          content_key,
          nonce_12,
          aad.data(),
          aad.size(),
          inner_fbb.GetBufferPointer(),
          inner_fbb.GetSize(),
          ct_plus_tag)) {
    return SDN_ERR_INTERNAL;
  }

  flatbuffers::FlatBufferBuilder fbb(1024 + ct_plus_tag.size());
  std::vector<uint8_t> ephem(32, 0);
  auto ep_off = fbb.CreateVector(ephem);
  auto ns_off = fbb.CreateVector(nonce_12, 12);
  auto ctx_off = fbb.CreateString(ctx);
  auto tag_off = fbb.CreateVector(ct_plus_tag.data() + ct_plus_tag.size() - 16, 16);
  ENCBuilder eb(fbb);
  eb.add_VERSION(1);
  eb.add_KEY_EXCHANGE(KeyExchange::X25519_MLKEM768);
  eb.add_SYMMETRIC(SymmetricAlgo::AES_256_GCM);
  eb.add_KEY_DERIVATION(KDF::HKDF_SHA256);
  eb.add_EPHEMERAL_PUBLIC_KEY(ep_off);
  eb.add_NONCE_START(ns_off);
  eb.add_CONTEXT(ctx_off);
  eb.add_TIMESTAMP(created_at_ms);
  eb.add_AUTH_TAG(tag_off);
  auto enc_off = eb.Finish();

  auto oid_o = fbb.CreateString(order_id);
  auto sid_o = fbb.CreateString(session_id);
  auto rid_o = fbb.CreateString(room_id);
  auto iss_o = fbb.CreateString(issuer_pubkey_hex);
  auto ct_off = fbb.CreateVector(ct_plus_tag);

  ORDBuilder ob(fbb);
  ob.add_ORDER_ID(oid_o);
  ob.add_SESSION_ID(sid_o);
  ob.add_ROOM_ID(rid_o);
  ob.add_ISSUER_PUBKEY(iss_o);
  ob.add_KIND(static_cast<ordKind>(ord_kind_val));
  ob.add_KEY_EPOCH(key_epoch);
  ob.add_LAMPORT_CLOCK(lamport_clock);
  ob.add_CREATED_AT(created_at_ms);
  ob.add_ENCRYPTION_HEADER(enc_off);
  ob.add_CIPHERTEXT(ct_off);
  FinishSizePrefixedORDBuffer(fbb, ob.Finish());
  return sdn::core::copy_to_buffer(fbb.GetBufferPointer(), fbb.GetSize(), out_encrypted_ord_frame);
}

sdn_status_t sdn_push_decrypt(
    const uint8_t *encrypted_frame,
    size_t encrypted_len,
    const uint8_t content_key[32],
    sdn_push_preview_t *out_preview) {
  if (!encrypted_frame || !content_key || !out_preview) return SDN_ERR_INVALID_ARG;
  std::memset(out_preview, 0, sizeof(*out_preview));

  const auto cht_kind = sdn::core::detect_sds_frame(encrypted_frame, encrypted_len, "$CHT");
  if (cht_kind != sdn::core::FrameKind::Invalid) {
    flatbuffers::Verifier v(encrypted_frame, encrypted_len);
    const sdn::sds::CHT *rec = nullptr;
    if (cht_kind == sdn::core::FrameKind::SizePrefixed) {
      if (!sdn::sds::VerifySizePrefixedCHTBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
      rec = sdn::sds::GetSizePrefixedCHT(encrypted_frame);
    } else {
      if (!sdn::sds::VerifyCHTBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
      rec = sdn::sds::GetCHT(encrypted_frame);
    }
    const auto *enc = rec->ENCRYPTION_HEADER();
    const auto *ct = rec->CIPHERTEXT();
    if (!enc || !ct || ct->size() < 16 || !enc->NONCE_START() || enc->NONCE_START()->size() != 12) {
      return SDN_ERR_MALFORMED_BUFFER;
    }
    const auto aad = sdn::core::reconstruct_aad_from_enc(enc);
    std::vector<uint8_t> plain;
    if (!sdn::core::aes256_gcm_decrypt(
            content_key, enc->NONCE_START()->data(), aad.data(), aad.size(), ct->data(), ct->size(), plain)) {
      return SDN_ERR_CRYPTO_AUTH_FAILED;
    }
    const auto ikind = sdn::core::detect_sds_frame(plain.data(), plain.size(), "$CHT");
    if (ikind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
    flatbuffers::Verifier iv(plain.data(), plain.size());
    const sdn::sds::CHT *inner = nullptr;
    if (ikind == sdn::core::FrameKind::SizePrefixed) {
      if (!sdn::sds::VerifySizePrefixedCHTBuffer(iv)) return SDN_ERR_MALFORMED_BUFFER;
      inner = sdn::sds::GetSizePrefixedCHT(plain.data());
    } else {
      if (!sdn::sds::VerifyCHTBuffer(iv)) return SDN_ERR_MALFORMED_BUFFER;
      inner = sdn::sds::GetCHT(plain.data());
    }
    out_preview->kind = SDN_PUSH_KIND_CHT;
    sdn::core::copy_cstr(out_preview->id, sizeof(out_preview->id), sdn::core::str_or(inner->MESSAGE_ID()));
    sdn::core::copy_cstr(out_preview->room_id, sizeof(out_preview->room_id), sdn::core::str_or(inner->ROOM_ID()));
    sdn::core::copy_cstr(
        out_preview->sender_pubkey_hex,
        sizeof(out_preview->sender_pubkey_hex),
        sdn::core::str_or(inner->AUTHOR_PUBKEY()));
    sdn::core::copy_cstr(out_preview->title, sizeof(out_preview->title), "SDN Ops Chat");
    sdn::core::copy_cstr(
        out_preview->body,
        sizeof(out_preview->body),
        inner->BODY() ? sdn::core::str_or(inner->BODY()->TEXT()) : std::string());
    out_preview->key_epoch = rec->KEY_EPOCH();
    out_preview->timestamp_ms = inner->CREATED_AT();
    out_preview->urgent = false;
    return SDN_OK;
  }

  const auto ord_kind = sdn::core::detect_sds_frame(encrypted_frame, encrypted_len, "$ORD");
  if (ord_kind != sdn::core::FrameKind::Invalid) {
    flatbuffers::Verifier v(encrypted_frame, encrypted_len);
    const sdn::sds::ORD *rec = nullptr;
    if (ord_kind == sdn::core::FrameKind::SizePrefixed) {
      if (!sdn::sds::VerifySizePrefixedORDBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
      rec = sdn::sds::GetSizePrefixedORD(encrypted_frame);
    } else {
      if (!sdn::sds::VerifyORDBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
      rec = sdn::sds::GetORD(encrypted_frame);
    }
    const auto *enc = rec->ENCRYPTION_HEADER();
    const auto *ct = rec->CIPHERTEXT();
    if (!enc || !ct || ct->size() < 16 || !enc->NONCE_START() || enc->NONCE_START()->size() != 12) {
      return SDN_ERR_MALFORMED_BUFFER;
    }
    const auto aad = sdn::core::reconstruct_aad_from_enc(enc);
    std::vector<uint8_t> plain;
    if (!sdn::core::aes256_gcm_decrypt(
            content_key, enc->NONCE_START()->data(), aad.data(), aad.size(), ct->data(), ct->size(), plain)) {
      return SDN_ERR_CRYPTO_AUTH_FAILED;
    }
    const auto ikind = sdn::core::detect_sds_frame(plain.data(), plain.size(), "$ORD");
    if (ikind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
    flatbuffers::Verifier iv(plain.data(), plain.size());
    const sdn::sds::ORD *inner = nullptr;
    if (ikind == sdn::core::FrameKind::SizePrefixed) {
      if (!sdn::sds::VerifySizePrefixedORDBuffer(iv)) return SDN_ERR_MALFORMED_BUFFER;
      inner = sdn::sds::GetSizePrefixedORD(plain.data());
    } else {
      if (!sdn::sds::VerifyORDBuffer(iv)) return SDN_ERR_MALFORMED_BUFFER;
      inner = sdn::sds::GetORD(plain.data());
    }
    out_preview->kind = SDN_PUSH_KIND_ORD;
    sdn::core::copy_cstr(out_preview->id, sizeof(out_preview->id), sdn::core::str_or(inner->ORDER_ID()));
    sdn::core::copy_cstr(out_preview->room_id, sizeof(out_preview->room_id), sdn::core::str_or(inner->ROOM_ID()));
    sdn::core::copy_cstr(
        out_preview->sender_pubkey_hex,
        sizeof(out_preview->sender_pubkey_hex),
        sdn::core::str_or(inner->ISSUER_PUBKEY()));
    sdn::core::copy_cstr(
        out_preview->title, sizeof(out_preview->title), sdn::core::ord_kind_label(inner->KIND()));
    std::string preview_body;
    if (inner->PAYLOAD()) {
      const std::string tgt = sdn::core::str_or(inner->PAYLOAD()->TARGET_ENTITY_ID());
      const std::string note = sdn::core::str_or(inner->PAYLOAD()->NOTE());
      if (!tgt.empty()) preview_body += "[" + tgt + "] ";
      preview_body += note;
    }
    sdn::core::copy_cstr(out_preview->body, sizeof(out_preview->body), preview_body);
    out_preview->key_epoch = rec->KEY_EPOCH();
    out_preview->timestamp_ms = inner->CREATED_AT();
    out_preview->urgent =
        inner->KIND() == sdn::sds::ordKind::WEAPON_ENGAGE ||
        inner->KIND() == sdn::sds::ordKind::EXERCISE_INJECT ||
        inner->KIND() == sdn::sds::ordKind::MANEUVER_BURN;
    return SDN_OK;
  }

  return SDN_ERR_MALFORMED_BUFFER;
}

}  // extern "C"
