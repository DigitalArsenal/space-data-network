#ifndef SDN_CORE_H
#define SDN_CORE_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#ifndef SDN_API
#if defined(_WIN32) || defined(__CYGWIN__)
#define SDN_API __declspec(dllexport)
#elif defined(__GNUC__) && __GNUC__ >= 4
#define SDN_API __attribute__((visibility("default")))
#else
#define SDN_API
#endif
#endif

/* ============================================================================
 * Status & Error Codes
 * ============================================================================ */

typedef enum sdn_status_t {
  SDN_OK = 0,
  SDN_ERR_INVALID_ARG = -1,
  SDN_ERR_MALFORMED_BUFFER = -2,
  SDN_ERR_BAD_ROOT_SIGNATURE = -3,
  SDN_ERR_BAD_DEVICE_SIGNATURE = -4,
  SDN_ERR_EXPIRED = -5,
  SDN_ERR_STALE_REVISION = -6,
  SDN_ERR_OPSEC_LOCAL_ONLY = -7,
  SDN_ERR_OPSEC_E2EE_REQUIRED = -8,
  SDN_ERR_CRYPTO_AUTH_FAILED = -9,
  SDN_ERR_UNSUPPORTED_ALG = -10,
  SDN_ERR_NO_VERIFICATION_CHAIN = -11,
  SDN_ERR_BUFFER_TOO_SMALL = -12,
  SDN_ERR_KINEMATIC_SPOOF = -13,
  SDN_ERR_INTERNAL = -14,
  SDN_ERR_NOT_FOUND = -15
} sdn_status_t;

typedef struct sdn_buffer_t {
  uint8_t *data;
  size_t len;
} sdn_buffer_t;

SDN_API void sdn_buffer_free(sdn_buffer_t *buf);
SDN_API const char *sdn_status_string(sdn_status_t status);

/* ============================================================================
 * Core Crypto, Encoding & SAS Primitives (RFC 8032 / RFC 7748 / FIPS 180-4)
 * ============================================================================ */

SDN_API sdn_status_t sdn_sha256(const uint8_t *data, size_t len, uint8_t out_hash[32]);

SDN_API sdn_status_t sdn_ed25519_public_key(const uint8_t seed[32], uint8_t out_pub[32]);

SDN_API sdn_status_t sdn_ed25519_sign(
    const uint8_t seed[32],
    const uint8_t *msg,
    size_t msg_len,
    uint8_t out_sig[64]);

SDN_API bool sdn_ed25519_verify(
    const uint8_t pub[32],
    const uint8_t *msg,
    size_t msg_len,
    const uint8_t sig[64]);

SDN_API sdn_status_t sdn_x25519_public_key(const uint8_t priv[32], uint8_t out_pub[32]);

SDN_API sdn_status_t sdn_x25519_shared_secret(
    const uint8_t priv[32],
    const uint8_t peer_pub[32],
    uint8_t out_shared[32]);

SDN_API sdn_status_t sdn_cidv1_raw_sha256(
    const uint8_t *data,
    size_t len,
    char *out_cid,
    size_t out_cid_cap);

typedef struct sdn_sas_t {
  char numeric_6[8];     /* 6 decimal digits + NUL */
  char emoji_4[64];      /* 4 UTF-8 emoji tokens separated by spaces */
  char phonetic_4[64];   /* 4 NATO/short codewords for voice/radio check */
  uint8_t digest[32];
} sdn_sas_t;

SDN_API sdn_status_t sdn_derive_sas(
    const uint8_t *transcript,
    size_t transcript_len,
    sdn_sas_t *out_sas);

/* ============================================================================
 * 1. Device Delegation ($DVA) & Monotonic Revocation Engine
 *    Matches Go internal/peers/dva.go and sdn-js evaluateDVATrustTier exactly.
 * ============================================================================ */

typedef enum sdn_dva_platform_t {
  SDN_DVA_PLATFORM_UNSPECIFIED = 0,
  SDN_DVA_PLATFORM_APPLE_SECURE_ENCLAVE = 1,
  SDN_DVA_PLATFORM_ANDROID_STRONGBOX = 2,
  SDN_DVA_PLATFORM_ANDROID_TEE = 3,
  SDN_DVA_PLATFORM_TPM2 = 4,
  SDN_DVA_PLATFORM_HARDWARE_TOKEN = 5,
  SDN_DVA_PLATFORM_SOFTWARE = 6
} sdn_dva_platform_t;

