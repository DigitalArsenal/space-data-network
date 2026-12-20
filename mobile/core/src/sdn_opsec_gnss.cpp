#include "sdn_core_internal.hpp"
#include "sds_mobile_generated.h"

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <ctime>
#include <string>
#include <vector>

namespace sdn::core {
namespace {

using namespace sdn::sds;

constexpr double kPi = 3.14159265358979323846;
constexpr double kDeg2Rad = kPi / 180.0;
constexpr double kWgs84A = 6378137.0;
constexpr double kWgs84E2 = 0.0066943799901413165;

std::string format_iso8601_utc(int64_t unix_ms) {
  const std::time_t secs = static_cast<std::time_t>(unix_ms / 1000);
  int ms = static_cast<int>(unix_ms % 1000);
  if (ms < 0) ms += 1000;
  std::tm tm_utc{};
#if defined(_WIN32)
  gmtime_s(&tm_utc, &secs);
#else
  gmtime_r(&secs, &tm_utc);
#endif
  char buf[40];
  std::snprintf(
      buf,
      sizeof(buf),
      "%04d-%02d-%02dT%02d:%02d:%02d.%03dZ",
      tm_utc.tm_year + 1900,
      tm_utc.tm_mon + 1,
      tm_utc.tm_mday,
      tm_utc.tm_hour,
      tm_utc.tm_min,
      tm_utc.tm_sec,
      ms);
  return std::string(buf);
}

void geodetic_to_ecef_m(double lat_deg, double lon_deg, double hae_m, double out[3]) {
  const double lat = lat_deg * kDeg2Rad;
  const double lon = lon_deg * kDeg2Rad;
  const double sin_lat = std::sin(lat);
  const double cos_lat = std::cos(lat);
  const double N = kWgs84A / std::sqrt(1.0 - kWgs84E2 * sin_lat * sin_lat);
  out[0] = (N + hae_m) * cos_lat * std::cos(lon);
  out[1] = (N + hae_m) * cos_lat * std::sin(lon);
  out[2] = (N * (1.0 - kWgs84E2) + hae_m) * sin_lat;
}

double wrap_lon_deg(double lon) {
  double x = std::fmod(lon + 180.0, 360.0);
  if (x < 0.0) x += 360.0;
  return x - 180.0;
}

struct GatedCoords {
  double lat_deg;
  double lon_deg;
  double hae_m;
  double ce_m;
  double le_m;
  cotDisclosureMode disclosure_mode;
  uint8_t h3_resolution;
};

sdn_status_t apply_opsec_gate(const sdn_gnss_sample_t *sample, GatedCoords &out) {
  if (!sample) return SDN_ERR_INVALID_ARG;
  if (sample->opsec_mode == SDN_OPSEC_LOCAL_ONLY) {
    return SDN_ERR_OPSEC_LOCAL_ONLY;
  }
  if (sample->opsec_mode == SDN_OPSEC_EXACT_E2EE_COMPARTMENT && !sample->private_room_e2ee) {
    return SDN_ERR_OPSEC_E2EE_REQUIRED;
  }

  out.lat_deg = sample->lat_deg;
  out.lon_deg = sample->lon_deg;
  out.hae_m = sample->hae_m;
  out.ce_m = sample->ce_m > 0.0 ? sample->ce_m : 10.0;
  out.le_m = sample->le_m > 0.0 ? sample->le_m : 15.0;
  out.h3_resolution = sample->h3_resolution > 0 ? sample->h3_resolution : 5;

  switch (sample->opsec_mode) {
    case SDN_OPSEC_EXACT_E2EE_COMPARTMENT:
      out.disclosure_mode = cotDisclosureMode::EXACT;
      return SDN_OK;

    case SDN_OPSEC_H3_COARSENED: {
      // Exact match to sdn-js/src/ops/records.ts encodeOpsCOT quantization
      const int clamped_res = std::clamp<int>(out.h3_resolution, 0, 10);
      const double step_deg = std::max(0.01, 2.0 / std::pow(2.0, clamped_res));
      out.lat_deg = std::round(out.lat_deg / step_deg) * step_deg;
      out.lon_deg = std::round(out.lon_deg / step_deg) * step_deg;
      const double cell_ce = 0.5 * step_deg * 111320.0 * std::sqrt(2.0);
      out.ce_m = std::max(out.ce_m, cell_ce);
      out.disclosure_mode = cotDisclosureMode::H3_COARSENED;
      return SDN_OK;
    }

    case SDN_OPSEC_SYNTHETIC_OFFSET: {
      double dlat = sample->synthetic_offset_lat_deg;
      double dlon = sample->synthetic_offset_lon_deg;
      if (dlat == 0.0 && dlon == 0.0 && sample->session_offset_key && sample->session_offset_key_len > 0) {
        std::string msg = "SDN-SYNTHETIC-OFFSET-V1";
        msg.push_back('\0');
        if (sample->room_id) msg += sample->room_id;
        uint8_t mac[32];
        hmac_sha256(
            sample->session_offset_key,
            sample->session_offset_key_len,
            reinterpret_cast<const uint8_t *>(msg.data()),
            msg.size(),
            mac);
        const uint32_t u0 = (static_cast<uint32_t>(mac[0]) << 24) |
                            (static_cast<uint32_t>(mac[1]) << 16) |
                            (static_cast<uint32_t>(mac[2]) << 8) |
                            static_cast<uint32_t>(mac[3]);
        const uint32_t u1 = (static_cast<uint32_t>(mac[4]) << 24) |
                            (static_cast<uint32_t>(mac[5]) << 16) |
                            (static_cast<uint32_t>(mac[6]) << 8) |
                            static_cast<uint32_t>(mac[7]);
        // Deterministic offset in [-15, +15] deg latitude, [-30, +30] deg longitude
        dlat = (static_cast<double>(u0) / 4294967295.0) * 30.0 - 15.0;
        dlon = (static_cast<double>(u1) / 4294967295.0) * 60.0 - 30.0;
      }
      out.lat_deg = std::clamp(out.lat_deg + dlat, -90.0, 90.0);
      out.lon_deg = wrap_lon_deg(out.lon_deg + dlon);
      out.disclosure_mode = cotDisclosureMode::SYNTHETIC_OFFSET;
      return SDN_OK;
    }

    default:
      return SDN_ERR_OPSEC_LOCAL_ONLY;
  }
}

std::vector<uint8_t> build_inner_cot_bytes(const sdn_gnss_sample_t *sample, const GatedCoords &gc) {
  flatbuffers::FlatBufferBuilder fbb(512);
  auto pt_off = CreateCOTPoint(fbb, gc.lat_deg, gc.lon_deg, gc.hae_m, gc.ce_m, gc.le_m);
  flatbuffers::Offset<COTDetail> det_off = 0;
  if (sample->callsign && sample->callsign[0]) {
    auto cs_off = fbb.CreateString(sample->callsign);
    COTDetailBuilder db(fbb);
    db.add_CALLSIGN(cs_off);
    db.add_COURSE(sample->course_deg);
    db.add_SPEED(sample->speed_mps);
    det_off = db.Finish();
  }
  auto uid_off = fbb.CreateString(sample->uid ? sample->uid : "");
  auto type_off = fbb.CreateString((sample->cot_type && sample->cot_type[0]) ? sample->cot_type : "a-f-G-U-C");
  COTBuilder cb(fbb);
  cb.add_UID(uid_off);
  cb.add_TYPE(type_off);
  cb.add_HOW(COTHowType::M_G);
  cb.add_POINT(pt_off);
  if (!det_off.IsNull()) cb.add_DETAIL(det_off);
  FinishSizePrefixedCOTBuffer(fbb, cb.Finish());
  return std::vector<uint8_t>(fbb.GetBufferPointer(), fbb.GetBufferPointer() + fbb.GetSize());
}

}  // namespace
}  // namespace sdn::core

