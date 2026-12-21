#include <jni.h>

#include "sdn_core.h"

#include <cstring>
#include <string>
#include <vector>

namespace {

std::string jstring_to_std(JNIEnv *env, jstring jstr) {
  if (!jstr) return "";
  const char *c = env->GetStringUTFChars(jstr, nullptr);
  if (!c) return "";
  std::string out(c);
  env->ReleaseStringUTFChars(jstr, c);
  return out;
}

std::vector<uint8_t> jbytes_to_vec(JNIEnv *env, jbyteArray arr) {
  if (!arr) return {};
  const jsize len = env->GetArrayLength(arr);
  if (len <= 0) return {};
  std::vector<uint8_t> out(static_cast<size_t>(len));
  env->GetByteArrayRegion(arr, 0, len, reinterpret_cast<jbyte *>(out.data()));
  return out;
}

jbyteArray vec_to_jbytes(JNIEnv *env, const uint8_t *data, size_t len) {
  jbyteArray arr = env->NewByteArray(static_cast<jsize>(len));
  if (arr && data && len > 0) {
    env->SetByteArrayRegion(arr, 0, static_cast<jsize>(len), reinterpret_cast<const jbyte *>(data));
  }
  return arr;
}

jbyteArray consume_to_jbytes(JNIEnv *env, sdn_buffer_t &buf) {
  jbyteArray out = vec_to_jbytes(env, buf.data, buf.len);
  sdn_buffer_free(&buf);
  return out;
}

void throw_sdn_error(JNIEnv *env, sdn_status_t st) {
  jclass ex = env->FindClass("java/lang/IllegalStateException");
  if (!ex) return;
  const std::string msg = std::string("SDNCore error (") + std::to_string(static_cast<int>(st)) +
                          "): " + sdn_status_string(st);
  env->ThrowNew(ex, msg.c_str());
}

}  // namespace

extern "C" {

JNIEXPORT jbyteArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_ed25519PublicKey(
    JNIEnv *env, jobject /*thiz*/, jbyteArray jseed) {
  const auto seed = jbytes_to_vec(env, jseed);
  if (seed.size() != 32) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return nullptr;
  }
  uint8_t pub[32];
  sdn_status_t st = sdn_ed25519_public_key(seed.data(), pub);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return vec_to_jbytes(env, pub, sizeof(pub));
}

JNIEXPORT jbyteArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_x25519PublicKey(
    JNIEnv *env, jobject /*thiz*/, jbyteArray jpriv) {
  const auto priv = jbytes_to_vec(env, jpriv);
  if (priv.size() != 32) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return nullptr;
  }
  uint8_t pub[32];
  sdn_status_t st = sdn_x25519_public_key(priv.data(), pub);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return vec_to_jbytes(env, pub, sizeof(pub));
}

JNIEXPORT jstring JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_cidv1RawSha256(
    JNIEnv *env, jobject /*thiz*/, jbyteArray jdata) {
  const auto data = jbytes_to_vec(env, jdata);
  char cid[128] = {};
  sdn_status_t st = sdn_cidv1_raw_sha256(data.data(), data.size(), cid, sizeof(cid));
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return env->NewStringUTF(cid);
}