typedef enum sdn_dva_attestation_format_t {
  SDN_DVA_ATTEST_NONE = 0,
  SDN_DVA_ATTEST_APPLE_APP_ATTEST_CBOR = 1,
  SDN_DVA_ATTEST_ANDROID_KEY_ATTEST_X509 = 2,
  SDN_DVA_ATTEST_TPM2_QUOTE = 3,
  SDN_DVA_ATTEST_WEBAUTHN_ATTESTATION = 4
} sdn_dva_attestation_format_t;

typedef enum sdn_dva_scope_t {
  SDN_DVA_SCOPE_UNSPECIFIED = 0,
  SDN_DVA_SCOPE_CHAT_AND_PRESENCE = 1,
  SDN_DVA_SCOPE_SCENARIO_EDIT = 2,
  SDN_DVA_SCOPE_WARGAME_ORDERS = 3,
  SDN_DVA_SCOPE_LIVE_COT_POSITION = 4,
  SDN_DVA_SCOPE_ROOM_ADMIN = 5,
  SDN_DVA_SCOPE_CONSOLE_LOGIN_APPROVE = 6
} sdn_dva_scope_t;

typedef struct sdn_dva_build_params_t {
  const char *delegation_id;
  const char *root_pubkey_hex;
  const char *root_epm_cid;
  const char *device_id;
  const char *device_label;
  sdn_dva_platform_t platform;
  sdn_dva_attestation_format_t attestation_format;
  const char *signing_algorithm;          /* e.g. "ed25519" or "ml-dsa-65" */
  const char *encryption_algorithm;       /* e.g. "x25519-ml-kem-768" */
  const char *root_signature_algorithm;   /* e.g. "ed25519" or "ml-dsa-65" */
  uint8_t max_trust_tier;                 /* 1..5 */
  uint64_t not_before_ms;
  uint64_t not_after_ms;
  uint32_t revision_seq;
  bool revoked;
  uint64_t revoked_at_ms;
  const char *revocation_reason;
  const uint8_t *delegated_signing_pubkey;
  size_t delegated_signing_pubkey_len;
  const uint8_t *delegated_encryption_pubkey;
  size_t delegated_encryption_pubkey_len;
  const uint8_t *hardware_p256_pubkey;
  size_t hardware_p256_pubkey_len;
  const uint8_t *attestation_blob;
  size_t attestation_blob_len;
  const uint8_t *attestation_nonce;
  size_t attestation_nonce_len;
  const uint8_t *allowed_scopes;
  size_t allowed_scopes_len;
  /* Signing inputs: either Ed25519 32-byte seeds OR precomputed signatures */
  const uint8_t *root_ed25519_seed;        /* optional 32B seed */
  const uint8_t *device_ed25519_seed;      /* optional 32B seed */
  const uint8_t *precomputed_root_sig;
  size_t precomputed_root_sig_len;
  const uint8_t *precomputed_device_sig;
  size_t precomputed_device_sig_len;
} sdn_dva_build_params_t;

typedef struct sdn_dva_eval_t {
  char delegation_id[128];
  char root_pubkey_hex[4096];
  char root_epm_cid[128];
  char device_id[128];
  char device_label[128];
  sdn_dva_platform_t platform;
  sdn_dva_attestation_format_t attestation_format;
  uint32_t revision_seq;
  bool revoked;
  bool hardware_attested;
  bool signatures_verified;
  uint8_t requested_max_tier;
  int8_t effective_max_trust_tier; /* -1 revoked, 0..4 software cap, 5 hardware enclave */
  uint64_t not_before_ms;
  uint64_t not_after_ms;
} sdn_dva_eval_t;

SDN_API sdn_status_t sdn_dva_build_signed(
    const sdn_dva_build_params_t *params,
    sdn_buffer_t *out_dva_frame);

SDN_API sdn_status_t sdn_dva_revoke(
    const uint8_t *existing_dva_frame,
    size_t existing_dva_len,
    uint64_t revoked_at_ms,
    const char *reason,
    const uint8_t root_ed25519_seed[32],
    sdn_buffer_t *out_revoked_dva_frame);