extern "C" {

sdn_status_t sdn_opsec_emit_cot(
    const sdn_gnss_sample_t *sample,
    sdn_buffer_t *out_cot_frame) {
  if (!sample || !out_cot_frame) return SDN_ERR_INVALID_ARG;
  sdn::core::GatedCoords gc{};
  sdn_status_t gate_rc = sdn::core::apply_opsec_gate(sample, gc);
  if (gate_rc != SDN_OK) return gate_rc;

  using namespace sdn::sds;
  const uint32_t ttl_ms = sample->ephemeral_ttl_ms > 0 ? sample->ephemeral_ttl_ms : 30000;
  const std::string time_iso = sample->timestamp_ms > 0 ? sdn::core::format_iso8601_utc(sample->timestamp_ms) : "";
  const std::string stale_iso =
      sample->timestamp_ms > 0 ? sdn::core::format_iso8601_utc(sample->timestamp_ms + ttl_ms) : "";

  const bool encrypt_inner =
      (sample->opsec_mode == SDN_OPSEC_EXACT_E2EE_COMPARTMENT) &&
      sample->e2ee_content_key != nullptr && sample->e2ee_content_key_len == 32;

  flatbuffers::FlatBufferBuilder fbb(1024);
  auto uid_off = fbb.CreateString(sample->uid ? sample->uid : "");
  auto type_off = fbb.CreateString((sample->cot_type && sample->cot_type[0]) ? sample->cot_type : "a-f-G-U-C");
  auto time_off = time_iso.empty() ? 0 : fbb.CreateString(time_iso);
  auto start_off = time_iso.empty() ? 0 : fbb.CreateString(time_iso);
  auto stale_off = stale_iso.empty() ? 0 : fbb.CreateString(stale_iso);
  auto room_off = fbb.CreateString(sample->room_id ? sample->room_id : "");
  auto author_off = fbb.CreateString(sample->author_pubkey_hex ? sample->author_pubkey_hex : "");
  auto dva_off = (sample->device_attestation_cid && sample->device_attestation_cid[0])
                     ? fbb.CreateString(sample->device_attestation_cid)
                     : 0;

  flatbuffers::Offset<COTPoint> pt_off = 0;
  flatbuffers::Offset<COTDetail> det_off = 0;
  flatbuffers::Offset<ENC> enc_off = 0;
  flatbuffers::Offset<flatbuffers::Vector<uint8_t>> ct_off = 0;

  if (encrypt_inner) {
    // Encrypt inner $COT (POINT + DETAIL) using AES-256-GCM with serialized $ENC header as AAD
    uint8_t nonce[12] = {};
    if (sample->e2ee_nonce_12) {
      std::memcpy(nonce, sample->e2ee_nonce_12, 12);
    } else {
      // Deterministic unique nonce from (content_key, room_id, uid, timestamp_ms)
      std::vector<uint8_t> seed;
      sdn::core::append_lp(seed, std::string(sample->room_id ? sample->room_id : ""));
      sdn::core::append_lp(seed, std::string(sample->uid ? sample->uid : ""));
      sdn::core::append_u64_be(seed, static_cast<uint64_t>(sample->timestamp_ms));
      uint8_t mac[32];
      sdn::core::hmac_sha256(sample->e2ee_content_key, 32, seed.data(), seed.size(), mac);
      std::memcpy(nonce, mac, 12);
    }

    const std::string ctx = std::string("sdn/cot/") + (sample->room_id ? sample->room_id : "");
    // Build standalone $ENC header bytes for AAD
    flatbuffers::FlatBufferBuilder enc_fbb(256);
    std::vector<uint8_t> ephem(32, 0);
    auto ep_off = enc_fbb.CreateVector(ephem);
    auto ns_off = enc_fbb.CreateVector(nonce, 12);
    auto ctx_off = enc_fbb.CreateString(ctx);
    ENCBuilder eb(enc_fbb);
    eb.add_VERSION(1);
    eb.add_KEY_EXCHANGE(KeyExchange::X25519_MLKEM768);
    eb.add_SYMMETRIC(SymmetricAlgo::AES_256_GCM);
    eb.add_KEY_DERIVATION(KDF::HKDF_SHA256);
    eb.add_EPHEMERAL_PUBLIC_KEY(ep_off);
    eb.add_NONCE_START(ns_off);
    eb.add_CONTEXT(ctx_off);
    eb.add_TIMESTAMP(static_cast<uint64_t>(sample->timestamp_ms));
    FinishENCBuffer(enc_fbb, eb.Finish());

    const auto inner_bytes = sdn::core::build_inner_cot_bytes(sample, gc);
    std::vector<uint8_t> ct_plus_tag;
    if (!sdn::core::aes256_gcm_encrypt(
            sample->e2ee_content_key,
            nonce,
            enc_fbb.GetBufferPointer(),
            enc_fbb.GetSize(),
            inner_bytes.data(),
            inner_bytes.size(),
            ct_plus_tag)) {
      return SDN_ERR_INTERNAL;
    }

    auto ep_outer = fbb.CreateVector(ephem);
    auto ns_outer = fbb.CreateVector(nonce, 12);
    auto ctx_outer = fbb.CreateString(ctx);
    auto tag_outer = fbb.CreateVector(ct_plus_tag.data() + ct_plus_tag.size() - 16, 16);
    ENCBuilder ebo(fbb);
    ebo.add_VERSION(1);
    ebo.add_KEY_EXCHANGE(KeyExchange::X25519_MLKEM768);
    ebo.add_SYMMETRIC(SymmetricAlgo::AES_256_GCM);
    ebo.add_KEY_DERIVATION(KDF::HKDF_SHA256);
    ebo.add_EPHEMERAL_PUBLIC_KEY(ep_outer);
    ebo.add_NONCE_START(ns_outer);
    ebo.add_CONTEXT(ctx_outer);
    ebo.add_TIMESTAMP(static_cast<uint64_t>(sample->timestamp_ms));
    ebo.add_AUTH_TAG(tag_outer);
    enc_off = ebo.Finish();
    ct_off = fbb.CreateVector(ct_plus_tag);
  } else {
    pt_off = CreateCOTPoint(fbb, gc.lat_deg, gc.lon_deg, gc.hae_m, gc.ce_m, gc.le_m);
    if (sample->callsign && sample->callsign[0]) {
      auto cs_off = fbb.CreateString(sample->callsign);
      COTDetailBuilder db(fbb);
      db.add_CALLSIGN(cs_off);
      db.add_COURSE(sample->course_deg);
      db.add_SPEED(sample->speed_mps);
      det_off = db.Finish();
    }
  }

  COTBuilder cb(fbb);
  cb.add_UID(uid_off);
  cb.add_TYPE(type_off);
  cb.add_HOW(COTHowType::M_G);
  if (!time_off.IsNull()) cb.add_TIME(time_off);
  if (!start_off.IsNull()) cb.add_START(start_off);
  if (!stale_off.IsNull()) cb.add_STALE(stale_off);
  if (!pt_off.IsNull()) cb.add_POINT(pt_off);
  if (!det_off.IsNull()) cb.add_DETAIL(det_off);
  cb.add_ROOM_ID(room_off);
  cb.add_AUTHOR_PUBKEY(author_off);
  if (!dva_off.IsNull()) cb.add_DEVICE_ATTESTATION_CID(dva_off);
  cb.add_KEY_EPOCH(sample->key_epoch);
  cb.add_DISCLOSURE_MODE(gc.disclosure_mode);
  cb.add_H3_RESOLUTION(gc.h3_resolution);
  cb.add_LOCATION_IS_SIMULATED(sample->location_is_simulated);
  cb.add_EPHEMERAL_TTL_MS(ttl_ms);
  if (!enc_off.IsNull()) cb.add_ENCRYPTION_HEADER(enc_off);
  if (!ct_off.IsNull()) cb.add_CIPHERTEXT(ct_off);

  FinishSizePrefixedCOTBuffer(fbb, cb.Finish());
  return sdn::core::copy_to_buffer(fbb.GetBufferPointer(), fbb.GetSize(), out_cot_frame);
}

sdn_status_t sdn_opsec_decrypt_cot(
    const uint8_t *cot_frame,
    size_t cot_len,
    const uint8_t *e2ee_content_key,
    size_t e2ee_content_key_len,
    sdn_cot_decoded_t *out_decoded) {
  if (!cot_frame || !out_decoded) return SDN_ERR_INVALID_ARG;
  std::memset(out_decoded, 0, sizeof(*out_decoded));

  const auto kind = sdn::core::detect_sds_frame(cot_frame, cot_len, "$COT");
  if (kind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
  flatbuffers::Verifier v(cot_frame, cot_len);
  const sdn::sds::COT *rec = nullptr;
  if (kind == sdn::core::FrameKind::SizePrefixed) {
    if (!sdn::sds::VerifySizePrefixedCOTBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
    rec = sdn::sds::GetSizePrefixedCOT(cot_frame);
  } else {
    if (!sdn::sds::VerifyCOTBuffer(v)) return SDN_ERR_MALFORMED_BUFFER;
    rec = sdn::sds::GetCOT(cot_frame);
  }

  auto s_or = [](const flatbuffers::String *s) -> std::string {
    return s ? std::string(s->c_str(), s->size()) : std::string();
  };
  sdn::core::copy_cstr(out_decoded->uid, sizeof(out_decoded->uid), s_or(rec->UID()));
  sdn::core::copy_cstr(out_decoded->cot_type, sizeof(out_decoded->cot_type), s_or(rec->TYPE()));
  sdn::core::copy_cstr(out_decoded->room_id, sizeof(out_decoded->room_id), s_or(rec->ROOM_ID()));
  sdn::core::copy_cstr(out_decoded->author_pubkey_hex, sizeof(out_decoded->author_pubkey_hex), s_or(rec->AUTHOR_PUBKEY()));
  sdn::core::copy_cstr(
      out_decoded->device_attestation_cid,
      sizeof(out_decoded->device_attestation_cid),
      s_or(rec->DEVICE_ATTESTATION_CID()));
  out_decoded->disclosure_mode = static_cast<int8_t>(rec->DISCLOSURE_MODE());
  out_decoded->h3_resolution = rec->H3_RESOLUTION();
  out_decoded->location_is_simulated = rec->LOCATION_IS_SIMULATED();
  out_decoded->ephemeral_ttl_ms = rec->EPHEMERAL_TTL_MS();

  if (rec->CIPHERTEXT() && rec->CIPHERTEXT()->size() >= 16 && rec->ENCRYPTION_HEADER()) {
    if (!e2ee_content_key || e2ee_content_key_len != 32) return SDN_ERR_CRYPTO_AUTH_FAILED;
    const auto *enc = rec->ENCRYPTION_HEADER();
    if (!enc->NONCE_START() || enc->NONCE_START()->size() != 12) return SDN_ERR_MALFORMED_BUFFER;

    // Reconstruct canonical AAD ($ENC without AUTH_TAG)
    flatbuffers::FlatBufferBuilder enc_fbb(256);
    auto ep_off = enc_fbb.CreateVector(
        enc->EPHEMERAL_PUBLIC_KEY() ? enc->EPHEMERAL_PUBLIC_KEY()->data() : nullptr,
        enc->EPHEMERAL_PUBLIC_KEY() ? enc->EPHEMERAL_PUBLIC_KEY()->size() : 0);
    auto ns_off = enc_fbb.CreateVector(enc->NONCE_START()->data(), 12);
    auto ctx_off = enc_fbb.CreateString(s_or(enc->CONTEXT()));
    sdn::sds::ENCBuilder eb(enc_fbb);
    eb.add_VERSION(enc->VERSION());
    eb.add_KEY_EXCHANGE(enc->KEY_EXCHANGE());
    eb.add_SYMMETRIC(enc->SYMMETRIC());
    eb.add_KEY_DERIVATION(enc->KEY_DERIVATION());
    eb.add_EPHEMERAL_PUBLIC_KEY(ep_off);
    eb.add_NONCE_START(ns_off);
    eb.add_CONTEXT(ctx_off);
    eb.add_TIMESTAMP(enc->TIMESTAMP());
    sdn::sds::FinishENCBuffer(enc_fbb, eb.Finish());

    std::vector<uint8_t> plain;
    if (!sdn::core::aes256_gcm_decrypt(
            e2ee_content_key,
            enc->NONCE_START()->data(),
            enc_fbb.GetBufferPointer(),
            enc_fbb.GetSize(),
            rec->CIPHERTEXT()->data(),
            rec->CIPHERTEXT()->size(),
            plain)) {
      return SDN_ERR_CRYPTO_AUTH_FAILED;
    }
    const auto ikind = sdn::core::detect_sds_frame(plain.data(), plain.size(), "$COT");
    if (ikind == sdn::core::FrameKind::Invalid) return SDN_ERR_MALFORMED_BUFFER;
    flatbuffers::Verifier iv(plain.data(), plain.size());
    const sdn::sds::COT *inner = nullptr;
    if (ikind == sdn::core::FrameKind::SizePrefixed) {
      if (!sdn::sds::VerifySizePrefixedCOTBuffer(iv)) return SDN_ERR_MALFORMED_BUFFER;
      inner = sdn::sds::GetSizePrefixedCOT(plain.data());
    } else {
      if (!sdn::sds::VerifyCOTBuffer(iv)) return SDN_ERR_MALFORMED_BUFFER;
      inner = sdn::sds::GetCOT(plain.data());
    }
    if (inner->POINT()) {
      out_decoded->lat_deg = inner->POINT()->LATITUDE();
      out_decoded->lon_deg = inner->POINT()->LONGITUDE();
      out_decoded->hae_m = inner->POINT()->HAE();
      out_decoded->ce_m = inner->POINT()->CE();
      out_decoded->le_m = inner->POINT()->LE();
    }
    out_decoded->was_encrypted = true;
    return SDN_OK;
  }

  if (rec->POINT()) {
    out_decoded->lat_deg = rec->POINT()->LATITUDE();
    out_decoded->lon_deg = rec->POINT()->LONGITUDE();
    out_decoded->hae_m = rec->POINT()->HAE();
    out_decoded->ce_m = rec->POINT()->CE();
    out_decoded->le_m = rec->POINT()->LE();
  }
  out_decoded->was_encrypted = false;
  return SDN_OK;
}

sdn_status_t sdn_opsec_emit_trk(
    const sdn_gnss_sample_t *sample,
    sdn_buffer_t *out_trk_frame) {
  if (!sample || !out_trk_frame) return SDN_ERR_INVALID_ARG;
  sdn::core::GatedCoords gc{};
  sdn_status_t gate_rc = sdn::core::apply_opsec_gate(sample, gc);
  if (gate_rc != SDN_OK) return gate_rc;

  double ecef[3];
  sdn::core::geodetic_to_ecef_m(gc.lat_deg, gc.lon_deg, gc.hae_m, ecef);
  const std::string ts_iso = sample->timestamp_ms > 0 ? sdn::core::format_iso8601_utc(sample->timestamp_ms) : "";

  using namespace sdn::sds;
  flatbuffers::FlatBufferBuilder fbb(512);
  auto id_off = fbb.CreateString(sample->uid ? sample->uid : "");
  auto msn_off = fbb.CreateString(sample->room_id ? sample->room_id : "");
  auto cs_off = fbb.CreateString((sample->callsign && sample->callsign[0]) ? sample->callsign : "MOBILE-OP");
  auto ts_off = ts_iso.empty() ? 0 : fbb.CreateString(ts_iso);
  auto ecef_off = fbb.CreateVector(ecef, 3);

  TRKBuilder tb(fbb);
  tb.add_ID(id_off);
  tb.add_MSN_ID(msn_off);
  tb.add_TRK_ID(id_off);
  tb.add_TRK_STAT(TrkTrackStatus::ACTIVE);
  tb.add_ENVIRONMENT(trackEnvironment::LAND);
  tb.add_ENVIRONMENT_CONF(1.0);
  tb.add_TRK_CONF(sample->location_is_simulated ? 0.0 : 0.95);
  tb.add_LAT(gc.lat_deg);
  tb.add_LON(gc.lon_deg);
  tb.add_ALT(gc.hae_m / 1000.0);
  tb.add_SPD(sample->speed_mps / 1000.0);
  tb.add_COURSE(sample->course_deg);
  tb.add_HDNG(sample->course_deg);
  tb.add_CALL_SIGN(cs_off);
  if (!ts_off.IsNull()) {
    tb.add_MSG_TS(ts_off);
    tb.add_TS(ts_off);
  }
  tb.add_ECEF_POS(ecef_off);

  FinishSizePrefixedTRKBuffer(fbb, tb.Finish());
  return sdn::core::copy_to_buffer(fbb.GetBufferPointer(), fbb.GetSize(), out_trk_frame);
}

sdn_status_t sdn_opsec_check_kinematics(
    double prev_lat_deg,
    double prev_lon_deg,
    int64_t prev_ts_ms,
    double curr_lat_deg,
    double curr_lon_deg,
    int64_t curr_ts_ms,
    double max_plausible_mps,
    double *out_implied_mps) {
  if (curr_ts_ms <= prev_ts_ms) return SDN_ERR_INVALID_ARG;
  const double dt_s = static_cast<double>(curr_ts_ms - prev_ts_ms) / 1000.0;
  const double lat1 = prev_lat_deg * sdn::core::kDeg2Rad;
  const double lat2 = curr_lat_deg * sdn::core::kDeg2Rad;
  const double dlat = lat2 - lat1;
  const double dlon = (curr_lon_deg - prev_lon_deg) * sdn::core::kDeg2Rad;
  const double a = std::sin(dlat / 2.0) * std::sin(dlat / 2.0) +
                   std::cos(lat1) * std::cos(lat2) * std::sin(dlon / 2.0) * std::sin(dlon / 2.0);
  const double c = 2.0 * std::atan2(std::sqrt(a), std::sqrt(std::max(0.0, 1.0 - a)));
  const double dist_m = 6371008.8 * c;
  const double speed_mps = dist_m / dt_s;
  if (out_implied_mps) *out_implied_mps = speed_mps;
  const double limit = max_plausible_mps > 0.0 ? max_plausible_mps : 350.0;
  return (speed_mps <= limit) ? SDN_OK : SDN_ERR_KINEMATIC_SPOOF;
}

}  // extern "C"