JNIEXPORT jbyteArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_buildSignedDva(
    JNIEnv *env,
    jobject /*thiz*/,
    jstring jDelegationId,
    jstring jRootPubkeyHex,
    jstring jRootEpmCid,
    jstring jDeviceId,
    jstring jDeviceLabel,
    jint platform,
    jint attestationFormat,
    jint maxTrustTier,
    jlong notBeforeMs,
    jlong notAfterMs,
    jint revisionSeq,
    jbyteArray jDelSignPub,
    jbyteArray jDelEncPub,
    jbyteArray jHwP256Pub,
    jbyteArray jAttestBlob,
    jbyteArray jAttestNonce,
    jbyteArray jScopes,
    jbyteArray jRootEd25519Seed,
    jbyteArray jDeviceEd25519Seed) {
  const auto del_id = jstring_to_std(env, jDelegationId);
  const auto root_hex = jstring_to_std(env, jRootPubkeyHex);
  const auto root_cid = jstring_to_std(env, jRootEpmCid);
  const auto dev_id = jstring_to_std(env, jDeviceId);
  const auto dev_lbl = jstring_to_std(env, jDeviceLabel);
  const auto del_sign = jbytes_to_vec(env, jDelSignPub);
  const auto del_enc = jbytes_to_vec(env, jDelEncPub);
  const auto hw_pub = jbytes_to_vec(env, jHwP256Pub);
  const auto att_blob = jbytes_to_vec(env, jAttestBlob);
  const auto att_nonce = jbytes_to_vec(env, jAttestNonce);
  const auto scopes = jbytes_to_vec(env, jScopes);
  const auto root_seed = jbytes_to_vec(env, jRootEd25519Seed);
  const auto dev_seed = jbytes_to_vec(env, jDeviceEd25519Seed);

  sdn_dva_build_params_t p{};
  p.delegation_id = del_id.c_str();
  p.root_pubkey_hex = root_hex.c_str();
  p.root_epm_cid = root_cid.c_str();
  p.device_id = dev_id.c_str();
  p.device_label = dev_lbl.c_str();
  p.platform = static_cast<sdn_dva_platform_t>(platform);
  p.attestation_format = static_cast<sdn_dva_attestation_format_t>(attestationFormat);
  p.signing_algorithm = "ed25519";
  p.encryption_algorithm = "x25519-ml-kem-768";
  p.root_signature_algorithm = "ed25519";
  p.max_trust_tier = static_cast<uint8_t>(maxTrustTier);
  p.not_before_ms = static_cast<uint64_t>(notBeforeMs);
  p.not_after_ms = static_cast<uint64_t>(notAfterMs);
  p.revision_seq = static_cast<uint32_t>(revisionSeq);
  p.delegated_signing_pubkey = del_sign.data();
  p.delegated_signing_pubkey_len = del_sign.size();
  p.delegated_encryption_pubkey = del_enc.data();
  p.delegated_encryption_pubkey_len = del_enc.size();
  p.hardware_p256_pubkey = hw_pub.empty() ? nullptr : hw_pub.data();
  p.hardware_p256_pubkey_len = hw_pub.size();
  p.attestation_blob = att_blob.empty() ? nullptr : att_blob.data();
  p.attestation_blob_len = att_blob.size();
  p.attestation_nonce = att_nonce.empty() ? nullptr : att_nonce.data();
  p.attestation_nonce_len = att_nonce.size();
  p.allowed_scopes = scopes.empty() ? nullptr : scopes.data();
  p.allowed_scopes_len = scopes.size();
  p.root_ed25519_seed = root_seed.size() == 32 ? root_seed.data() : nullptr;
  p.device_ed25519_seed = dev_seed.size() == 32 ? dev_seed.data() : nullptr;

  sdn_buffer_t out{};
  sdn_status_t st = sdn_dva_build_signed(&p, &out);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return consume_to_jbytes(env, out);
}

JNIEXPORT jbyteArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_revokeDva(
    JNIEnv *env,
    jobject /*thiz*/,
    jbyteArray jExistingFrame,
    jlong revokedAtMs,
    jstring jReason,
    jbyteArray jRootSeed) {
  const auto frame = jbytes_to_vec(env, jExistingFrame);
  const auto reason = jstring_to_std(env, jReason);
  const auto seed = jbytes_to_vec(env, jRootSeed);
  if (seed.size() != 32) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return nullptr;
  }
  sdn_buffer_t out{};
  sdn_status_t st = sdn_dva_revoke(
      frame.data(), frame.size(), static_cast<uint64_t>(revokedAtMs), reason.c_str(), seed.data(), &out);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return consume_to_jbytes(env, out);
}

JNIEXPORT jint JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_evaluateDvaTrustTier(
    JNIEnv *env,
    jobject /*thiz*/,
    jbyteArray jDvaFrame,
    jlong nowUnixMs,
    jboolean verifySignatures) {
  const auto frame = jbytes_to_vec(env, jDvaFrame);
  sdn_dva_eval_t ev{};
  sdn_status_t st = sdn_dva_verify_and_evaluate(
      frame.data(), frame.size(), static_cast<uint64_t>(nowUnixMs), verifySignatures == JNI_TRUE, &ev);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return -2;
  }
  return static_cast<jint>(ev.effective_max_trust_tier);
}

