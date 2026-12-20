// org.spacedatanetwork.social-flow
// Isomorphic wasm32-wasip1-threads Stage-1/Stage-2 validator and deterministic
// FlatSQL stream projector for $SRM rooms, $CHT scenario chat, and $PRS clock
// & presence records (#3321). Zero JSON; canonical SDS FlatBuffers only.

#include <stdint.h>
#include <string.h>

#include <algorithm>
#include <map>
#include <string>
#include <unordered_set>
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

}  // namespace

extern "C" int validate_room(void) {
  for (uint32_t ord = 0;; ++ord) {
    const int32_t idx = plugin_find_input_index("rooms", ord);
    if (idx < 0) break;
    const plugin_input_frame_t *frame = plugin_get_input_frame(uint32_t(idx));
    if (!frame || !frame->payload || frame->payload_length < 8) continue;

    const FrameFormat fmt = detect_sds_frame(frame->payload, frame->payload_length, "$SRM");
    if (fmt == FrameFormat::kInvalid) continue;
    flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
    const SRM *rec = nullptr;
    if (fmt == FrameFormat::kSizePrefixed) {
      if (!VerifySizePrefixedSRMBuffer(verifier)) continue;
      rec = GetSizePrefixedSRM(frame->payload);
    } else {
      if (!VerifySRMBuffer(verifier)) continue;
      rec = GetSRM(frame->payload);
    }
    if (!rec || !non_empty_fb_string(rec->ROOM_ID()) || !non_empty_fb_string(rec->CREATOR_PUBKEY())) {
      continue;
    }
    if (plugin_push_output("validated_rooms", "SRM.fbs", "$SRM", frame->payload, frame->payload_length) < 0) {
      return 1;
    }
  }
  return 0;
}

extern "C" int project_chat_stream(void) {
  struct ChatRow {
    uint64_t lamport;
    uint64_t created_at;
    std::string message_id;
    const uint8_t *raw;
    uint32_t raw_len;
  };

  std::vector<ChatRow> rows;
  std::unordered_set<std::string> seen_ids;

  for (uint32_t ord = 0;; ++ord) {
    const int32_t idx = plugin_find_input_index("messages", ord);
    if (idx < 0) break;
    const plugin_input_frame_t *frame = plugin_get_input_frame(uint32_t(idx));
    if (!frame || !frame->payload || frame->payload_length < 8) continue;

    const FrameFormat fmt = detect_sds_frame(frame->payload, frame->payload_length, "$CHT");
    if (fmt == FrameFormat::kInvalid) continue;
    flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
    const CHT *rec = nullptr;
    if (fmt == FrameFormat::kSizePrefixed) {
      if (!VerifySizePrefixedCHTBuffer(verifier)) continue;
      rec = GetSizePrefixedCHT(frame->payload);
    } else {
      if (!VerifyCHTBuffer(verifier)) continue;
      rec = GetCHT(frame->payload);
    }
    if (!rec || !non_empty_fb_string(rec->MESSAGE_ID()) ||
        !non_empty_fb_string(rec->ROOM_ID()) ||
        !non_empty_fb_string(rec->AUTHOR_PUBKEY())) {
      continue;
    }
    std::string msg_id(rec->MESSAGE_ID()->c_str(), rec->MESSAGE_ID()->size());
    if (!seen_ids.insert(msg_id).second) continue;

    rows.push_back(ChatRow{
      rec->LAMPORT_CLOCK(),
      rec->CREATED_AT(),
      std::move(msg_id),
      frame->payload,
      frame->payload_length,
    });
  }

  std::sort(rows.begin(), rows.end(), [](const ChatRow &a, const ChatRow &b) {
    if (a.lamport != b.lamport) return a.lamport < b.lamport;
    if (a.created_at != b.created_at) return a.created_at < b.created_at;
    return a.message_id < b.message_id;
  });

  for (const auto &row : rows) {
    if (plugin_push_output("projected_messages", "CHT.fbs", "$CHT", row.raw, row.raw_len) < 0) {
      return 1;
    }
  }
  return 0;
}

extern "C" int filter_presence(void) {
  std::map<std::string, uint64_t> max_clock_seq_by_room;

  for (uint32_t ord = 0;; ++ord) {
    const int32_t idx = plugin_find_input_index("presence", ord);
    if (idx < 0) break;
    const plugin_input_frame_t *frame = plugin_get_input_frame(uint32_t(idx));
    if (!frame || !frame->payload || frame->payload_length < 8) continue;

    const FrameFormat fmt = detect_sds_frame(frame->payload, frame->payload_length, "$PRS");
    if (fmt == FrameFormat::kInvalid) continue;
    flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
    const PRS *rec = nullptr;
    if (fmt == FrameFormat::kSizePrefixed) {
      if (!VerifySizePrefixedPRSBuffer(verifier)) continue;
      rec = GetSizePrefixedPRS(frame->payload);
    } else {
      if (!VerifyPRSBuffer(verifier)) continue;
      rec = GetPRS(frame->payload);
    }
    if (!rec || !non_empty_fb_string(rec->ROOM_ID()) || !non_empty_fb_string(rec->AUTHOR_PUBKEY())) {
      continue;
    }
    const PRSPayload *payload = rec->PAYLOAD();
    if (payload && payload->IS_CLOCK_AUTHORITY()) {
      std::string room(rec->ROOM_ID()->c_str(), rec->ROOM_ID()->size());
      uint64_t seq = payload->CLOCK_SEQ();
      auto it = max_clock_seq_by_room.find(room);
      if (it != max_clock_seq_by_room.end() && seq < it->second) {
        continue;  // drop regressive out-of-order clock heartbeat
      }
      max_clock_seq_by_room[room] = seq;
    }

    if (plugin_push_output("accepted_presence", "PRS.fbs", "$PRS", frame->payload, frame->payload_length) < 0) {
      return 1;
    }
  }
  return 0;
}
