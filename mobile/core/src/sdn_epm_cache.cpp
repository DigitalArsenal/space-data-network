#include "sdn_core_internal.hpp"
#include "sds_mobile_generated.h"

#include <cstdio>
#include <cstring>
#include <fstream>
#include <mutex>
#include <string>
#include <unordered_map>
#include <vector>

namespace {

constexpr uint64_t kDefaultEpmTtlMs = 30ULL * 24ULL * 60ULL * 60ULL * 1000ULL;
constexpr uint8_t kCacheMagic[8] = {'S', 'E', 'P', 'M', '0', '0', '0', '1'};
constexpr size_t kMaxPersistedEntries = 65536;
constexpr size_t kMaxSingleEpmBytes = 1024 * 1024;  // 1 MiB ceiling per $EPM

struct CachedPeerEpm {
  std::string peer_id;
  std::string epm_cid;
  uint64_t revision_seq = 0;
  uint64_t last_seen_ms = 0;
  uint64_t expires_at_ms = 0;
  bool pinned = false;
  std::vector<uint8_t> epm_frame;
};

void fill_entry(const CachedPeerEpm &src, sdn_epm_cache_entry_t *dst) {
  if (!dst) return;
  std::memset(dst, 0, sizeof(*dst));
  sdn::core::copy_cstr(dst->peer_id, sizeof(dst->peer_id), src.peer_id);
  sdn::core::copy_cstr(dst->epm_cid, sizeof(dst->epm_cid), src.epm_cid);
  dst->revision_seq = src.revision_seq;
  dst->last_seen_ms = src.last_seen_ms;
  dst->expires_at_ms = src.expires_at_ms;
  dst->pinned = src.pinned;
  dst->epm_frame_len = src.epm_frame.size();
}

bool read_u32_be(const std::vector<uint8_t> &buf, size_t &off, uint32_t &out) {
  if (off + 4 > buf.size()) return false;
  out = (static_cast<uint32_t>(buf[off]) << 24) |
        (static_cast<uint32_t>(buf[off + 1]) << 16) |
        (static_cast<uint32_t>(buf[off + 2]) << 8) |
        static_cast<uint32_t>(buf[off + 3]);
  off += 4;
  return true;
}

bool read_u64_be(const std::vector<uint8_t> &buf, size_t &off, uint64_t &out) {
  if (off + 8 > buf.size()) return false;
  uint64_t v = 0;
  for (int i = 0; i < 8; ++i) {
    v = (v << 8) | buf[off++];
  }
  out = v;
  return true;
}

bool read_lp_str(const std::vector<uint8_t> &buf, size_t &off, std::string &out, size_t max_len) {
  uint32_t len = 0;
  if (!read_u32_be(buf, off, len) || len > max_len || off + len > buf.size()) return false;
  out.assign(reinterpret_cast<const char *>(buf.data() + off), len);
  off += len;
  return true;
}

bool read_lp_bytes(const std::vector<uint8_t> &buf, size_t &off, std::vector<uint8_t> &out, size_t max_len) {
  uint32_t len = 0;
  if (!read_u32_be(buf, off, len) || len > max_len || off + len > buf.size()) return false;
  out.assign(buf.data() + off, buf.data() + off + len);
  off += len;
  return true;
}

bool verify_epm_frame(const uint8_t *frame, size_t len) {
  const auto kind = sdn::core::detect_sds_frame(frame, len, "$EPM");
  if (kind == sdn::core::FrameKind::Invalid) return false;
  flatbuffers::Verifier v(frame, len);
  if (kind == sdn::core::FrameKind::SizePrefixed) {
    return sdn::sds::VerifySizePrefixedEPMBuffer(v);
  }
  return sdn::sds::VerifyEPMBuffer(v);
}

}  // namespace

struct sdn_epm_cache_t {
  std::mutex mu;
  std::string storage_path;
  uint64_t default_ttl_ms = kDefaultEpmTtlMs;
  std::unordered_map<std::string, CachedPeerEpm> entries;

