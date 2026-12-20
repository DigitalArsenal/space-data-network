// org.spacedatanetwork.ops-session-flow
// Isomorphic wasm32-wasip1-threads Stage-1/Stage-2 validator, RBAC enforcer,
// and deterministic per-field LWW CRDT scenario patch compactor for $OPS, $ORD,
// and $ADJ records (#3321). Matches sdn-js/src/ops/crdt.ts tie-breaking order
// byte-for-byte. Zero JSON; canonical SDS FlatBuffers only.

#include <stdint.h>
#include <string.h>

#include <algorithm>
#include <cctype>
#include <map>
#include <string>
#include <unordered_map>
#include <vector>

namespace {

enum class FrameFormat { kInvalid, kRaw, kSizePrefixed };

FrameFormat detect_sds_frame(const uint8_t *raw, size_t len, const char id[4]) {
  if (!raw || len < 8) return FrameFormat::kInvalid;
  if (len >= 12 && memcmp(raw + 8, id, 4) == 0) {
    uint32_t declared = uint32_t(raw[0]) | (uint32_t(raw[1]) << 8) |
                        (uint32_t(raw[2]) << 16) | (uint32_t(raw[3]) << 24);
    if (size_t(declared) + 4 <= len) {
      return FrameFormat::kSizePrefixed;
    }
  }
  if (memcmp(raw + 4, id, 4) == 0) {
    return FrameFormat::kRaw;
  }
  return FrameFormat::kInvalid;
}

bool non_empty_fb_string(const flatbuffers::String *s) {
  return s != nullptr && s->size() > 0;
}

std::string to_lower_ascii(const flatbuffers::String *s) {
  if (!s) return "";
  std::string out(s->c_str(), s->size());
  for (char &c : out) c = char(std::tolower(static_cast<unsigned char>(c)));
  return out;
}

bool is_hex64(const flatbuffers::String *s) {
  if (!s || s->size() != 64) return false;
  for (size_t i = 0; i < 64; ++i) {
    if (!std::isxdigit(static_cast<unsigned char>(s->c_str()[i]))) return false;
  }
  return true;
}

bool can_role_mutate(opsRole role) {
  return role == opsRole::OPERATOR || role == opsRole::INSTRUCTOR ||
         role == opsRole::REFEREE || role == opsRole::COMMANDER;
}

struct OrderCandidate {
  std::string field_key;
  uint64_t lamport;
  uint64_t created_at;
  std::string issuer;
  std::string order_id;
  const uint8_t *raw;
  uint32_t raw_len;
};

// Exact LWW tie-break order matching sdn-js/src/ops/crdt.ts#comparePatchOrder:
//   1. lamport (higher wins)
//   2. created_at (higher wins)
//   3. issuer (lexicographical UTF-8, higher wins)
//   4. order_id (lexicographical UTF-8, higher wins)
bool is_strictly_newer(const OrderCandidate &a, const OrderCandidate &b) {
  if (a.lamport != b.lamport) return a.lamport > b.lamport;
  if (a.created_at != b.created_at) return a.created_at > b.created_at;
  if (a.issuer != b.issuer) return a.issuer > b.issuer;
  return a.order_id > b.order_id;
}

}  // namespace

extern "C" int validate_session(void) {
  for (uint32_t ord = 0;; ++ord) {
    const int32_t idx = plugin_find_input_index("sessions", ord);
    if (idx < 0) break;
    const plugin_input_frame_t *frame = plugin_get_input_frame(uint32_t(idx));
    if (!frame || !frame->payload || frame->payload_length < 8) continue;

    const FrameFormat fmt = detect_sds_frame(frame->payload, frame->payload_length, "$OPS");
    if (fmt == FrameFormat::kInvalid) continue;
    flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
    const OPS *rec = nullptr;
    if (fmt == FrameFormat::kSizePrefixed) {
      if (!VerifySizePrefixedOPSBuffer(verifier)) continue;
      rec = GetSizePrefixedOPS(frame->payload);
    } else {
      if (!VerifyOPSBuffer(verifier)) continue;
      rec = GetOPS(frame->payload);
    }
    if (!rec || !non_empty_fb_string(rec->SESSION_ID()) ||
        !non_empty_fb_string(rec->ROOT_ROOM_ID()) ||
        !non_empty_fb_string(rec->SIGNER_PUBKEY()) ||
        rec->REVISION_SEQ() < 1 || rec->TURN_DURATION_S() < 0.0) {
      continue;
    }
    if (plugin_push_output("validated_sessions", "OPS.fbs", "$OPS", frame->payload, frame->payload_length) < 0) {
      return 1;
    }
  }
  return 0;
}