JNIEXPORT jbyteArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_epmToVcardText(
    JNIEnv *env,
    jobject /*thiz*/,
    jbyteArray jEpmFrame,
    jboolean compact,
    jint byteBudget,
    jstring jUniversalLinkBase) {
  const auto epm = jbytes_to_vec(env, jEpmFrame);
  const auto base = jstring_to_std(env, jUniversalLinkBase);
  sdn_buffer_t vcard{};
  sdn_status_t st = sdn_epm_to_vcf(
      epm.data(),
      epm.size(),
      compact == JNI_TRUE ? SDN_VCF_FORM_COMPACT : SDN_VCF_FORM_FULL,
      static_cast<uint32_t>(byteBudget),
      base.c_str(),
      nullptr,
      &vcard);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return consume_to_jbytes(env, vcard);
}

JNIEXPORT jbyteArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_encodeNdefHandshake(
    JNIEnv *env,
    jobject /*thiz*/,
    jstring jEpmCid,
    jbyteArray jFingerprint16,
    jbyteArray jEphemeralX25519Pub32,
    jbyteArray jInviteNonce16,
    jbyteArray jMlkemCommit16) {
  const auto cid = jstring_to_std(env, jEpmCid);
  const auto fp = jbytes_to_vec(env, jFingerprint16);
  const auto xpub = jbytes_to_vec(env, jEphemeralX25519Pub32);
  const auto nonce = jbytes_to_vec(env, jInviteNonce16);
  const auto commit = jbytes_to_vec(env, jMlkemCommit16);
  if (fp.size() != 16 || xpub.size() != 32 || nonce.size() != 16 || commit.size() != 16) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return nullptr;
  }
  sdn_nfc_handshake_t hs{};
  std::strncpy(hs.epm_cid, cid.c_str(), sizeof(hs.epm_cid) - 1);
  std::memcpy(hs.epm_fingerprint, fp.data(), 16);
  std::memcpy(hs.ephemeral_x25519_pub, xpub.data(), 32);
  std::memcpy(hs.invite_nonce, nonce.data(), 16);
  std::memcpy(hs.mlkem_commitment, commit.data(), 16);

  sdn_buffer_t out{};
  sdn_status_t st = sdn_nfc_ndef_encode(&hs, &out);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return consume_to_jbytes(env, out);
}

JNIEXPORT jstring JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_decodeNdefEpmCid(
    JNIEnv *env, jobject /*thiz*/, jbyteArray jNdefBytes) {
  const auto bytes = jbytes_to_vec(env, jNdefBytes);
  sdn_nfc_handshake_t hs{};
  sdn_status_t st = sdn_nfc_ndef_decode(bytes.data(), bytes.size(), &hs);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return env->NewStringUTF(hs.epm_cid);
}

JNIEXPORT jbyteArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_emitOpsecCot(
    JNIEnv *env,
    jobject /*thiz*/,
    jstring jUid,
    jstring jCotType,
    jstring jCallsign,
    jstring jRoomId,
    jstring jAuthorPubkeyHex,
    jstring jDvaCid,
    jdouble latDeg,
    jdouble lonDeg,
    jdouble haeM,
    jdouble speedMps,
    jdouble courseDeg,
    jlong timestampMs,
    jint opsecMode,
    jint h3Resolution,
    jboolean locationIsSimulated,
    jboolean privateRoomE2ee,
    jdouble syntheticOffsetLatDeg,
    jdouble syntheticOffsetLonDeg,
    jbyteArray jE2eeContentKey,
    jlong keyEpoch) {
  const auto uid = jstring_to_std(env, jUid);
  const auto ctype = jstring_to_std(env, jCotType);
  const auto cs = jstring_to_std(env, jCallsign);
  const auto room = jstring_to_std(env, jRoomId);
  const auto auth = jstring_to_std(env, jAuthorPubkeyHex);
  const auto dva = jstring_to_std(env, jDvaCid);
  const auto key = jbytes_to_vec(env, jE2eeContentKey);

  sdn_gnss_sample_t s{};
  s.uid = uid.c_str();
  s.cot_type = ctype.c_str();
  s.callsign = cs.c_str();
  s.room_id = room.c_str();
  s.author_pubkey_hex = auth.c_str();
  s.device_attestation_cid = dva.c_str();
  s.lat_deg = latDeg;
  s.lon_deg = lonDeg;
  s.hae_m = haeM;
  s.speed_mps = speedMps;
  s.course_deg = courseDeg;
  s.timestamp_ms = static_cast<int64_t>(timestampMs);
  s.opsec_mode = static_cast<sdn_opsec_mode_t>(opsecMode);
  s.h3_resolution = static_cast<uint8_t>(h3Resolution);
  s.location_is_simulated = (locationIsSimulated == JNI_TRUE);
  s.private_room_e2ee = (privateRoomE2ee == JNI_TRUE);
  s.ephemeral_ttl_ms = 30000;
  s.synthetic_offset_lat_deg = syntheticOffsetLatDeg;
  s.synthetic_offset_lon_deg = syntheticOffsetLonDeg;
  s.e2ee_content_key = key.size() == 32 ? key.data() : nullptr;
  s.e2ee_content_key_len = key.size();
  s.key_epoch = static_cast<uint64_t>(keyEpoch);

  sdn_buffer_t out{};
  sdn_status_t st = sdn_opsec_emit_cot(&s, &out);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return consume_to_jbytes(env, out);
}