  bool load_locked() {
    if (storage_path.empty()) return true;
    std::ifstream ifs(storage_path, std::ios::binary | std::ios::ate);
    if (!ifs.is_open()) return true;  // fresh store
    const std::streamsize sz = ifs.tellg();
    if (sz <= 0) return true;
    std::vector<uint8_t> raw(static_cast<size_t>(sz));
    ifs.seekg(0, std::ios::beg);
    if (!ifs.read(reinterpret_cast<char *>(raw.data()), sz)) return false;

    if (raw.size() < sizeof(kCacheMagic) + 4) return false;
    if (std::memcmp(raw.data(), kCacheMagic, sizeof(kCacheMagic)) != 0) return false;
    size_t off = sizeof(kCacheMagic);
    uint32_t count = 0;
    if (!read_u32_be(raw, off, count) || count > kMaxPersistedEntries) return false;

    std::unordered_map<std::string, CachedPeerEpm> loaded;
    loaded.reserve(count);
    for (uint32_t i = 0; i < count; ++i) {
      CachedPeerEpm e;
      if (!read_lp_str(raw, off, e.peer_id, 256)) return false;
      if (!read_lp_str(raw, off, e.epm_cid, 256)) return false;
      if (!read_u64_be(raw, off, e.revision_seq)) return false;
      if (!read_u64_be(raw, off, e.last_seen_ms)) return false;
      if (!read_u64_be(raw, off, e.expires_at_ms)) return false;
      if (off >= raw.size()) return false;
      e.pinned = (raw[off++] != 0);
      if (!read_lp_bytes(raw, off, e.epm_frame, kMaxSingleEpmBytes)) return false;
      if (!e.peer_id.empty() && verify_epm_frame(e.epm_frame.data(), e.epm_frame.size())) {
        loaded[e.peer_id] = std::move(e);
      }
    }
    entries = std::move(loaded);
    return true;
  }

  bool persist_locked() const {
    if (storage_path.empty()) return true;
    std::vector<uint8_t> out;
    out.reserve(1024 + entries.size() * 256);
    out.insert(out.end(), kCacheMagic, kCacheMagic + sizeof(kCacheMagic));
    sdn::core::append_u32_be(out, static_cast<uint32_t>(entries.size()));
    for (const auto &kv : entries) {
      const CachedPeerEpm &e = kv.second;
      sdn::core::append_lp(out, e.peer_id);
      sdn::core::append_lp(out, e.epm_cid);
      sdn::core::append_u64_be(out, e.revision_seq);
      sdn::core::append_u64_be(out, e.last_seen_ms);
      sdn::core::append_u64_be(out, e.expires_at_ms);
      sdn::core::append_u8(out, e.pinned ? 1 : 0);
      sdn::core::append_lp(out, e.epm_frame.data(), e.epm_frame.size());
    }

    const std::string tmp_path = storage_path + ".tmp";
    {
      std::ofstream ofs(tmp_path, std::ios::binary | std::ios::trunc);
      if (!ofs.is_open()) return false;
      ofs.write(reinterpret_cast<const char *>(out.data()), static_cast<std::streamsize>(out.size()));
      ofs.flush();
      if (!ofs.good()) return false;
    }
    if (std::rename(tmp_path.c_str(), storage_path.c_str()) != 0) {
      std::remove(tmp_path.c_str());
      return false;
    }
    return true;
  }
};

