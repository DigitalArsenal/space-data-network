#include "sdn_core_internal.hpp"

#include <algorithm>
#include <array>
#include <cctype>
#include <cstdio>
#include <cstdlib>
#include <cstring>

namespace sdn::core {

sdn_status_t copy_to_buffer(const uint8_t *src, size_t len, sdn_buffer_t *out) {
  if (!out) return SDN_ERR_INVALID_ARG;
  out->data = nullptr;
  out->len = 0;
  if (len == 0) return SDN_OK;
  if (!src) return SDN_ERR_INVALID_ARG;
  uint8_t *mem = static_cast<uint8_t *>(std::malloc(len));
  if (!mem) return SDN_ERR_INTERNAL;
  std::memcpy(mem, src, len);
  out->data = mem;
  out->len = len;
  return SDN_OK;
}

sdn_status_t copy_to_buffer(const std::vector<uint8_t> &src, sdn_buffer_t *out) {
  return copy_to_buffer(src.data(), src.size(), out);
}

sdn_status_t copy_to_buffer(const std::string &src, sdn_buffer_t *out) {
  if (!out) return SDN_ERR_INVALID_ARG;
  out->data = nullptr;
  out->len = 0;
  uint8_t *mem = static_cast<uint8_t *>(std::malloc(src.size() + 1));
  if (!mem) return SDN_ERR_INTERNAL;
  if (!src.empty()) {
    std::memcpy(mem, src.data(), src.size());
  }
  mem[src.size()] = 0;
  out->data = mem;
  out->len = src.size();
  return SDN_OK;
}

void copy_cstr(char *dst, size_t cap, const std::string &src) {
  if (!dst || cap == 0) return;
  const size_t n = std::min(cap - 1, src.size());
  if (n > 0) std::memcpy(dst, src.data(), n);
  dst[n] = '\0';
}

void append_u8(std::vector<uint8_t> &buf, uint8_t v) { buf.push_back(v); }

void append_u32_be(std::vector<uint8_t> &buf, uint32_t v) {
  buf.push_back(static_cast<uint8_t>((v >> 24) & 0xFF));
  buf.push_back(static_cast<uint8_t>((v >> 16) & 0xFF));
  buf.push_back(static_cast<uint8_t>((v >> 8) & 0xFF));
  buf.push_back(static_cast<uint8_t>(v & 0xFF));
}

void append_u64_be(std::vector<uint8_t> &buf, uint64_t v) {
  for (int i = 7; i >= 0; --i) {
    buf.push_back(static_cast<uint8_t>((v >> (i * 8)) & 0xFF));
  }
}

void append_lp(std::vector<uint8_t> &buf, const uint8_t *data, size_t len) {
  append_u32_be(buf, static_cast<uint32_t>(len));
  if (data && len > 0) {
    buf.insert(buf.end(), data, data + len);
  }
}

void append_lp(std::vector<uint8_t> &buf, const std::string &s) {
  append_lp(buf, reinterpret_cast<const uint8_t *>(s.data()), s.size());
}

FrameKind detect_sds_frame(
    const uint8_t *raw,
    size_t raw_len,
    const char expected_id[4]) {
  if (!raw) return FrameKind::Invalid;
  if (raw_len >= 12 && std::memcmp(raw + 8, expected_id, 4) == 0) {
    const uint32_t prefixed = static_cast<uint32_t>(raw[0]) |
                              (static_cast<uint32_t>(raw[1]) << 8) |
                              (static_cast<uint32_t>(raw[2]) << 16) |
                              (static_cast<uint32_t>(raw[3]) << 24);
    if (static_cast<size_t>(prefixed) + 4 == raw_len) {
      return FrameKind::SizePrefixed;
    }
    return FrameKind::Invalid;
  }
  if (raw_len >= 8 && std::memcmp(raw + 4, expected_id, 4) == 0) {
    return FrameKind::Unprefixed;
  }
  return FrameKind::Invalid;
}

std::string to_hex_lower(const uint8_t *data, size_t len) {
  static constexpr char kHex[] = "0123456789abcdef";
  std::string out;
  out.reserve(len * 2);
  for (size_t i = 0; i < len; ++i) {
    out.push_back(kHex[data[i] >> 4]);
    out.push_back(kHex[data[i] & 0x0F]);
  }
  return out;
}

bool from_hex(const std::string &hex, std::vector<uint8_t> &out) {
  size_t start = 0;
  if (hex.size() >= 2 && hex[0] == '0' && (hex[1] == 'x' || hex[1] == 'X')) {
    start = 2;
  }
  const size_t n = hex.size() - start;
  if (n % 2 != 0) return false;
  out.clear();
  out.reserve(n / 2);
  auto nibble = [](char c) -> int {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
  };
  for (size_t i = start; i < hex.size(); i += 2) {
    int hi = nibble(hex[i]);
    int lo = nibble(hex[i + 1]);
    if (hi < 0 || lo < 0) return false;
    out.push_back(static_cast<uint8_t>((hi << 4) | lo));
  }
  return true;
}

std::string to_base64url(const uint8_t *data, size_t len) {
  static constexpr char kTab[] =
      "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
  std::string out;
  out.reserve(((len + 2) / 3) * 4);
  for (size_t i = 0; i < len; i += 3) {
    const uint32_t b0 = data[i];
    const uint32_t b1 = (i + 1 < len) ? data[i + 1] : 0;
    const uint32_t b2 = (i + 2 < len) ? data[i + 2] : 0;
    out.push_back(kTab[b0 >> 2]);
    out.push_back(kTab[((b0 & 0x03) << 4) | (b1 >> 4)]);
    if (i + 1 < len) out.push_back(kTab[((b1 & 0x0F) << 2) | (b2 >> 6)]);
    if (i + 2 < len) out.push_back(kTab[b2 & 0x3F]);
  }
  return out;
}

bool from_base64url(const std::string &in, std::vector<uint8_t> &out) {
  std::string clean = in;
  while (!clean.empty() && clean.back() == '=') clean.pop_back();
  auto dec = [](char c) -> int {
    if (c >= 'A' && c <= 'Z') return c - 'A';
    if (c >= 'a' && c <= 'z') return c - 'a' + 26;
    if (c >= '0' && c <= '9') return c - '0' + 52;
    if (c == '-' || c == '+') return 62;
    if (c == '_' || c == '/') return 63;
    return -1;
  };
  out.clear();
  if (clean.size() % 4 == 1) return false;
  out.reserve((clean.size() * 3) / 4);
  for (size_t i = 0; i < clean.size(); i += 4) {
    int c0 = dec(clean[i]);
    int c1 = (i + 1 < clean.size()) ? dec(clean[i + 1]) : 0;
    int c2 = (i + 2 < clean.size()) ? dec(clean[i + 2]) : 0;
    int c3 = (i + 3 < clean.size()) ? dec(clean[i + 3]) : 0;
    if (c0 < 0 || c1 < 0 || c2 < 0 || c3 < 0) return false;
    out.push_back(static_cast<uint8_t>((c0 << 2) | (c1 >> 4)));
    if (i + 2 < clean.size()) out.push_back(static_cast<uint8_t>(((c1 & 0x0F) << 4) | (c2 >> 2)));
    if (i + 3 < clean.size()) out.push_back(static_cast<uint8_t>(((c2 & 0x03) << 6) | c3));
  }
  return true;
}

std::string to_base32_lower_nopad(const uint8_t *data, size_t len) {
  static constexpr char kTab[] = "abcdefghijklmnopqrstuvwxyz234567";
  std::string out;
  out.reserve((len * 8 + 4) / 5);
  uint32_t acc = 0;
  int bits = 0;
  for (size_t i = 0; i < len; ++i) {
    acc = (acc << 8) | data[i];
    bits += 8;
    while (bits >= 5) {
      bits -= 5;
      out.push_back(kTab[(acc >> bits) & 0x1F]);
    }
  }
  if (bits > 0) {
    out.push_back(kTab[(acc << (5 - bits)) & 0x1F]);
  }
  return out;
}

/* ============================================================================
 * SHA-256 (FIPS 180-4)
 * ============================================================================ */
namespace {

inline uint32_t rotr32(uint32_t x, uint32_t n) { return (x >> n) | (x << (32 - n)); }

constexpr uint32_t kSha256K[64] = {
    0x428a2f98u, 0x71374491u, 0xb5c0fbcfu, 0xe9b5dba5u, 0x3956c25bu, 0x59f111f1u, 0x923f82a4u, 0xab1c5ed5u,
    0xd807aa98u, 0x12835b01u, 0x243185beu, 0x550c7dc3u, 0x72be5d74u, 0x80deb1feu, 0x9bdc06a7u, 0xc19bf174u,
    0xe49b69c1u, 0xefbe4786u, 0x0fc19dc6u, 0x240ca1ccu, 0x2de92c6fu, 0x4a7484aau, 0x5cb0a9dcu, 0x76f988dau,
    0x983e5152u, 0xa831c66du, 0xb00327c8u, 0xbf597fc7u, 0xc6e00bf3u, 0xd5a79147u, 0x06ca6351u, 0x14292967u,
    0x27b70a85u, 0x2e1b2138u, 0x4d2c6dfcu, 0x53380d13u, 0x650a7354u, 0x766a0abbu, 0x81c2c92eu, 0x92722c85u,
    0xa2bfe8a1u, 0xa81a664bu, 0xc24b8b70u, 0xc76c51a3u, 0xd192e819u, 0xd6990624u, 0xf40e3585u, 0x106aa070u,
    0x19a4c116u, 0x1e376c08u, 0x2748774cu, 0x34b0bcb5u, 0x391c0cb3u, 0x4ed8aa4au, 0x5b9cca4fu, 0x682e6ff3u,
    0x748f82eeu, 0x78a5636fu, 0x84c87814u, 0x8cc70208u, 0x90befffau, 0xa4506cebu, 0xbef9a3f7u, 0xc67178f2u};

struct Sha256Ctx {
  uint32_t state[8] = {
      0x6a09e667u, 0xbb67ae85u, 0x3c6ef372u, 0xa54ff53au,
      0x510e527fu, 0x9b05688cu, 0x1f83d9abu, 0x5be0cd19u};
  uint64_t total_len = 0;
  uint8_t buf[64] = {};
  size_t buf_len = 0;