/* Optional cryptographic verifier hooks for host-provided ML-DSA and platform
 * X.509/CBOR hardware attestation verification. When NULL (default), ML-DSA
 * fails closed with SDN_ERR_UNSUPPORTED_ALG (never length-only) and hardware
 * attestation fails closed to effective_max_trust_tier <= 4. */
typedef bool (*sdn_pq_verify_fn)(
    const char *algorithm,
    const uint8_t *pub,
    size_t pub_len,
    const uint8_t *msg,
    size_t msg_len,
    const uint8_t *sig,
    size_t sig_len,
    void *user_ctx);

typedef bool (*sdn_dva_attestation_verify_fn)(
    sdn_dva_platform_t platform,
    sdn_dva_attestation_format_t format,
    const uint8_t *attestation_blob,
    size_t attestation_blob_len,
    const uint8_t *hardware_p256_pubkey,
    size_t hardware_p256_pubkey_len,
    const uint8_t *attestation_nonce,
    size_t attestation_nonce_len,
    uint64_t now_unix_ms,
    void *user_ctx);

SDN_API void sdn_dva_set_verifiers(
    sdn_pq_verify_fn pq_verify,
    void *pq_ctx,
    sdn_dva_attestation_verify_fn attestation_verify,
    void *attestation_ctx);

SDN_API sdn_status_t sdn_dva_verify_and_evaluate(
    const uint8_t *dva_frame,
    size_t dva_len,
    uint64_t now_unix_ms,
    bool verify_signatures,
    sdn_dva_eval_t *out_eval);

typedef struct sdn_dva_registry_t sdn_dva_registry_t;
SDN_API sdn_dva_registry_t *sdn_dva_registry_create(void);
SDN_API void sdn_dva_registry_destroy(sdn_dva_registry_t *registry);

SDN_API sdn_status_t sdn_dva_registry_apply(
    sdn_dva_registry_t *registry,
    const uint8_t *dva_frame,
    size_t dva_len,
    uint64_t now_unix_ms,
    bool verify_signatures,
    sdn_dva_eval_t *out_eval);

/* QR + X-Wing + SAS Device Pairing Payload */
typedef struct sdn_pairing_payload_t {
  char root_epm_cid[128];
  char root_pubkey_hex[128];
  char relay_multiaddr[256];
  uint8_t ephemeral_x25519_pub[32];
  uint8_t mlkem768_pub_sha256[32];
  uint8_t challenge_nonce[32];
  uint64_t expires_at_ms;
} sdn_pairing_payload_t;

SDN_API sdn_status_t sdn_pairing_encode_uri(
    const sdn_pairing_payload_t *payload,
    sdn_buffer_t *out_uri_utf8,
    sdn_sas_t *out_sas);

SDN_API sdn_status_t sdn_pairing_decode_uri(
    const char *uri,
    sdn_pairing_payload_t *out_payload,
    sdn_sas_t *out_sas);

/* ============================================================================
 * 2. 6-Surface Identity Sharing Engine ($EPM, $VCF, Wallet, NFC NDEF, $ABA, Login)
 * ============================================================================ */

typedef struct sdn_epm_input_t {
  const char *dn;
  const char *legal_name;
  const char *family_name;
  const char *given_name;
  const char *email;
  const char *telephone;
  const char *job_title;
  const char *signing_pubkey_hex;
  const char *signing_algorithm;     /* "ed25519" or "ml-dsa-65" */
  const char *encryption_pubkey_hex;
  const char *encryption_algorithm;  /* "x25519-ml-kem-768" or "x25519" */
  int64_t signature_timestamp_sec;
  const uint8_t *ed25519_seed;       /* optional 32B seed to sign EPM */
  const char *precomputed_signature_hex;
} sdn_epm_input_t;

SDN_API sdn_status_t sdn_epm_build_signed(
    const sdn_epm_input_t *input,
    sdn_buffer_t *out_epm_frame,
    char *out_epm_cid,
    size_t out_epm_cid_cap);

typedef enum sdn_vcf_form_t {
  SDN_VCF_FORM_FULL = 1,
  SDN_VCF_FORM_COMPACT = 2
} sdn_vcf_form_t;