extern "C" int compact_scenario_patches(void) {
  // Optional $OPS RBAC table: if provided, only OPERATOR/INSTRUCTOR/REFEREE/COMMANDER may mutate.
  std::unordered_map<std::string, opsRole> member_roles;
  bool enforce_rbac = false;

  const int32_t sess_idx = plugin_find_input_index("session", 0);
  if (sess_idx >= 0) {
    const plugin_input_frame_t *sf = plugin_get_input_frame(uint32_t(sess_idx));
    const FrameFormat fmt =
        (sf && sf->payload) ? detect_sds_frame(sf->payload, sf->payload_length, "$OPS") : FrameFormat::kInvalid;
    if (fmt != FrameFormat::kInvalid) {
      flatbuffers::Verifier verifier(sf->payload, sf->payload_length);
      const OPS *ops = nullptr;
      if (fmt == FrameFormat::kSizePrefixed && VerifySizePrefixedOPSBuffer(verifier)) {
        ops = GetSizePrefixedOPS(sf->payload);
      } else if (fmt == FrameFormat::kRaw && VerifyOPSBuffer(verifier)) {
        ops = GetOPS(sf->payload);
      }
      if (ops && ops->FACTIONS()) {
        for (const OPSFaction *fac : *ops->FACTIONS()) {
          if (!fac || !fac->MEMBERS()) continue;
          for (const OPSMemberRole *m : *fac->MEMBERS()) {
            if (!m || !non_empty_fb_string(m->MEMBER_PUBKEY())) continue;
            member_roles[to_lower_ascii(m->MEMBER_PUBKEY())] = m->ROLE();
            enforce_rbac = true;
          }
        }
      }
    }
  }

  std::map<std::string, OrderCandidate> winners;

  for (uint32_t ord = 0;; ++ord) {
    const int32_t idx = plugin_find_input_index("orders", ord);
    if (idx < 0) break;
    const plugin_input_frame_t *frame = plugin_get_input_frame(uint32_t(idx));
    if (!frame || !frame->payload || frame->payload_length < 8) continue;

    const FrameFormat fmt = detect_sds_frame(frame->payload, frame->payload_length, "$ORD");
    if (fmt == FrameFormat::kInvalid) continue;
    flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
    const ORD *rec = nullptr;
    if (fmt == FrameFormat::kSizePrefixed) {
      if (!VerifySizePrefixedORDBuffer(verifier)) continue;
      rec = GetSizePrefixedORD(frame->payload);
    } else {
      if (!VerifyORDBuffer(verifier)) continue;
      rec = GetORD(frame->payload);
    }
    if (!rec || !non_empty_fb_string(rec->ORDER_ID()) ||
        !non_empty_fb_string(rec->SESSION_ID()) ||
        !non_empty_fb_string(rec->ROOM_ID()) ||
        !non_empty_fb_string(rec->ISSUER_PUBKEY())) {
      continue;
    }

    const std::string issuer_lower = to_lower_ascii(rec->ISSUER_PUBKEY());
    if (enforce_rbac) {
      auto it = member_roles.find(issuer_lower);
      if (it == member_roles.end() || !can_role_mutate(it->second)) {
        continue;
      }
    }

    const ORDPayload *payload = rec->PAYLOAD();
    std::string target_entity = (payload && payload->TARGET_ENTITY_ID())
                                    ? std::string(payload->TARGET_ENTITY_ID()->c_str(), payload->TARGET_ENTITY_ID()->size())
                                    : "";
    std::string field_path = rec->ENTITY_ID()
                                 ? std::string(rec->ENTITY_ID()->c_str(), rec->ENTITY_ID()->size())
                                 : "";
    std::string order_id(rec->ORDER_ID()->c_str(), rec->ORDER_ID()->size());

    // Non-SCENARIO_PATCH orders keep unique order_id keys so distinct burns/injects never collapse.
    std::string key;
    if (rec->KIND() == ordKind::SCENARIO_PATCH) {
      key.reserve(target_entity.size() + field_path.size() + 16);
      key.append(target_entity);
      key.push_back('\0');
      key.append(std::to_string(static_cast<int>(rec->PATCH_SCOPE())));
      key.push_back('\0');
      key.append(field_path);
    } else {
      key = std::string("ord:") + order_id;
    }

    OrderCandidate cand{
      key,
      rec->LAMPORT_CLOCK(),
      rec->CREATED_AT(),
      std::string(rec->ISSUER_PUBKEY()->c_str(), rec->ISSUER_PUBKEY()->size()),
      order_id,
      frame->payload,
      frame->payload_length,
    };

    auto existing = winners.find(key);
    if (existing == winners.end() || is_strictly_newer(cand, existing->second)) {
      winners[key] = std::move(cand);
    }
  }

  for (const auto &kv : winners) {
    if (plugin_push_output("compacted_orders", "ORD.fbs", "$ORD", kv.second.raw, kv.second.raw_len) < 0) {
      return 1;
    }
  }
  return 0;
}

extern "C" int validate_adjudication(void) {
  for (uint32_t ord = 0;; ++ord) {
    const int32_t idx = plugin_find_input_index("adjudications", ord);
    if (idx < 0) break;
    const plugin_input_frame_t *frame = plugin_get_input_frame(uint32_t(idx));
    if (!frame || !frame->payload || frame->payload_length < 8) continue;

    const FrameFormat fmt = detect_sds_frame(frame->payload, frame->payload_length, "$ADJ");
    if (fmt == FrameFormat::kInvalid) continue;
    flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
    const ADJ *rec = nullptr;
    if (fmt == FrameFormat::kSizePrefixed) {
      if (!VerifySizePrefixedADJBuffer(verifier)) continue;
      rec = GetSizePrefixedADJ(frame->payload);
    } else {
      if (!VerifyADJBuffer(verifier)) continue;
      rec = GetADJ(frame->payload);
    }
    if (!rec || !non_empty_fb_string(rec->ADJUDICATION_ID()) ||
        !non_empty_fb_string(rec->SESSION_ID()) ||
        !non_empty_fb_string(rec->ENGINE_MODULE_ID()) ||
        !is_hex64(rec->ENGINE_WASM_SHA256()) ||
        !rec->STATE_HASH_SHA256() || rec->STATE_HASH_SHA256()->size() != 32) {
      continue;
    }
    if (plugin_push_output("validated_adjudications", "ADJ.fbs", "$ADJ", frame->payload, frame->payload_length) < 0) {
      return 1;
    }
  }
  return 0;
}