  void compress(const uint8_t block[64]) {
    uint32_t w[64];
    for (int i = 0; i < 16; ++i) {
      w[i] = (static_cast<uint32_t>(block[i * 4]) << 24) |
             (static_cast<uint32_t>(block[i * 4 + 1]) << 16) |
             (static_cast<uint32_t>(block[i * 4 + 2]) << 8) |
             static_cast<uint32_t>(block[i * 4 + 3]);
    }
    for (int i = 16; i < 64; ++i) {
      uint32_t s0 = rotr32(w[i - 15], 7) ^ rotr32(w[i - 15], 18) ^ (w[i - 15] >> 3);
      uint32_t s1 = rotr32(w[i - 2], 17) ^ rotr32(w[i - 2], 19) ^ (w[i - 2] >> 10);
      w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }
    uint32_t a = state[0], b = state[1], c = state[2], d = state[3];
    uint32_t e = state[4], f = state[5], g = state[6], h = state[7];
    for (int i = 0; i < 64; ++i) {
      uint32_t S1 = rotr32(e, 6) ^ rotr32(e, 11) ^ rotr32(e, 25);
      uint32_t ch = (e & f) ^ ((~e) & g);
      uint32_t t1 = h + S1 + ch + kSha256K[i] + w[i];
      uint32_t S0 = rotr32(a, 2) ^ rotr32(a, 13) ^ rotr32(a, 22);
      uint32_t maj = (a & b) ^ (a & c) ^ (b & c);
      uint32_t t2 = S0 + maj;
      h = g;
      g = f;
      f = e;
      e = d + t1;
      d = c;
      c = b;
      b = a;
      a = t1 + t2;
    }
    state[0] += a;
    state[1] += b;
    state[2] += c;
    state[3] += d;
    state[4] += e;
    state[5] += f;
    state[6] += g;
    state[7] += h;
  }

  void update(const uint8_t *data, size_t len) {
    total_len += len;
    size_t i = 0;
    if (buf_len > 0) {
      while (i < len && buf_len < 64) buf[buf_len++] = data[i++];
      if (buf_len == 64) {
        compress(buf);
        buf_len = 0;
      }
    }
    while (i + 64 <= len) {
      compress(data + i);
      i += 64;
    }
    while (i < len) buf[buf_len++] = data[i++];
  }