typedef struct sdn_vcf_parsed_t {
  char fn[256];
  char org[256];
  char email[256];
  char tel[128];
  char sign_pubkey_hex[4096];
  char encrypt_pubkey_hex[4096];
  char epm_sig_hex[4096];
  int64_t epm_ts;
  char epm_cid[128];
  char universal_link[256];
  char card_sha256_hex[65];
  bool carries_verification_chain;
  bool within_byte_budget;
  uint32_t byte_length;
} sdn_vcf_parsed_t;

SDN_API sdn_status_t sdn_epm_to_vcf(
    const uint8_t *epm_frame,
    size_t epm_len,
    sdn_vcf_form_t form,
    uint32_t byte_budget,
    const char *universal_link_base, /* e.g. "https://spaceaware.io/id" */
    sdn_buffer_t *out_vcf_frame,
    sdn_buffer_t *out_vcard_text);

SDN_API sdn_status_t sdn_vcf_parse_vcard(
    const char *vcard_text,
    size_t vcard_len,
    sdn_vcf_parsed_t *out_parsed);

/* Apple/Google Wallet compact pass fields (zero private keys) */
typedef struct sdn_wallet_pass_t {
  char callsign[128];
  char organization[128];
  char trust_fingerprint[32];  /* XXXX-XXXX-XXXX-XXXX */
  char epm_cid[128];
  char qr_uri[256];
  uint8_t trust_tier;
} sdn_wallet_pass_t;

SDN_API sdn_status_t sdn_identity_wallet_pass(
    const uint8_t *epm_frame,
    size_t epm_len,
    uint8_t trust_tier,
    sdn_wallet_pass_t *out_pass);

/* NFC Forum NDEF URI + External Binary TLV (iOS CoreNFC <-> Android HCE) */
typedef struct sdn_nfc_handshake_t {
  char epm_cid[128];
  uint8_t epm_fingerprint[16];
  uint8_t ephemeral_x25519_pub[32];
  uint8_t invite_nonce[16];
  uint8_t mlkem_commitment[16];
} sdn_nfc_handshake_t;

SDN_API sdn_status_t sdn_nfc_ndef_encode(
    const sdn_nfc_handshake_t *hs,
    sdn_buffer_t *out_ndef_bytes);

SDN_API sdn_status_t sdn_nfc_ndef_decode(
    const uint8_t *ndef_bytes,
    size_t ndef_len,
    sdn_nfc_handshake_t *out_hs);

/* $ABA Address Book Attestation */
SDN_API sdn_status_t sdn_aba_build_signed(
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
    sdn_buffer_t *out_aba_frame);

SDN_API sdn_status_t sdn_aba_verify(
    const uint8_t *aba_frame,
    size_t aba_len,
    bool *out_digest_ok,
    bool *out_signature_ok);

/* One-Tap Signed Console Login Challenge Response */
typedef struct sdn_console_login_response_t {
  char origin[256];
  char device_id[128];
  char dva_cid[128];
  uint8_t challenge_nonce[32];
  uint64_t signed_at_ms;
  uint8_t device_pubkey[32];
  uint8_t signature[64];
} sdn_console_login_response_t;

SDN_API sdn_status_t sdn_console_login_sign(
    const char *origin,
    const uint8_t challenge_nonce[32],
    const char *device_id,
    const char *dva_cid,
    uint64_t signed_at_ms,
    const uint8_t device_ed25519_seed[32],
    sdn_console_login_response_t *out_resp);

SDN_API bool sdn_console_login_verify(
    const sdn_console_login_response_t *resp,
    const char *expected_origin,
    const uint8_t expected_nonce[32],
    uint64_t now_unix_ms,
    uint64_t max_age_ms);

/* ============================================================================
 * 3. 100% Offline On-Device Overflight & Swath-Aware Predictor ($OMM + $SNR)
 * ============================================================================ */

typedef struct sdn_observer_t {
  double lat_deg;
  double lon_deg;
  double alt_m;
  double min_elevation_deg;
} sdn_observer_t;

typedef struct sdn_look_angles_t {
  double azimuth_deg;
  double elevation_deg;
  double slant_range_km;
  double range_rate_km_s;
  double off_nadir_deg;
  double sat_lat_deg;
  double sat_lon_deg;
  double sat_alt_km;
  bool visible;
  bool in_sensor_swath;
} sdn_look_angles_t;