JNIEXPORT jobjectArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_decryptPushSummary(
    JNIEnv *env, jobject /*thiz*/, jbyteArray jEncryptedFrame, jbyteArray jContentKey32) {
  const auto frame = jbytes_to_vec(env, jEncryptedFrame);
  const auto key = jbytes_to_vec(env, jContentKey32);
  if (key.size() != 32) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return nullptr;
  }
  sdn_push_preview_t prev{};
  sdn_status_t st = sdn_push_decrypt(frame.data(), frame.size(), key.data(), &prev);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }

  jclass str_cls = env->FindClass("java/lang/String");
  jobjectArray arr = env->NewObjectArray(5, str_cls, nullptr);
  env->SetObjectArrayElement(arr, 0, env->NewStringUTF(prev.room_id));
  env->SetObjectArrayElement(arr, 1, env->NewStringUTF(prev.title));
  env->SetObjectArrayElement(arr, 2, env->NewStringUTF(prev.body));
  env->SetObjectArrayElement(arr, 3, env->NewStringUTF(prev.id));
  env->SetObjectArrayElement(arr, 4, env->NewStringUTF(prev.urgent ? "1" : "0"));
  return arr;
}

JNIEXPORT jdoubleArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_predictNextPassSummary(
    JNIEnv *env,
    jobject /*thiz*/,
    jbyteArray jOmmFrame,
    jbyteArray jSnrFrame,
    jdouble fallbackSwathDeg,
    jdouble latDeg,
    jdouble lonDeg,
    jdouble altM,
    jdouble minElDeg,
    jlong startUnixMs,
    jdouble horizonSec) {
  const auto omm = jbytes_to_vec(env, jOmmFrame);
  const auto snr = jbytes_to_vec(env, jSnrFrame);
  sdn_observer_t obs{latDeg, lonDeg, altM, minElDeg};
  sdn_overflight_pass_t passes[8] = {};
  size_t count = 0;
  sdn_status_t st = sdn_overflight_predict(
      omm.data(),
      omm.size(),
      snr.empty() ? nullptr : snr.data(),
      snr.size(),
      fallbackSwathDeg,
      &obs,
      static_cast<int64_t>(startUnixMs),
      horizonSec,
      passes,
      8,
      &count);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  // Pack [count, aosMs, tcaMs, losMs, maxElDeg, minRangeKm, swathHit(0/1)]
  jdouble out[7] = {
      static_cast<jdouble>(count),
      count > 0 ? static_cast<jdouble>(passes[0].aos_unix_ms) : 0.0,
      count > 0 ? static_cast<jdouble>(passes[0].tca_unix_ms) : 0.0,
      count > 0 ? static_cast<jdouble>(passes[0].los_unix_ms) : 0.0,
      count > 0 ? passes[0].max_elevation_deg : 0.0,
      count > 0 ? passes[0].min_slant_range_km : 0.0,
      count > 0 ? (passes[0].swath_hit ? 1.0 : 0.0) : 0.0,
  };
  jdoubleArray arr = env->NewDoubleArray(7);
  if (arr) env->SetDoubleArrayRegion(arr, 0, 7, out);
  return arr;
}