  void finish(uint8_t out[32]) {
    const uint64_t bit_len = total_len * 8;
    buf[buf_len++] = 0x80;
    if (buf_len > 56) {
      while (buf_len < 64) buf[buf_len++] = 0;
      compress(buf);
      buf_len = 0;
    }
    while (buf_len < 56) buf[buf_len++] = 0;
    for (int i = 7; i >= 0; --i) {
      buf[buf_len++] = static_cast<uint8_t>((bit_len >> (i * 8)) & 0xFF);
    }
    compress(buf);
    for (int i = 0; i < 8; ++i) {
      out[i * 4] = static_cast<uint8_t>((state[i] >> 24) & 0xFF);
      out[i * 4 + 1] = static_cast<uint8_t>((state[i] >> 16) & 0xFF);
      out[i * 4 + 2] = static_cast<uint8_t>((state[i] >> 8) & 0xFF);
      out[i * 4 + 3] = static_cast<uint8_t>(state[i] & 0xFF);
    }
  }
};

/* ============================================================================
 * SHA-512 (FIPS 180-4) — required for RFC 8032 Ed25519
 * ============================================================================ */

inline uint64_t rotr64(uint64_t x, uint64_t n) { return (x >> n) | (x << (64 - n)); }

constexpr uint64_t kSha512K[80] = {
    0x428a2f98d728ae22ULL, 0x7137449123ef65cdULL, 0xb5c0fbcfec4d3b2fULL, 0xe9b5dba58189dbbcULL,
    0x3956c25bf348b538ULL, 0x59f111f1b605d019ULL, 0x923f82a4af194f9bULL, 0xab1c5ed5da6d8118ULL,
    0xd807aa98a3030242ULL, 0x12835b0145706fbeULL, 0x243185be4ee4b28cULL, 0x550c7dc3d5ffb4e2ULL,
    0x72be5d74f27b896fULL, 0x80deb1fe3b1696b1ULL, 0x9bdc06a725c71235ULL, 0xc19bf174cf692694ULL,
    0xe49b69c19ef14ad2ULL, 0xefbe4786384f25e3ULL, 0x0fc19dc68b8cd5b5ULL, 0x240ca1cc77ac9c65ULL,
    0x2de92c6f592b0275ULL, 0x4a7484aa6ea6e483ULL, 0x5cb0a9dcbd41fbd4ULL, 0x76f988da831153b5ULL,
    0x983e5152ee66dfabULL, 0xa831c66d2db43210ULL, 0xb00327c898fb213fULL, 0xbf597fc7beef0ee4ULL,
    0xc6e00bf33da88fc2ULL, 0xd5a79147930aa725ULL, 0x06ca6351e003826fULL, 0x142929670a0e6e70ULL,
    0x27b70a8546d22ffcULL, 0x2e1b21385c26c926ULL, 0x4d2c6dfc5ac42aedULL, 0x53380d139d95b3dfULL,
    0x650a73548baf63deULL, 0x766a0abb3c77b2a8ULL, 0x81c2c92e47edaee6ULL, 0x92722c851482353bULL,
    0xa2bfe8a14cf10364ULL, 0xa81a664bbc423001ULL, 0xc24b8b70d0f89791ULL, 0xc76c51a30654be30ULL,
    0xd192e819d6ef5218ULL, 0xd69906245565a910ULL, 0xf40e35855771202aULL, 0x106aa07032bbd1b8ULL,
    0x19a4c116b8d2d0c8ULL, 0x1e376c085141ab53ULL, 0x2748774cdf8eeb99ULL, 0x34b0bcb5e19b48a8ULL,
    0x391c0cb3c5c95a63ULL, 0x4ed8aa4ae3418acbULL, 0x5b9cca4f7763e373ULL, 0x682e6ff3d6b2b8a3ULL,
    0x748f82ee5defb2fcULL, 0x78a5636f43172f60ULL, 0x84c87814a1f0ab72ULL, 0x8cc702081a6439ecULL,
    0x90befffa23631e28ULL, 0xa4506cebde82bde9ULL, 0xbef9a3f7b2c67915ULL, 0xc67178f2e372532bULL,
    0xca273eceea26619cULL, 0xd186b8c721c0c207ULL, 0xeada7dd6cde0eb1eULL, 0xf57d4f7fee6ed178ULL,
    0x06f067aa72176fbaULL, 0x0a637dc5a2c898a6ULL, 0x113f9804bef90daeULL, 0x1b710b35131c471bULL,
    0x28db77f523047d84ULL, 0x32caab7b40c72493ULL, 0x3c9ebe0a15c9bebcULL, 0x431d67c49c100d4cULL,
    0x4cc5d4becb3e42b6ULL, 0x597f299cfc657e2aULL, 0x5fcb6fab3ad6faecULL, 0x6c44198c4a475817ULL};

struct Sha512Ctx {
  uint64_t state[8] = {
      0x6a09e667f3bcc908ULL, 0xbb67ae8584caa73bULL, 0x3c6ef372fe94f82bULL, 0xa54ff53a5f1d36f1ULL,
      0x510e527fade682d1ULL, 0x9b05688c2b3e6c1fULL, 0x1f83d9abfb41bd6bULL, 0x5be0cd19137e2179ULL};
  uint64_t total_len = 0;
  uint8_t buf[128] = {};
  size_t buf_len = 0;

  void compress(const uint8_t block[128]) {
    uint64_t w[80];
    for (int i = 0; i < 16; ++i) {
      uint64_t v = 0;
      for (int j = 0; j < 8; ++j) v = (v << 8) | block[i * 8 + j];
      w[i] = v;
    }
    for (int i = 16; i < 80; ++i) {
      uint64_t s0 = rotr64(w[i - 15], 1) ^ rotr64(w[i - 15], 8) ^ (w[i - 15] >> 7);
      uint64_t s1 = rotr64(w[i - 2], 19) ^ rotr64(w[i - 2], 61) ^ (w[i - 2] >> 6);
      w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }
    uint64_t a = state[0], b = state[1], c = state[2], d = state[3];
    uint64_t e = state[4], f = state[5], g = state[6], h = state[7];
    for (int i = 0; i < 80; ++i) {
      uint64_t S1 = rotr64(e, 14) ^ rotr64(e, 18) ^ rotr64(e, 41);
      uint64_t ch = (e & f) ^ ((~e) & g);
      uint64_t t1 = h + S1 + ch + kSha512K[i] + w[i];
      uint64_t S0 = rotr64(a, 28) ^ rotr64(a, 34) ^ rotr64(a, 39);
      uint64_t maj = (a & b) ^ (a & c) ^ (b & c);
      uint64_t t2 = S0 + maj;
      h = g;
      g = f;
      f = e;
      e = d + t1;
      d = c;
      c = b;
      b = a;
      a = t1 + t2;
    }
    state[0] += a;
    state[1] += b;
    state[2] += c;
    state[3] += d;
    state[4] += e;
    state[5] += f;
    state[6] += g;
    state[7] += h;
  }

  void update(const uint8_t *data, size_t len) {
    total_len += len;
    size_t i = 0;
    if (buf_len > 0) {
      while (i < len && buf_len < 128) buf[buf_len++] = data[i++];
      if (buf_len == 128) {
        compress(buf);
        buf_len = 0;
      }
    }
    while (i + 128 <= len) {
      compress(data + i);
      i += 128;
    }
    while (i < len) buf[buf_len++] = data[i++];
  }

  void finish(uint8_t out[64]) {
    const uint64_t bit_len_lo = total_len << 3;
    const uint64_t bit_len_hi = total_len >> 61;
    buf[buf_len++] = 0x80;
    if (buf_len > 112) {
      while (buf_len < 128) buf[buf_len++] = 0;
      compress(buf);
      buf_len = 0;
    }
    while (buf_len < 112) buf[buf_len++] = 0;
    for (int i = 7; i >= 0; --i) buf[buf_len++] = static_cast<uint8_t>((bit_len_hi >> (i * 8)) & 0xFF);
    for (int i = 7; i >= 0; --i) buf[buf_len++] = static_cast<uint8_t>((bit_len_lo >> (i * 8)) & 0xFF);
    compress(buf);
    for (int i = 0; i < 8; ++i) {
      for (int j = 0; j < 8; ++j) {
        out[i * 8 + j] = static_cast<uint8_t>((state[i] >> ((7 - j) * 8)) & 0xFF);
      }
    }
  }
};

/* ============================================================================
 * AES-256 + NIST SP 800-38D GCM
 * ============================================================================ */

constexpr uint8_t kAesSbox[256] = {
    0x63,0x7c,0x77,0x7b,0xf2,0x6b,0x6f,0xc5,0x30,0x01,0x67,0x2b,0xfe,0xd7,0xab,0x76,
    0xca,0x82,0xc9,0x7d,0xfa,0x59,0x47,0xf0,0xad,0xd4,0xa2,0xaf,0x9c,0xa4,0x72,0xc0,
    0xb7,0xfd,0x93,0x26,0x36,0x3f,0xf7,0xcc,0x34,0xa5,0xe5,0xf1,0x71,0xd8,0x31,0x15,
    0x04,0xc7,0x23,0xc3,0x18,0x96,0x05,0x9a,0x07,0x12,0x80,0xe2,0xeb,0x27,0xb2,0x75,
    0x09,0x83,0x2c,0x1a,0x1b,0x6e,0x5a,0xa0,0x52,0x3b,0xd6,0xb3,0x29,0xe3,0x2f,0x84,
    0x53,0xd1,0x00,0xed,0x20,0xfc,0xb1,0x5b,0x6a,0xcb,0xbe,0x39,0x4a,0x4c,0x58,0xcf,
    0xd0,0xef,0xaa,0xfb,0x43,0x4d,0x33,0x85,0x45,0xf9,0x02,0x7f,0x50,0x3c,0x9f,0xa8,
    0x51,0xa3,0x40,0x8f,0x92,0x9d,0x38,0xf5,0xbc,0xb6,0xda,0x21,0x10,0xff,0xf3,0xd2,
    0xcd,0x0c,0x13,0xec,0x5f,0x97,0x44,0x17,0xc4,0xa7,0x7e,0x3d,0x64,0x5d,0x19,0x73,
    0x60,0x81,0x4f,0xdc,0x22,0x2a,0x90,0x88,0x46,0xee,0xb8,0x14,0xde,0x5e,0x0b,0xdb,
    0xe0,0x32,0x3a,0x0a,0x49,0x06,0x24,0x5c,0xc2,0xd3,0xac,0x62,0x91,0x95,0xe4,0x79,
    0xe7,0xc8,0x37,0x6d,0x8d,0xd5,0x4e,0xa9,0x6c,0x56,0xf4,0xea,0x65,0x7a,0xae,0x08,
    0xba,0x78,0x25,0x2e,0x1c,0xa6,0xb4,0xc6,0xe8,0xdd,0x74,0x1f,0x4b,0xbd,0x8b,0x8a,
    0x70,0x3e,0xb5,0x66,0x48,0x03,0xf6,0x0e,0x61,0x35,0x57,0xb9,0x86,0xc1,0x1d,0x9e,
    0xe1,0xf8,0x98,0x11,0x69,0xd9,0x8e,0x94,0x9b,0x1e,0x87,0xe9,0xce,0x55,0x28,0xdf,
    0x8c,0xa1,0x89,0x0d,0xbf,0xe6,0x42,0x68,0x41,0x99,0x2d,0x0f,0xb0,0x54,0xbb,0x16};

inline uint8_t xtime(uint8_t x) { return static_cast<uint8_t>((x << 1) ^ ((x & 0x80) ? 0x1B : 0x00)); }

struct Aes256Key {
  uint8_t rk[240];  // 15 round keys * 16 bytes