extern "C" {

sdn_epm_cache_t *sdn_epm_cache_open(const char *storage_path, uint64_t default_ttl_ms) {
  auto *cache = new sdn_epm_cache_t();
  if (storage_path && storage_path[0] != '\0') {
    cache->storage_path = storage_path;
  }
  cache->default_ttl_ms = (default_ttl_ms == 0) ? kDefaultEpmTtlMs : default_ttl_ms;
  cache->load_locked();
  return cache;
}

void sdn_epm_cache_close(sdn_epm_cache_t *cache) { delete cache; }

sdn_status_t sdn_epm_cache_put(
    sdn_epm_cache_t *cache,
    const char *peer_id,
    const uint8_t *epm_frame,
    size_t epm_len,
    uint64_t revision_seq,
    uint64_t now_unix_ms,
    bool pinned,
    sdn_epm_cache_entry_t *out_entry) {
  if (!cache || !peer_id || peer_id[0] == '\0' || !epm_frame || epm_len == 0 ||
      epm_len > kMaxSingleEpmBytes) {
    return SDN_ERR_INVALID_ARG;
  }
  if (!verify_epm_frame(epm_frame, epm_len)) {
    return SDN_ERR_MALFORMED_BUFFER;
  }

  std::lock_guard<std::mutex> lock(cache->mu);
  const std::string key(peer_id);
  auto it = cache->entries.find(key);
  if (it != cache->entries.end()) {
    if (revision_seq < it->second.revision_seq) {
      return SDN_ERR_STALE_REVISION;
    }
  }

  CachedPeerEpm rec;
  rec.peer_id = key;
  rec.epm_cid = sdn::core::compute_cidv1_raw_sha256(epm_frame, epm_len);
  rec.revision_seq = revision_seq;
  rec.last_seen_ms = now_unix_ms;
  rec.expires_at_ms = now_unix_ms + cache->default_ttl_ms;
  rec.pinned = pinned || (it != cache->entries.end() && it->second.pinned);
  rec.epm_frame.assign(epm_frame, epm_frame + epm_len);

  cache->entries[key] = rec;
  if (!cache->persist_locked()) {
    return SDN_ERR_INTERNAL;
  }
  fill_entry(rec, out_entry);
  return SDN_OK;
}

sdn_status_t sdn_epm_cache_get(
    sdn_epm_cache_t *cache,
    const char *peer_id,
    uint64_t now_unix_ms,
    sdn_epm_cache_entry_t *out_entry,
    sdn_buffer_t *out_epm_frame) {
  if (!cache || !peer_id || peer_id[0] == '\0') {
    return SDN_ERR_INVALID_ARG;
  }
  std::lock_guard<std::mutex> lock(cache->mu);
  auto it = cache->entries.find(peer_id);
  if (it == cache->entries.end()) {
    return SDN_ERR_NOT_FOUND;
  }
  const CachedPeerEpm &rec = it->second;
  if (!rec.pinned && now_unix_ms > 0 && now_unix_ms >= rec.expires_at_ms) {
    return SDN_ERR_EXPIRED;
  }
  fill_entry(rec, out_entry);
  if (out_epm_frame) {
    sdn_status_t st = sdn::core::copy_to_buffer(rec.epm_frame, out_epm_frame);
    if (st != SDN_OK) return st;
  }
  return SDN_OK;
}

sdn_status_t sdn_epm_cache_set_pinned(
    sdn_epm_cache_t *cache,
    const char *peer_id,
    bool pinned) {
  if (!cache || !peer_id || peer_id[0] == '\0') {
    return SDN_ERR_INVALID_ARG;
  }
  std::lock_guard<std::mutex> lock(cache->mu);
  auto it = cache->entries.find(peer_id);
  if (it == cache->entries.end()) {
    return SDN_ERR_NOT_FOUND;
  }
  it->second.pinned = pinned;
  return cache->persist_locked() ? SDN_OK : SDN_ERR_INTERNAL;
}

sdn_status_t sdn_epm_cache_sweep(
    sdn_epm_cache_t *cache,
    uint64_t now_unix_ms,
    size_t *out_evicted) {
  if (!cache) return SDN_ERR_INVALID_ARG;
  std::lock_guard<std::mutex> lock(cache->mu);
  size_t evicted = 0;
  for (auto it = cache->entries.begin(); it != cache->entries.end();) {
    if (!it->second.pinned && now_unix_ms >= it->second.expires_at_ms) {
      it = cache->entries.erase(it);
      ++evicted;
    } else {
      ++it;
    }
  }
  if (evicted > 0 && !cache->persist_locked()) {
    return SDN_ERR_INTERNAL;
  }
  if (out_evicted) *out_evicted = evicted;
  return SDN_OK;
}

size_t sdn_epm_cache_count(sdn_epm_cache_t *cache) {
  if (!cache) return 0;
  std::lock_guard<std::mutex> lock(cache->mu);
  return cache->entries.size();
}

}  // extern "C"
