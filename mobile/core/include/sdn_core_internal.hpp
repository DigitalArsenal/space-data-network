#ifndef SDN_CORE_INTERNAL_HPP
#define SDN_CORE_INTERNAL_HPP

#include "sdn_core.h"

#include <cstddef>
#include <cstdint>
#include <string>
#include <vector>

namespace sdn::core {

/* Buffer allocation helper returning a C-owned sdn_buffer_t */
sdn_status_t copy_to_buffer(const uint8_t *src, size_t len, sdn_buffer_t *out);
sdn_status_t copy_to_buffer(const std::vector<uint8_t> &src, sdn_buffer_t *out);
sdn_status_t copy_to_buffer(const std::string &src, sdn_buffer_t *out);

void copy_cstr(char *dst, size_t cap, const std::string &src);

/* Hex / Base64URL / Base32 encoding helpers */
std::string to_hex_lower(const uint8_t *data, size_t len);
bool from_hex(const std::string &hex, std::vector<uint8_t> &out);
std::string to_base64url(const uint8_t *data, size_t len);
bool from_base64url(const std::string &in, std::vector<uint8_t> &out);
std::string to_base32_lower_nopad(const uint8_t *data, size_t len);

/* Cryptographic primitives (sdn_crypto.cpp) */
void sha256_raw(const uint8_t *data, size_t len, uint8_t out[32]);
void sha512_raw(const uint8_t *data, size_t len, uint8_t out[64]);
void hmac_sha256(
    const uint8_t *key,
    size_t key_len,
    const uint8_t *data,
    size_t data_len,
    uint8_t out[32]);

void hkdf_sha256(
    const uint8_t *salt,
    size_t salt_len,
    const uint8_t *ikm,
    size_t ikm_len,
    const uint8_t *info,
    size_t info_len,
    uint8_t *okm,
    size_t okm_len);

bool aes256_gcm_encrypt(
    const uint8_t key[32],
    const uint8_t nonce[12],
    const uint8_t *aad,
    size_t aad_len,
    const uint8_t *plaintext,
    size_t plaintext_len,
    std::vector<uint8_t> &out_ciphertext_plus_tag);

bool aes256_gcm_decrypt(
    const uint8_t key[32],
    const uint8_t nonce[12],
    const uint8_t *aad,
    size_t aad_len,
    const uint8_t *ciphertext_plus_tag,
    size_t ciphertext_plus_tag_len,
    std::vector<uint8_t> &out_plaintext);

void ed25519_public_key_raw(const uint8_t seed[32], uint8_t out_pub[32]);
void ed25519_sign_raw(
    const uint8_t seed[32],
    const uint8_t *msg,
    size_t msg_len,
    uint8_t out_sig[64]);
bool ed25519_verify_raw(
    const uint8_t pub[32],
    const uint8_t *msg,
    size_t msg_len,
    const uint8_t sig[64]);

void x25519_scalarmult_base(const uint8_t priv[32], uint8_t out_pub[32]);
void x25519_scalarmult(
    const uint8_t priv[32],
    const uint8_t peer_pub[32],
    uint8_t out_shared[32]);

std::string compute_cidv1_raw_sha256(const uint8_t *data, size_t len);

/* FlatBuffer size-prefix detection */
enum class FrameKind {
  Invalid,
  Unprefixed,
  SizePrefixed,
};

FrameKind detect_sds_frame(
    const uint8_t *raw,
    size_t raw_len,
    const char expected_id[4]);

/* Big-endian framing helpers for canonical digests */
void append_u8(std::vector<uint8_t> &buf, uint8_t v);
void append_u32_be(std::vector<uint8_t> &buf, uint32_t v);
void append_u64_be(std::vector<uint8_t> &buf, uint64_t v);
void append_lp(std::vector<uint8_t> &buf, const uint8_t *data, size_t len);
void append_lp(std::vector<uint8_t> &buf, const std::string &s);

}  // namespace sdn::core

#endif  // SDN_CORE_INTERNAL_HPP