JNIEXPORT jlong JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_epmCacheOpen(
    JNIEnv *env, jobject /*thiz*/, jstring jStoragePath, jlong defaultTtlMs) {
  const auto path = jstring_to_std(env, jStoragePath);
  sdn_epm_cache_t *cache = sdn_epm_cache_open(
      path.empty() ? nullptr : path.c_str(),
      defaultTtlMs > 0 ? static_cast<uint64_t>(defaultTtlMs) : 0);
  if (!cache) {
    throw_sdn_error(env, SDN_ERR_INTERNAL);
    return 0;
  }
  return static_cast<jlong>(reinterpret_cast<uintptr_t>(cache));
}

JNIEXPORT void JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_epmCacheClose(
    JNIEnv * /*env*/, jobject /*thiz*/, jlong handle) {
  if (handle == 0) return;
  auto *cache = reinterpret_cast<sdn_epm_cache_t *>(static_cast<uintptr_t>(handle));
  sdn_epm_cache_close(cache);
}

JNIEXPORT jstring JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_epmCachePut(
    JNIEnv *env,
    jobject /*thiz*/,
    jlong handle,
    jstring jPeerId,
    jbyteArray jEpmFrame,
    jlong revisionSeq,
    jlong nowUnixMs,
    jboolean pinned) {
  if (handle == 0) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return nullptr;
  }
  auto *cache = reinterpret_cast<sdn_epm_cache_t *>(static_cast<uintptr_t>(handle));
  const auto peer_id = jstring_to_std(env, jPeerId);
  const auto frame = jbytes_to_vec(env, jEpmFrame);
  sdn_epm_cache_entry_t entry{};
  sdn_status_t st = sdn_epm_cache_put(
      cache,
      peer_id.c_str(),
      frame.data(),
      frame.size(),
      static_cast<uint64_t>(revisionSeq),
      static_cast<uint64_t>(nowUnixMs),
      pinned == JNI_TRUE,
      &entry);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return env->NewStringUTF(entry.epm_cid);
}

JNIEXPORT jbyteArray JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_epmCacheGetFrame(
    JNIEnv *env, jobject /*thiz*/, jlong handle, jstring jPeerId, jlong nowUnixMs) {
  if (handle == 0) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return nullptr;
  }
  auto *cache = reinterpret_cast<sdn_epm_cache_t *>(static_cast<uintptr_t>(handle));
  const auto peer_id = jstring_to_std(env, jPeerId);
  sdn_buffer_t buf{};
  sdn_status_t st = sdn_epm_cache_get(
      cache, peer_id.c_str(), static_cast<uint64_t>(nowUnixMs), nullptr, &buf);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return nullptr;
  }
  return consume_to_jbytes(env, buf);
}

JNIEXPORT void JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_epmCacheSetPinned(
    JNIEnv *env, jobject /*thiz*/, jlong handle, jstring jPeerId, jboolean pinned) {
  if (handle == 0) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return;
  }
  auto *cache = reinterpret_cast<sdn_epm_cache_t *>(static_cast<uintptr_t>(handle));
  const auto peer_id = jstring_to_std(env, jPeerId);
  sdn_status_t st = sdn_epm_cache_set_pinned(cache, peer_id.c_str(), pinned == JNI_TRUE);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
  }
}

JNIEXPORT jlong JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_epmCacheSweep(
    JNIEnv *env, jobject /*thiz*/, jlong handle, jlong nowUnixMs) {
  if (handle == 0) {
    throw_sdn_error(env, SDN_ERR_INVALID_ARG);
    return 0;
  }
  auto *cache = reinterpret_cast<sdn_epm_cache_t *>(static_cast<uintptr_t>(handle));
  size_t evicted = 0;
  sdn_status_t st = sdn_epm_cache_sweep(cache, static_cast<uint64_t>(nowUnixMs), &evicted);
  if (st != SDN_OK) {
    throw_sdn_error(env, st);
    return 0;
  }
  return static_cast<jlong>(evicted);
}

JNIEXPORT jlong JNICALL
Java_org_spacedatanetwork_companion_core_SDNCoreNative_epmCacheCount(
    JNIEnv * /*env*/, jobject /*thiz*/, jlong handle) {
  if (handle == 0) return 0;
  auto *cache = reinterpret_cast<sdn_epm_cache_t *>(static_cast<uintptr_t>(handle));
  return static_cast<jlong>(sdn_epm_cache_count(cache));
}

}  // extern "C"