  void init(const uint8_t key[32]) {
    std::memcpy(rk, key, 32);
    static constexpr uint8_t rcon[8] = {0x00, 0x01, 0x02, 0x04, 0x08, 0x10, 0x20, 0x40};
    int bytes_gen = 32;
    int rcon_i = 1;
    uint8_t temp[4];
    while (bytes_gen < 240) {
      std::memcpy(temp, rk + bytes_gen - 4, 4);
      if (bytes_gen % 32 == 0) {
        uint8_t t = temp[0];
        temp[0] = kAesSbox[temp[1]] ^ rcon[rcon_i++];
        temp[1] = kAesSbox[temp[2]];
        temp[2] = kAesSbox[temp[3]];
        temp[3] = kAesSbox[t];
      } else if (bytes_gen % 32 == 16) {
        for (int i = 0; i < 4; ++i) temp[i] = kAesSbox[temp[i]];
      }
      for (int i = 0; i < 4; ++i) {
        rk[bytes_gen] = rk[bytes_gen - 32] ^ temp[i];
        ++bytes_gen;
      }
    }
  }

  void encrypt_block(const uint8_t in[16], uint8_t out[16]) const {
    uint8_t s[16];
    for (int i = 0; i < 16; ++i) s[i] = in[i] ^ rk[i];
    for (int round = 1; round <= 14; ++round) {
      uint8_t t[16];
      // SubBytes + ShiftRows
      t[0] = kAesSbox[s[0]];   t[1] = kAesSbox[s[5]];   t[2] = kAesSbox[s[10]];  t[3] = kAesSbox[s[15]];
      t[4] = kAesSbox[s[4]];   t[5] = kAesSbox[s[9]];   t[6] = kAesSbox[s[14]];  t[7] = kAesSbox[s[3]];
      t[8] = kAesSbox[s[8]];   t[9] = kAesSbox[s[13]];  t[10] = kAesSbox[s[2]];  t[11] = kAesSbox[s[7]];
      t[12] = kAesSbox[s[12]]; t[13] = kAesSbox[s[1]];  t[14] = kAesSbox[s[6]];  t[15] = kAesSbox[s[11]];
      if (round < 14) {
        // MixColumns
        for (int c = 0; c < 4; ++c) {
          uint8_t a0 = t[c * 4], a1 = t[c * 4 + 1], a2 = t[c * 4 + 2], a3 = t[c * 4 + 3];
          uint8_t xr = a0 ^ a1 ^ a2 ^ a3;
          s[c * 4] = a0 ^ xr ^ xtime(a0 ^ a1);
          s[c * 4 + 1] = a1 ^ xr ^ xtime(a1 ^ a2);
          s[c * 4 + 2] = a2 ^ xr ^ xtime(a2 ^ a3);
          s[c * 4 + 3] = a3 ^ xr ^ xtime(a3 ^ a0);
        }
      } else {
        std::memcpy(s, t, 16);
      }
      const uint8_t *rkp = rk + round * 16;
      for (int i = 0; i < 16; ++i) s[i] ^= rkp[i];
    }
    std::memcpy(out, s, 16);
  }
};

void gcm_mult(const uint8_t X[16], const uint8_t Y[16], uint8_t out[16]) {
  uint8_t Z[16] = {};
  uint8_t V[16];
  std::memcpy(V, Y, 16);
  for (int i = 0; i < 16; ++i) {
    for (int bit = 7; bit >= 0; --bit) {
      if ((X[i] >> bit) & 1) {
        for (int j = 0; j < 16; ++j) Z[j] ^= V[j];
      }
      const bool lsb = (V[15] & 1) != 0;
      for (int j = 15; j > 0; --j) V[j] = static_cast<uint8_t>((V[j] >> 1) | ((V[j - 1] & 1) << 7));
      V[0] >>= 1;
      if (lsb) V[0] ^= 0xE1;
    }
  }
  std::memcpy(out, Z, 16);
}

void ghash_update(uint8_t acc[16], const uint8_t H[16], const uint8_t *data, size_t len) {
  size_t off = 0;
  while (off < len) {
    uint8_t block[16] = {};
    const size_t n = std::min<size_t>(16, len - off);
    std::memcpy(block, data + off, n);
    for (int i = 0; i < 16; ++i) acc[i] ^= block[i];
    uint8_t prod[16];
    gcm_mult(acc, H, prod);
    std::memcpy(acc, prod, 16);
    off += n;
  }
}

void gcm_inc32(uint8_t ctr[16]) {
  uint32_t v = (static_cast<uint32_t>(ctr[12]) << 24) |
               (static_cast<uint32_t>(ctr[13]) << 16) |
               (static_cast<uint32_t>(ctr[14]) << 8) |
               static_cast<uint32_t>(ctr[15]);
  ++v;
  ctr[12] = static_cast<uint8_t>((v >> 24) & 0xFF);
  ctr[13] = static_cast<uint8_t>((v >> 16) & 0xFF);
  ctr[14] = static_cast<uint8_t>((v >> 8) & 0xFF);
  ctr[15] = static_cast<uint8_t>(v & 0xFF);
}

/* ============================================================================
 * Curve25519 / X25519 (RFC 7748) & Ed25519 (RFC 8032)
 * Public-domain TweetNaCl field & Edwards group arithmetic (16-limb 64-bit)
 * ============================================================================ */

using gf = int64_t[16];

constexpr gf kGf0 = {0};
constexpr gf kGf1 = {1};
constexpr gf kD = {
    0x78a3, 0x1359, 0x4dca, 0x75eb, 0xd8ab, 0x4141, 0x0a4d, 0x0070,
    0xe898, 0x7779, 0x4079, 0x8cc7, 0xfe73, 0x2b6f, 0x6cee, 0x5203};
constexpr gf kD2 = {
    0xf159, 0x26b2, 0x9b94, 0xebd6, 0xb156, 0x8283, 0x149a, 0x00e0,
    0xd130, 0xeef3, 0x80f2, 0x198e, 0xfce7, 0x56df, 0xd9dc, 0x2406};
constexpr gf kX = {
    0xd51a, 0x8f25, 0x2d60, 0xc956, 0xa7b2, 0x9525, 0xc760, 0x692c,
    0xdc5c, 0xfdd6, 0xe231, 0xc0a4, 0x53fe, 0xcd6e, 0x36d3, 0x2169};
constexpr gf kY = {
    0x6658, 0x6666, 0x6666, 0x6666, 0x6666, 0x6666, 0x6666, 0x6666,
    0x6666, 0x6666, 0x6666, 0x6666, 0x6666, 0x6666, 0x6666, 0x6666};
constexpr gf kI = {
    0xa0b0, 0x4a0e, 0x1b27, 0xc4ee, 0xe478, 0xad2f, 0x1806, 0x2f43,
    0xd7a7, 0x3dfb, 0x0099, 0x2b4d, 0xdf0b, 0x4fc1, 0x2480, 0x2b83};
constexpr gf k121665 = {0xDB41, 1};

void set25519(gf r, const gf a) {
  for (int i = 0; i < 16; ++i) r[i] = a[i];
}

void car25519(gf o) {
  for (int i = 0; i < 16; ++i) {
    o[i] += (1LL << 16);
    int64_t c = o[i] >> 16;
    o[(i + 1) * (i < 15)] += c - 1 + 37 * (c - 1) * (i == 15);
    o[i] -= c << 16;
  }
}

void sel25519(gf p, gf q, int b) {
  int64_t c = ~(b - 1);
  for (int i = 0; i < 16; ++i) {
    int64_t t = c & (p[i] ^ q[i]);
    p[i] ^= t;
    q[i] ^= t;
  }
}

void pack25519(uint8_t *o, const gf n) {
  gf m, t;
  for (int i = 0; i < 16; ++i) t[i] = n[i];
  car25519(t);
  car25519(t);
  car25519(t);
  for (int j = 0; j < 2; ++j) {
    m[0] = t[0] - 0xffed;
    for (int i = 1; i < 15; ++i) {
      m[i] = t[i] - 0xffff - ((m[i - 1] >> 16) & 1);
      m[i - 1] &= 0xffff;
    }
    m[15] = t[15] - 0x7fff - ((m[14] >> 16) & 1);
    int b = static_cast<int>((m[15] >> 16) & 1);
    m[14] &= 0xffff;
    sel25519(t, m, 1 - b);
  }
  for (int i = 0; i < 16; ++i) {
    o[2 * i] = static_cast<uint8_t>(t[i] & 0xff);
    o[2 * i + 1] = static_cast<uint8_t>(t[i] >> 8);
  }
}

int neq25519(const gf a, const gf b) {
  uint8_t c[32], d[32];
  pack25519(c, a);
  pack25519(d, b);
  uint32_t diff = 0;
  for (int i = 0; i < 32; ++i) diff |= static_cast<uint32_t>(c[i] ^ d[i]);
  return diff != 0 ? 1 : 0;
}

uint8_t par25519(const gf a) {
  uint8_t d[32];
  pack25519(d, a);
  return d[0] & 1;
}

void unpack25519(gf o, const uint8_t *n) {
  for (int i = 0; i < 16; ++i) o[i] = n[2 * i] + (static_cast<int64_t>(n[2 * i + 1]) << 8);
  o[15] &= 0x7fff;
}

void A(gf o, const gf a, const gf b) {
  for (int i = 0; i < 16; ++i) o[i] = a[i] + b[i];
}

void Z(gf o, const gf a, const gf b) {
  for (int i = 0; i < 16; ++i) o[i] = a[i] - b[i];
}

void M(gf o, const gf a, const gf b) {
  int64_t t[31] = {};
  for (int i = 0; i < 16; ++i) {
    for (int j = 0; j < 16; ++j) t[i + j] += a[i] * b[j];
  }
  for (int i = 0; i < 15; ++i) t[i] += 38 * t[i + 16];
  for (int i = 0; i < 16; ++i) o[i] = t[i];
  car25519(o);
  car25519(o);
}

void S(gf o, const gf a) { M(o, a, a); }

void inv25519(gf o, const gf i) {
  gf c;
  for (int a = 0; a < 16; ++a) c[a] = i[a];
  for (int a = 253; a >= 0; --a) {
    S(c, c);
    if (a != 2 && a != 4) M(c, c, i);
  }
  for (int a = 0; a < 16; ++a) o[a] = c[a];
}

void pow2523(gf o, const gf i) {
  gf c;
  for (int a = 0; a < 16; ++a) c[a] = i[a];
  for (int a = 250; a >= 0; --a) {
    S(c, c);
    if (a != 1) M(c, c, i);
  }
  for (int a = 0; a < 16; ++a) o[a] = c[a];
}

void ed_add(gf p[4], gf q[4]) {
  gf a, b, c, d, t, e, f, g, h;
  Z(a, p[1], p[0]);
  Z(t, q[1], q[0]);
  M(a, a, t);
  A(b, p[0], p[1]);
  A(t, q[0], q[1]);
  M(b, b, t);
  M(c, p[3], q[3]);
  M(c, c, kD2);
  M(d, p[2], q[2]);
  A(d, d, d);
  Z(e, b, a);
  Z(f, d, c);
  A(g, d, c);
  A(h, b, a);
  M(p[0], e, f);
  M(p[1], h, g);
  M(p[2], g, f);
  M(p[3], e, h);
}

void cswap(gf p[4], gf q[4], uint8_t b) {
  for (int i = 0; i < 4; ++i) sel25519(p[i], q[i], b);
}

void pack_point(uint8_t *r, gf p[4]) {
  gf tx, ty, zi;
  inv25519(zi, p[2]);
  M(tx, p[0], zi);
  M(ty, p[1], zi);
  pack25519(r, ty);
  r[31] ^= static_cast<uint8_t>(par25519(tx) << 7);
}

void scalarmult_ed(gf p[4], gf q[4], const uint8_t *s) {
  set25519(p[0], kGf0);
  set25519(p[1], kGf1);
  set25519(p[2], kGf1);
  set25519(p[3], kGf0);
  for (int i = 255; i >= 0; --i) {
    uint8_t b = (s[i / 8] >> (i & 7)) & 1;
    cswap(p, q, b);
    ed_add(q, p);
    ed_add(p, p);
    cswap(p, q, b);
  }
}

void scalarbase_ed(gf p[4], const uint8_t *s) {
  gf q[4];
  set25519(q[0], kX);
  set25519(q[1], kY);
  set25519(q[2], kGf1);
  M(q[3], kX, kY);
  scalarmult_ed(p, q, s);
}

constexpr uint64_t kEdL[32] = {
    0xed, 0xd3, 0xf5, 0x5c, 0x1a, 0x63, 0x12, 0x58,
    0xd6, 0x9c, 0xf7, 0xa2, 0xde, 0xf9, 0xde, 0x14,
    0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x10};

void modL(uint8_t *r, int64_t x[64]) {
  for (int i = 63; i >= 32; --i) {
    int64_t carry = 0;
    for (int j = i - 32; j < i - 12; ++j) {
      x[j] += carry - 16 * x[i] * static_cast<int64_t>(kEdL[j - (i - 32)]);
      carry = (x[j] + 128) >> 8;
      x[j] -= carry << 8;
    }
    x[i - 12] += carry;
    x[i] = 0;
  }
  int64_t carry = 0;
  for (int j = 0; j < 32; ++j) {
    x[j] += carry - (x[31] >> 4) * static_cast<int64_t>(kEdL[j]);
    carry = x[j] >> 8;
    x[j] &= 255;
  }
  for (int j = 0; j < 32; ++j) x[j] -= carry * static_cast<int64_t>(kEdL[j]);
  for (int i = 0; i < 32; ++i) {
    x[i + 1] += x[i] >> 8;
    r[i] = static_cast<uint8_t>(x[i] & 255);
  }
}

void reduce_scalar(uint8_t r[64]) {
  int64_t x[64];
  for (int i = 0; i < 64; ++i) x[i] = static_cast<uint64_t>(r[i]);
  for (int i = 0; i < 64; ++i) r[i] = 0;
  modL(r, x);
}

int unpackneg(gf r[4], const uint8_t p[32]) {
  gf t, chk, num, den, den2, den4, den6;
  set25519(r[2], kGf1);
  unpack25519(r[1], p);
  S(num, r[1]);
  M(den, num, kD);
  Z(num, num, r[2]);
  A(den, r[2], den);

  S(den2, den);
  S(den4, den2);
  M(den6, den4, den2);
  M(t, den6, num);
  M(t, t, den);

  pow2523(t, t);
  M(t, t, num);
  M(t, t, den);
  M(t, t, den);
  M(r[0], t, den);

  S(chk, r[0]);
  M(chk, chk, den);
  if (neq25519(chk, num)) M(r[0], r[0], kI);

  S(chk, r[0]);
  M(chk, chk, den);
  if (neq25519(chk, num)) return -1;

  if (par25519(r[0]) == (p[31] >> 7)) Z(r[0], kGf0, r[0]);
  M(r[3], r[0], r[1]);
  return 0;
}

bool scalar_is_canonical(const uint8_t s[32]) {
  // Reject S >= L per RFC 8032 §5.1.7
  for (int i = 31; i >= 0; --i) {
    if (s[i] < kEdL[i]) return true;
    if (s[i] > kEdL[i]) return false;
  }
  return false;
}

}  // namespace

void sha256_raw(const uint8_t *data, size_t len, uint8_t out[32]) {
  Sha256Ctx ctx;
  if (data && len > 0) ctx.update(data, len);
  ctx.finish(out);
}

void sha512_raw(const uint8_t *data, size_t len, uint8_t out[64]) {
  Sha512Ctx ctx;
  if (data && len > 0) ctx.update(data, len);
  ctx.finish(out);
}

void hmac_sha256(
    const uint8_t *key,
    size_t key_len,
    const uint8_t *data,
    size_t data_len,
    uint8_t out[32]) {
  uint8_t kblock[64] = {};
  if (key_len > 64) {
    sha256_raw(key, key_len, kblock);
  } else if (key && key_len > 0) {
    std::memcpy(kblock, key, key_len);
  }
  uint8_t ipad[64], opad[64];
  for (int i = 0; i < 64; ++i) {
    ipad[i] = kblock[i] ^ 0x36;
    opad[i] = kblock[i] ^ 0x5c;
  }
  Sha256Ctx inner;
  inner.update(ipad, 64);
  if (data && data_len > 0) inner.update(data, data_len);
  uint8_t inner_hash[32];
  inner.finish(inner_hash);

  Sha256Ctx outer;
  outer.update(opad, 64);
  outer.update(inner_hash, 32);
  outer.finish(out);
}

void hkdf_sha256(
    const uint8_t *salt,
    size_t salt_len,
    const uint8_t *ikm,
    size_t ikm_len,
    const uint8_t *info,
    size_t info_len,
    uint8_t *okm,
    size_t okm_len) {
  uint8_t zero_salt[32] = {};
  uint8_t prk[32];
  if (salt && salt_len > 0) {
    hmac_sha256(salt, salt_len, ikm, ikm_len, prk);
  } else {
    hmac_sha256(zero_salt, 32, ikm, ikm_len, prk);
  }
  uint8_t prev[32] = {};
  size_t prev_len = 0;
  size_t pos = 0;
  uint8_t counter = 1;
  while (pos < okm_len) {
    std::vector<uint8_t> buf;
    buf.reserve(prev_len + info_len + 1);
    if (prev_len > 0) buf.insert(buf.end(), prev, prev + prev_len);
    if (info && info_len > 0) buf.insert(buf.end(), info, info + info_len);
    buf.push_back(counter++);
    hmac_sha256(prk, 32, buf.data(), buf.size(), prev);
    prev_len = 32;
    const size_t n = std::min<size_t>(32, okm_len - pos);
    std::memcpy(okm + pos, prev, n);
    pos += n;
  }
}

bool aes256_gcm_encrypt(
    const uint8_t key[32],
    const uint8_t nonce[12],
    const uint8_t *aad,
    size_t aad_len,
    const uint8_t *plaintext,
    size_t plaintext_len,
    std::vector<uint8_t> &out_ciphertext_plus_tag) {
  Aes256Key aes;
  aes.init(key);

  uint8_t zero[16] = {};
  uint8_t H[16];
  aes.encrypt_block(zero, H);

  uint8_t j0[16] = {};
  std::memcpy(j0, nonce, 12);
  j0[15] = 1;

  uint8_t ctr[16];
  std::memcpy(ctr, j0, 16);

  out_ciphertext_plus_tag.resize(plaintext_len + 16);
  size_t off = 0;
  while (off < plaintext_len) {
    gcm_inc32(ctr);
    uint8_t ks[16];
    aes.encrypt_block(ctr, ks);
    const size_t n = std::min<size_t>(16, plaintext_len - off);
    for (size_t i = 0; i < n; ++i) {
      out_ciphertext_plus_tag[off + i] = plaintext[off + i] ^ ks[i];
    }
    off += n;
  }

  uint8_t s[16] = {};
  if (aad && aad_len > 0) ghash_update(s, H, aad, aad_len);
  if (plaintext_len > 0) ghash_update(s, H, out_ciphertext_plus_tag.data(), plaintext_len);

  uint8_t len_block[16];
  const uint64_t aad_bits = static_cast<uint64_t>(aad_len) * 8;
  const uint64_t ct_bits = static_cast<uint64_t>(plaintext_len) * 8;
  for (int i = 0; i < 8; ++i) {
    len_block[i] = static_cast<uint8_t>((aad_bits >> ((7 - i) * 8)) & 0xFF);
    len_block[8 + i] = static_cast<uint8_t>((ct_bits >> ((7 - i) * 8)) & 0xFF);
  }
  ghash_update(s, H, len_block, 16);

  uint8_t tag_mask[16];
  aes.encrypt_block(j0, tag_mask);
  for (int i = 0; i < 16; ++i) {
    out_ciphertext_plus_tag[plaintext_len + i] = s[i] ^ tag_mask[i];
  }
  return true;
}

bool aes256_gcm_decrypt(
    const uint8_t key[32],
    const uint8_t nonce[12],
    const uint8_t *aad,
    size_t aad_len,
    const uint8_t *ciphertext_plus_tag,
    size_t ciphertext_plus_tag_len,
    std::vector<uint8_t> &out_plaintext) {
  if (!ciphertext_plus_tag || ciphertext_plus_tag_len < 16) return false;
  const size_t ct_len = ciphertext_plus_tag_len - 16;
  const uint8_t *given_tag = ciphertext_plus_tag + ct_len;

  Aes256Key aes;
  aes.init(key);

  uint8_t zero[16] = {};
  uint8_t H[16];
  aes.encrypt_block(zero, H);

  uint8_t j0[16] = {};
  std::memcpy(j0, nonce, 12);
  j0[15] = 1;

  uint8_t s[16] = {};
  if (aad && aad_len > 0) ghash_update(s, H, aad, aad_len);
  if (ct_len > 0) ghash_update(s, H, ciphertext_plus_tag, ct_len);

  uint8_t len_block[16];
  const uint64_t aad_bits = static_cast<uint64_t>(aad_len) * 8;
  const uint64_t ct_bits = static_cast<uint64_t>(ct_len) * 8;
  for (int i = 0; i < 8; ++i) {
    len_block[i] = static_cast<uint8_t>((aad_bits >> ((7 - i) * 8)) & 0xFF);
    len_block[8 + i] = static_cast<uint8_t>((ct_bits >> ((7 - i) * 8)) & 0xFF);
  }
  ghash_update(s, H, len_block, 16);

  uint8_t tag_mask[16];
  aes.encrypt_block(j0, tag_mask);
  uint8_t diff = 0;
  for (int i = 0; i < 16; ++i) {
    diff |= static_cast<uint8_t>((s[i] ^ tag_mask[i]) ^ given_tag[i]);
  }
  if (diff != 0) return false;

  uint8_t ctr[16];
  std::memcpy(ctr, j0, 16);
  out_plaintext.resize(ct_len);
  size_t off = 0;
  while (off < ct_len) {
    gcm_inc32(ctr);
    uint8_t ks[16];
    aes.encrypt_block(ctr, ks);
    const size_t n = std::min<size_t>(16, ct_len - off);
    for (size_t i = 0; i < n; ++i) {
      out_plaintext[off + i] = ciphertext_plus_tag[off + i] ^ ks[i];
    }
    off += n;
  }
  return true;
}

void ed25519_public_key_raw(const uint8_t seed[32], uint8_t out_pub[32]) {
  uint8_t h[64];
  sha512_raw(seed, 32, h);
  h[0] &= 248;
  h[31] &= 127;
  h[31] |= 64;
  gf p[4];
  scalarbase_ed(p, h);
  pack_point(out_pub, p);
}

void ed25519_sign_raw(
    const uint8_t seed[32],
    const uint8_t *msg,
    size_t msg_len,
    uint8_t out_sig[64]) {
  uint8_t az[64];
  sha512_raw(seed, 32, az);
  az[0] &= 248;
  az[31] &= 127;
  az[31] |= 64;

  uint8_t pk[32];
  gf p[4];
  scalarbase_ed(p, az);
  pack_point(pk, p);

  Sha512Ctx r_ctx;
  r_ctx.update(az + 32, 32);
  if (msg && msg_len > 0) r_ctx.update(msg, msg_len);
  uint8_t r[64];
  r_ctx.finish(r);
  reduce_scalar(r);

  scalarbase_ed(p, r);
  pack_point(out_sig, p);

  Sha512Ctx k_ctx;
  k_ctx.update(out_sig, 32);
  k_ctx.update(pk, 32);
  if (msg && msg_len > 0) k_ctx.update(msg, msg_len);
  uint8_t hram[64];
  k_ctx.finish(hram);
  reduce_scalar(hram);

  int64_t x[64] = {};
  for (int i = 0; i < 32; ++i) x[i] = static_cast<int64_t>(r[i]);
  for (int i = 0; i < 32; ++i) {
    for (int j = 0; j < 32; ++j) {
      x[i + j] += static_cast<int64_t>(hram[i]) * static_cast<int64_t>(az[j]);
    }
  }
  modL(out_sig + 32, x);
}

bool ed25519_verify_raw(
    const uint8_t pub[32],
    const uint8_t *msg,
    size_t msg_len,
    const uint8_t sig[64]) {
  if (!scalar_is_canonical(sig + 32)) return false;
  gf p[4], q[4];
  if (unpackneg(q, pub) != 0) return false;

  Sha512Ctx h_ctx;
  h_ctx.update(sig, 32);
  h_ctx.update(pub, 32);
  if (msg && msg_len > 0) h_ctx.update(msg, msg_len);
  uint8_t h[64];
  h_ctx.finish(h);
  reduce_scalar(h);

  scalarmult_ed(p, q, h);
  scalarbase_ed(q, sig + 32);
  ed_add(p, q);
  uint8_t check[32];
  pack_point(check, p);

  uint8_t diff = 0;
  for (int i = 0; i < 32; ++i) diff |= static_cast<uint8_t>(check[i] ^ sig[i]);
  return diff == 0;
}

void x25519_scalarmult(
    const uint8_t priv[32],
    const uint8_t peer_pub[32],
    uint8_t out_shared[32]) {
  uint8_t z[32];
  std::memcpy(z, priv, 32);
  z[0] &= 248;
  z[31] &= 127;
  z[31] |= 64;

  gf x, a, b, c, d, e, f;
  unpack25519(x, peer_pub);
  set25519(a, kGf1);
  set25519(b, x);
  set25519(c, kGf0);
  set25519(d, kGf1);

  for (int i = 254; i >= 0; --i) {
    int r = (z[i >> 3] >> (i & 7)) & 1;
    sel25519(a, b, r);
    sel25519(c, d, r);
    A(e, a, c);
    Z(a, a, c);
    A(c, b, d);
    Z(b, b, d);
    S(d, e);
    S(f, a);
    M(a, c, a);
    M(c, b, e);
    A(e, a, c);
    Z(a, a, c);
    S(b, a);
    Z(c, d, f);
    M(a, c, k121665);
    A(a, a, d);
    M(c, c, a);
    M(a, d, f);
    M(d, b, x);
    S(b, e);
    sel25519(a, b, r);
    sel25519(c, d, r);
  }
  inv25519(c, c);
  M(a, a, c);
  pack25519(out_shared, a);
}

void x25519_scalarmult_base(const uint8_t priv[32], uint8_t out_pub[32]) {
  uint8_t basepoint[32] = {9};
  x25519_scalarmult(priv, basepoint, out_pub);
}

std::string compute_cidv1_raw_sha256(const uint8_t *data, size_t len) {
  uint8_t digest[32];
  sha256_raw(data, len, digest);
  // CIDv1 (0x01) + raw codec (0x55) + multihash sha2-256 (0x12, 0x20) + 32 bytes
  uint8_t cid_bytes[36];
  cid_bytes[0] = 0x01;
  cid_bytes[1] = 0x55;
  cid_bytes[2] = 0x12;
  cid_bytes[3] = 0x20;
  std::memcpy(cid_bytes + 4, digest, 32);
  return std::string("b") + to_base32_lower_nopad(cid_bytes, sizeof(cid_bytes));
}

}  // namespace sdn::core