typedef struct sdn_overflight_pass_t {
  uint32_t norad_cat_id;
  char object_name[64];
  int64_t aos_unix_ms;
  int64_t tca_unix_ms;
  int64_t los_unix_ms;
  double max_elevation_deg;
  double aos_azimuth_deg;
  double tca_azimuth_deg;
  double los_azimuth_deg;
  double min_slant_range_km;
  double min_off_nadir_deg;
  bool swath_hit;
  int64_t swath_aos_unix_ms;
  int64_t swath_los_unix_ms;
} sdn_overflight_pass_t;

SDN_API sdn_status_t sdn_overflight_look_angles(
    const uint8_t *omm_frame,
    size_t omm_len,
    const uint8_t *snr_frame,   /* optional canonical $SNR FlatBuffer */
    size_t snr_len,
    double fallback_swath_half_angle_deg,
    const sdn_observer_t *observer,
    int64_t epoch_unix_ms,
    sdn_look_angles_t *out_angles);

SDN_API sdn_status_t sdn_overflight_predict(
    const uint8_t *omm_frame,
    size_t omm_len,
    const uint8_t *snr_frame,   /* optional canonical $SNR FlatBuffer */
    size_t snr_len,
    double fallback_swath_half_angle_deg,
    const sdn_observer_t *observer,
    int64_t start_unix_ms,
    double horizon_seconds,
    sdn_overflight_pass_t *out_passes,
    size_t max_passes,
    size_t *out_count);

/* ============================================================================
 * 4. OPSEC-Gated Live GNSS $COT / $TRK Emitter (Fail-Closed Default LOCAL_ONLY)
 * ============================================================================ */

typedef enum sdn_opsec_mode_t {
  SDN_OPSEC_LOCAL_ONLY = 0,              /* Default: refuses external wire frames */
  SDN_OPSEC_EXACT_E2EE_COMPARTMENT = 1,  /* Allowed strictly when private_room_e2ee == true */
  SDN_OPSEC_H3_COARSENED = 2,            /* Quantized cell centroid + ce_m radius */
  SDN_OPSEC_SYNTHETIC_OFFSET = 3         /* Deterministic session-keyed or theater offset */
} sdn_opsec_mode_t;

typedef struct sdn_gnss_sample_t {
  const char *uid;
  const char *cot_type;              /* e.g. "a-f-G-U-C" */
  const char *callsign;
  const char *room_id;
  const char *author_pubkey_hex;
  const char *device_attestation_cid;
  double lat_deg;
  double lon_deg;
  double hae_m;
  double ce_m;
  double le_m;
  double speed_mps;
  double course_deg;
  int64_t timestamp_ms;
  sdn_opsec_mode_t opsec_mode;
  uint8_t h3_resolution;             /* default 5 */
  bool location_is_simulated;
  bool private_room_e2ee;
  uint32_t ephemeral_ttl_ms;         /* default 30000 */
  double synthetic_offset_lat_deg;
  double synthetic_offset_lon_deg;
  const uint8_t *session_offset_key; /* optional 32B key for deterministic synthetic offset */
  size_t session_offset_key_len;
  const uint8_t *e2ee_content_key;   /* optional 32B AES-256-GCM key to encrypt inner $COT */
  size_t e2ee_content_key_len;
  uint64_t key_epoch;
  const uint8_t *e2ee_nonce_12;      /* optional deterministic 12B nonce for tests */
} sdn_gnss_sample_t;

typedef struct sdn_cot_decoded_t {
  char uid[128];
  char cot_type[64];
  char room_id[128];
  char author_pubkey_hex[128];
  char device_attestation_cid[128];
  double lat_deg;
  double lon_deg;
  double hae_m;
  double ce_m;
  double le_m;
  int8_t disclosure_mode;
  uint8_t h3_resolution;
  bool location_is_simulated;
  bool was_encrypted;
  uint32_t ephemeral_ttl_ms;
} sdn_cot_decoded_t;

SDN_API sdn_status_t sdn_opsec_emit_cot(
    const sdn_gnss_sample_t *sample,
    sdn_buffer_t *out_cot_frame);

SDN_API sdn_status_t sdn_opsec_decrypt_cot(
    const uint8_t *cot_frame,
    size_t cot_len,
    const uint8_t *e2ee_content_key,
    size_t e2ee_content_key_len,
    sdn_cot_decoded_t *out_decoded);

SDN_API sdn_status_t sdn_opsec_emit_trk(
    const sdn_gnss_sample_t *sample,
    sdn_buffer_t *out_trk_frame);

SDN_API sdn_status_t sdn_opsec_check_kinematics(
    double prev_lat_deg,
    double prev_lon_deg,
    int64_t prev_ts_ms,
    double curr_lat_deg,
    double curr_lon_deg,
    int64_t curr_ts_ms,
    double max_plausible_mps,
    double *out_implied_mps);

/* ============================================================================
 * 5. Zero-Knowledge Push Encryptor & Decryptor ($ENC + $CHT / $ORD)
 *    Shared by iOS UNNotificationServiceExtension & Android FCM/UnifiedPush.
 * ============================================================================ */

typedef enum sdn_push_kind_t {
  SDN_PUSH_KIND_UNKNOWN = 0,
  SDN_PUSH_KIND_CHT = 1,
  SDN_PUSH_KIND_ORD = 2
} sdn_push_kind_t;

typedef struct sdn_push_preview_t {
  sdn_push_kind_t kind;
  char id[128];
  char room_id[128];
  char sender_pubkey_hex[128];
  char title[128];
  char body[512];
  uint64_t key_epoch;
  uint64_t timestamp_ms;
  bool urgent;
} sdn_push_preview_t;

SDN_API sdn_status_t sdn_push_encrypt_cht(
    const char *message_id,
    const char *room_id,
    const char *author_pubkey_hex,
    const char *text,
    uint64_t key_epoch,
    uint64_t lamport_clock,
    uint64_t created_at_ms,
    const uint8_t content_key[32],
    const uint8_t nonce_12[12],
    sdn_buffer_t *out_encrypted_cht_frame);

SDN_API sdn_status_t sdn_push_encrypt_ord(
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
    sdn_buffer_t *out_encrypted_ord_frame);

SDN_API sdn_status_t sdn_push_decrypt(
    const uint8_t *encrypted_frame,
    size_t encrypted_len,
    const uint8_t content_key[32],
    sdn_push_preview_t *out_preview);

/* ============================================================================
 * 6. 30-Day TTL Local Peer $EPM CID Cache (Matches Go ttl_store & sdn-js cache)
 *    Binary TLV persistence (zero JSON), anti-rollback revision_seq, pin exempt.
 * ============================================================================ */

typedef struct sdn_epm_cache_t sdn_epm_cache_t;

typedef struct sdn_epm_cache_entry_t {
  char peer_id[128];
  char epm_cid[128];
  uint64_t revision_seq;
  uint64_t last_seen_ms;
  uint64_t expires_at_ms;
  bool pinned;
  size_t epm_frame_len;
} sdn_epm_cache_entry_t;

SDN_API sdn_epm_cache_t *sdn_epm_cache_open(
    const char *storage_path,
    uint64_t default_ttl_ms);

SDN_API void sdn_epm_cache_close(sdn_epm_cache_t *cache);

SDN_API sdn_status_t sdn_epm_cache_put(
    sdn_epm_cache_t *cache,
    const char *peer_id,
    const uint8_t *epm_frame,
    size_t epm_len,
    uint64_t revision_seq,
    uint64_t now_unix_ms,
    bool pinned,
    sdn_epm_cache_entry_t *out_entry);

SDN_API sdn_status_t sdn_epm_cache_get(
    sdn_epm_cache_t *cache,
    const char *peer_id,
    uint64_t now_unix_ms,
    sdn_epm_cache_entry_t *out_entry,
    sdn_buffer_t *out_epm_frame);

SDN_API sdn_status_t sdn_epm_cache_set_pinned(
    sdn_epm_cache_t *cache,
    const char *peer_id,
    bool pinned);

SDN_API sdn_status_t sdn_epm_cache_sweep(
    sdn_epm_cache_t *cache,
    uint64_t now_unix_ms,
    size_t *out_evicted);

SDN_API size_t sdn_epm_cache_count(sdn_epm_cache_t *cache);

#ifdef __cplusplus
} /* extern "C" */
#endif

#endif /* SDN_CORE_H */