extern "C" {

void sdn_buffer_free(sdn_buffer_t *buf) {
  if (!buf) return;
  if (buf->data) {
    std::free(buf->data);
    buf->data = nullptr;
  }
  buf->len = 0;
}

const char *sdn_status_string(sdn_status_t status) {
  switch (status) {
    case SDN_OK: return "ok";
    case SDN_ERR_INVALID_ARG: return "invalid argument";
    case SDN_ERR_MALFORMED_BUFFER: return "malformed FlatBuffer";
    case SDN_ERR_BAD_ROOT_SIGNATURE: return "root signature verification failed";
    case SDN_ERR_BAD_DEVICE_SIGNATURE: return "device countersignature verification failed";
    case SDN_ERR_EXPIRED: return "certificate expired or not yet valid";
    case SDN_ERR_STALE_REVISION: return "stale monotonic revision";
    case SDN_ERR_OPSEC_LOCAL_ONLY: return "OPSEC gate blocked emission in LOCAL_ONLY mode";
    case SDN_ERR_OPSEC_E2EE_REQUIRED: return "OPSEC gate refused EXACT coordinates outside private E2EE compartment";
    case SDN_ERR_CRYPTO_AUTH_FAILED: return "cryptographic authentication failed";
    case SDN_ERR_UNSUPPORTED_ALG: return "unsupported cryptographic algorithm";
    case SDN_ERR_NO_VERIFICATION_CHAIN: return "vCard missing mandatory verification chain";
    case SDN_ERR_BUFFER_TOO_SMALL: return "output buffer too small";
    case SDN_ERR_KINEMATIC_SPOOF: return "kinematic plausibility violation detected";
    case SDN_ERR_INTERNAL: return "internal error";
    case SDN_ERR_NOT_FOUND: return "record not found";
  }
  return "unknown error";
}

sdn_status_t sdn_sha256(const uint8_t *data, size_t len, uint8_t out_hash[32]) {
  if (!out_hash || (len > 0 && !data)) return SDN_ERR_INVALID_ARG;
  sdn::core::sha256_raw(data, len, out_hash);
  return SDN_OK;
}

sdn_status_t sdn_ed25519_public_key(const uint8_t seed[32], uint8_t out_pub[32]) {
  if (!seed || !out_pub) return SDN_ERR_INVALID_ARG;
  sdn::core::ed25519_public_key_raw(seed, out_pub);
  return SDN_OK;
}

sdn_status_t sdn_ed25519_sign(
    const uint8_t seed[32],
    const uint8_t *msg,
    size_t msg_len,
    uint8_t out_sig[64]) {
  if (!seed || !out_sig || (msg_len > 0 && !msg)) return SDN_ERR_INVALID_ARG;
  sdn::core::ed25519_sign_raw(seed, msg, msg_len, out_sig);
  return SDN_OK;
}

bool sdn_ed25519_verify(
    const uint8_t pub[32],
    const uint8_t *msg,
    size_t msg_len,
    const uint8_t sig[64]) {
  if (!pub || !sig || (msg_len > 0 && !msg)) return false;
  return sdn::core::ed25519_verify_raw(pub, msg, msg_len, sig);
}

sdn_status_t sdn_x25519_public_key(const uint8_t priv[32], uint8_t out_pub[32]) {
  if (!priv || !out_pub) return SDN_ERR_INVALID_ARG;
  sdn::core::x25519_scalarmult_base(priv, out_pub);
  return SDN_OK;
}

sdn_status_t sdn_x25519_shared_secret(
    const uint8_t priv[32],
    const uint8_t peer_pub[32],
    uint8_t out_shared[32]) {
  if (!priv || !peer_pub || !out_shared) return SDN_ERR_INVALID_ARG;
  sdn::core::x25519_scalarmult(priv, peer_pub, out_shared);
  return SDN_OK;
}

sdn_status_t sdn_cidv1_raw_sha256(
    const uint8_t *data,
    size_t len,
    char *out_cid,
    size_t out_cid_cap) {
  if (!out_cid || out_cid_cap == 0 || (len > 0 && !data)) return SDN_ERR_INVALID_ARG;
  const std::string cid = sdn::core::compute_cidv1_raw_sha256(data, len);
  if (cid.size() + 1 > out_cid_cap) return SDN_ERR_BUFFER_TOO_SMALL;
  std::memcpy(out_cid, cid.data(), cid.size() + 1);
  return SDN_OK;
}

sdn_status_t sdn_derive_sas(
    const uint8_t *transcript,
    size_t transcript_len,
    sdn_sas_t *out_sas) {
  if (!out_sas || (transcript_len > 0 && !transcript)) return SDN_ERR_INVALID_ARG;
  static constexpr char kDomain[] = "SDN-SAS-V1";
  std::vector<uint8_t> preimage;
  preimage.reserve(sizeof(kDomain) + transcript_len);
  preimage.insert(preimage.end(), kDomain, kDomain + sizeof(kDomain));  // includes trailing NUL
  if (transcript && transcript_len > 0) {
    preimage.insert(preimage.end(), transcript, transcript + transcript_len);
  }
  sdn::core::sha256_raw(preimage.data(), preimage.size(), out_sas->digest);

  const uint32_t num_raw = (static_cast<uint32_t>(out_sas->digest[0]) << 24) |
                           (static_cast<uint32_t>(out_sas->digest[1]) << 16) |
                           (static_cast<uint32_t>(out_sas->digest[2]) << 8) |
                           static_cast<uint32_t>(out_sas->digest[3]);
  std::snprintf(out_sas->numeric_6, sizeof(out_sas->numeric_6), "%06u", num_raw % 1000000u);

  static constexpr const char *kEmoji[32] = {
      "\xF0\x9F\x9B\xB0", "\xF0\x9F\x9A\x80", "\xF0\x9F\x8C\x8D", "\xF0\x9F\x93\xA1",
      "\xF0\x9F\xA7\xAD", "\xF0\x9F\x94\x90", "\xF0\x9F\x9B\xA1", "\xE2\x9A\xA1",
      "\xF0\x9F\x94\xAD", "\xF0\x9F\x8C\x99", "\xE2\x98\x80",     "\xF0\x9F\x8C\x9F",
      "\xE2\x9A\x93",     "\xF0\x9F\x94\xA5", "\xF0\x9F\x92\x8E", "\xF0\x9F\x8E\xAF",
      "\xF0\x9F\x94\x91", "\xF0\x9F\x93\xBB", "\xF0\x9F\x97\xBA", "\xF0\x9F\x94\xAE",
      "\xE2\x9B\xB0",     "\xF0\x9F\x8C\x8A", "\xF0\x9F\xA6\x85", "\xF0\x9F\x90\xBA",
      "\xF0\x9F\x8C\xB2", "\xE2\x9A\x99",     "\xF0\x9F\xA7\xB2", "\xF0\x9F\x94\xAC",
      "\xF0\x9F\x8C\x8C", "\xE2\x9C\x88",     "\xF0\x9F\x9A\xA2", "\xF0\x9F\x93\x9C"};
  static constexpr const char *kPhonetic[32] = {
      "ALFA",    "BRAVO",   "CHARLIE", "DELTA",   "FOXTROT", "GOLF",     "HOTEL",   "INDIA",
      "JULIETT", "KILO",    "LIMA",    "MIKE",    "NOVEMBER","OSCAR",    "PAPA",    "QUEBEC",
      "ROMEO",   "SIERRA",  "TANGO",   "UNIFORM", "VICTOR",  "WHISKEY",  "XRAY",    "YANKEE",
      "ZULU",    "ORBITAL", "ZENITH",  "NADIR",   "APOGEE",  "PERIGEE",  "BEACON",  "QUASAR"};

  std::string em;
  std::string ph;
  for (int i = 0; i < 4; ++i) {
    const uint8_t idx = out_sas->digest[4 + i] & 0x1F;
    if (i > 0) {
      em.push_back(' ');
      ph.push_back('-');
    }
    em += kEmoji[idx];
    ph += kPhonetic[idx];
  }
  sdn::core::copy_cstr(out_sas->emoji_4, sizeof(out_sas->emoji_4), em);
  sdn::core::copy_cstr(out_sas->phonetic_4, sizeof(out_sas->phonetic_4), ph);
  return SDN_OK;
}

}  // extern "C"
