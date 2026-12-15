// A minimal data_proxy test guest (stack #2365), built by the space-data-module-sdk compiler (build.mjs). It proves
// the node's source route class end to end; scripts/source-proxy-node.e2e.mjs runs it. One module, two methods:
//
//   serve    $HTQ in, $HTR out. The request is decoded by the SDK's own sdm::proxy::queryFromHttp
//            (space_data_module_proxy.hpp, the data_proxy request grammar of docs/data-proxy.md), so the guest
//            conforms by construction: GET|HEAD ?SCHEMA_NAME=..&LIMIT=.. (IDL names; FROM_EPOCH_MS, TO_EPOCH_MS,
//            CURSOR, FILTERS also parse) or POST of one size-prefixed $QRP{KIND=Request}. This source serves $OMM
//            and selects on SCHEMA_NAME and LIMIT only. A request becomes ONE upstream GET
//            <upstream_url>/records?schema=<SCHEMA_NAME>&limit=<LIMIT>. The answer is a size-prefixed
//            $QRP{KIND=Page, SCHEMA_NAME, RECORD_COUNT=n} followed by the n upstream frames byte for byte, with the
//            upstream ETag; a request whose If-None-Match is that ETag gets a bodiless 304. A refusal is one $QRP{KIND=Error} frame with the SDK's codes and its HTTP_STATUS: 400
//            invalid-query or unsupported-filter, 404 not-found or no-route, 405 method-not-allowed, 502
//            upstream-failed.
//   refresh  TimerTick in, $DSR out (egress.source, the data_proxy probe contract). GETs <upstream_url>/revision,
//            whose body is "<revision>[ <record count>]", and folds it into the source's $DSR. Like a real probe it
//            stamps LAST_CHECKED_AT_MS (the tick's FIRED_MS), so every probe's $DSR bytes differ, and states the
//            node's cadence, the tick's INTERVAL_MS, as REFRESH_CADENCE_S (stack #2426).
//
// Config (plugin.getConfig, fed from flows.mounts[].config / flows.services[].config): upstream_url, source_id.
// Host calls go through typedHostcall.hpp (SDS $PIV): http.request.
//
// The SDK stages HttpRequestAbi_generated.h ($HTQ), HttpResponseAbi_generated.h ($HTR) and
// space_data_module_proxy.hpp in every compile. build.mjs inlines the SDS header (QRP, DSR at the node's SDS pin) in
// place of the SDS_HEADERS line below; the proxy header must follow it.
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <memory>
#include <string>
#include <string_view>
#include <vector>

#include "HttpRequestAbi_generated.h"
#include "HttpResponseAbi_generated.h"
#include "TimerTick_generated.h"
#include "space_data_module_invoke.h"
#include "typedHostcall.hpp"
// SDS_HEADERS
#include "space_data_module_proxy.hpp"

namespace {

namespace A = sdn::runtime::Aligned;
namespace R = sdn::runtime;

constexpr const char* kStream = "application/vnd.sdn.flatbuffers.stream";
constexpr const char* kPageCache = "public, max-age=60, stale-while-revalidate=60, stale-if-error=86400";
constexpr uint32_t kDefaultLimit = 100;
constexpr uint32_t kMaxLimit = 10000;
constexpr const char* kServedSchema = "OMM";

struct Header {
  std::string name;
  std::string value;
};

int push_htr(uint16_t status, std::vector<Header> headers, const std::string& body) {
  flatbuffers::FlatBufferBuilder b(body.size() + 512);
  std::vector<flatbuffers::Offset<sdn::http::HttpHeader>> offsets;
  for (const auto& h : headers) {
    offsets.push_back(sdn::http::CreateHttpHeader(b, b.CreateString(h.name), b.CreateString(h.value)));
  }
  const auto header_vector = b.CreateVectorOfSortedTables<sdn::http::HttpHeader>(&offsets);
  const auto body_vector = b.CreateVector(reinterpret_cast<const uint8_t*>(body.data()), body.size());
  sdn::http::FinishHttpResponseBuffer(b, sdn::http::CreateHttpResponse(b, status, header_vector, body_vector, 0, 0));
  return plugin_push_output_ex("response", "HttpResponseAbi.fbs", "$HTR", PLUGIN_PAYLOAD_WIRE_FORMAT_FLATBUFFER,
                               "HttpResponse", 0, 0, b.GetBufferPointer(), b.GetSize()) < 0
             ? 1
             : 0;
}

std::string size_prefixed_qrp(const QRPT& qrp) {
  flatbuffers::FlatBufferBuilder b(256);
  FinishSizePrefixedQRPBuffer(b, QRP::Pack(b, &qrp, nullptr));
  return std::string(reinterpret_cast<const char*>(b.GetBufferPointer()), b.GetSize());
}

// One $QRP Error frame (sdm::proxy::errorFrame: KIND Error, ERROR_CODE, MESSAGE, HTTP_STATUS); the HTTP status
// stays honest beside it.
int push_refusal(const sdm::proxy::Refusal& refusal) {
  QRPT qrp;
  sdm::proxy::errorFrame(refusal, qrp);
  return push_htr(refusal.httpStatus, {{"cache-control", "no-store"}, {"content-type", kStream}}, size_prefixed_qrp(qrp));
}

int push_error(uint16_t status, const char* code, const std::string& message) {
  sdm::proxy::Refusal refusal;
  sdm::proxy::refuse(refusal, status, code, message);
  return push_refusal(refusal);
}

// What this test source can serve of a grammatical request: $OMM, selected by LIMIT alone (absent or 0 is the
// default). It has no time axis and issues no cursors, and selects on no field: anything else is refused, never
// ignored.
bool servable(const QRPT& q, sdm::proxy::Refusal& refusal) {
  if (q.SCHEMA_NAME != kServedSchema) {
    return sdm::proxy::refuse(refusal, 404, "not-found", "this source serves OMM, not " + q.SCHEMA_NAME);
  }
  if (!q.FILTERS.empty()) {
    return sdm::proxy::refuse(refusal, 400, "unsupported-filter", "this source selects on no field (SCHEMA_NAME, LIMIT)");
  }
  if (q.FROM_EPOCH_MS != 0 || q.TO_EPOCH_MS != 0) {
    return sdm::proxy::refuse(refusal, 400, "invalid-query", "this source has no time axis (SCHEMA_NAME, LIMIT)");
  }
  if (!q.CURSOR.empty()) {
    return sdm::proxy::refuse(refusal, 400, "invalid-query", "this source issues no cursors");
  }
  if (q.LIMIT > kMaxLimit) {
    return sdm::proxy::refuse(refusal, 400, "invalid-query", "LIMIT exceeds " + std::to_string(kMaxLimit));
  }
  return true;
}

// A header of the host's "Name: value" block (CRLF lines), by case-insensitive name.
std::string header_value(std::string_view block, std::string_view name) {
  size_t at = 0;
  while (at < block.size()) {
    size_t end = block.find('\n', at);
    if (end == std::string_view::npos) end = block.size();
    std::string_view line = block.substr(at, end - at);
    at = end + 1;
    if (!line.empty() && line.back() == '\r') line.remove_suffix(1);
    const size_t colon = line.find(':');
    if (colon == std::string_view::npos || colon != name.size()) continue;
    bool same = true;
    for (size_t i = 0; i < colon && same; ++i) {
      same = (line[i] | 0x20) == (name[i] | 0x20);
    }
    if (!same) continue;
    std::string_view value = line.substr(colon + 1);
    while (!value.empty() && (value.front() == ' ' || value.front() == '\t')) value.remove_prefix(1);
    while (!value.empty() && (value.back() == ' ' || value.back() == '\t')) value.remove_suffix(1);
    return std::string(value);
  }
  return {};
}

struct Upstream {
  bool ok = false;
  int status = 0;
  std::string error;
  std::string body;
  std::string headers;
};

Upstream upstream_get(const std::string& url) {
  A::HttpParams h{};
  sdm_piv::put(h.METHOD, "GET");
  h.set_has_METHOD(true);
  auto r = sdm_piv::call("http.request", "HttpParams", h, {sdm_piv::raw("url", url)});
  Upstream u;
  if (!r.ok()) {
    u.error = r.error_code() + ": " + r.error_message();
    return u;
  }
  const auto* res = r.result<A::HttpResult>("HttpResult");
  u.status = res ? res->STATUS : 0;
  u.body = std::string(r.raw("body"));
  u.headers = std::string(r.raw("headers"));
  u.ok = u.status == 200;
  if (!u.ok) u.error = "upstream answered HTTP " + std::to_string(u.status);
  return u;
}

std::string config_string(const sdm_piv::Config& c, const char* key) {
  return c.ok() ? std::string(c.string(key)) : std::string();
}

int serve_request() {
  const int32_t index = plugin_find_input_index("request", 0);
  const plugin_input_frame_t* frame = index < 0 ? nullptr : plugin_get_input_frame(static_cast<uint32_t>(index));
  if (!frame || !frame->payload || frame->payload_length < 8) return push_error(400, "invalid-query", "no $HTQ request frame");
  flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
  if (!sdn::http::VerifyHttpRequestBuffer(verifier)) return push_error(400, "invalid-query", "the request frame is not a $HTQ");
  const auto* request = sdn::http::GetHttpRequest(frame->payload);

  const sdm_piv::Config config = sdm_piv::get_config();
  const std::string base = config_string(config, "upstream_url");
  const std::string source_id = config_string(config, "source_id");
  if (base.empty() || source_id.empty()) {
    return push_error(500, "unconfigured", "config upstream_url and source_id are required");
  }

  // The SDK's request grammar, decoded in WASM: the GET|HEAD query or the POSTed $QRP becomes one $QRP Request.
  QRPT q;
  sdm::proxy::Refusal refusal;
  if (!sdm::proxy::queryFromHttp(request, source_id, q, refusal) || !servable(q, refusal)) return push_refusal(refusal);
  const uint32_t limit = q.LIMIT ? q.LIMIT : kDefaultLimit;

  const Upstream u = upstream_get(base + "/records?schema=" + q.SCHEMA_NAME + "&limit=" + std::to_string(limit));
  if (!u.ok) return push_error(502, "upstream-failed", u.error);

  // The upstream's size-prefixed frames, counted (at most LIMIT) and passed on byte for byte.
  uint32_t count = 0;
  size_t at = 0;
  while (at < u.body.size() && count < limit) {
    if (u.body.size() - at < 4) return push_error(502, "upstream-failed", "upstream frame length truncated");
    uint32_t size = 0;
    std::memcpy(&size, u.body.data() + at, 4);
    if (size == 0 || u.body.size() - at - 4 < size) return push_error(502, "upstream-failed", "upstream frame past the end");
    at += 4 + size;
    ++count;
  }

  QRPT page;
  page.KIND = qrpKind::Page;
  page.SCHEMA_NAME = q.SCHEMA_NAME;
  page.RECORD_COUNT = count;
  std::string body = size_prefixed_qrp(page);
  body.append(u.body, 0, at);

  std::vector<Header> headers = {{"cache-control", kPageCache}, {"content-type", kStream}};
  std::string etag = header_value(u.headers, "etag");
  if (!etag.empty()) {
    if (etag.front() != '"' && etag.rfind("W/", 0) != 0) etag = "\"" + etag + "\"";
    headers.push_back({"etag", etag});
    // A conditional request naming this page's ETag: 304, no body (RFC 9110), as foundation/http-respond answers.
    if (sdm::proxy::headerValue(request, "if-none-match") == etag) return push_htr(304, headers, std::string());
  }
  return push_htr(200, headers, body);
}

std::string error_code;
std::string error_message;

int fail(const char* code, const std::string& message) {
  error_code = code;
  error_message = message;
  return 1;
}

int refresh_source() {
  const sdm_piv::Config config = sdm_piv::get_config();
  if (!config.ok()) return fail("config", config.error_message());
  const std::string base = config_string(config, "upstream_url");
  const std::string source_id = config_string(config, "source_id");
  if (base.empty() || source_id.empty()) return fail("unconfigured", "config upstream_url and source_id are required");

  uint64_t fired_ms = 0;
  uint64_t interval_ms = 0;
  const int32_t index = plugin_find_input_index("tick", 0);
  const plugin_input_frame_t* frame = index < 0 ? nullptr : plugin_get_input_frame(static_cast<uint32_t>(index));
  if (frame && frame->payload && frame->payload_length >= 8) {
    flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
    if (sdn::runtime::VerifyTimerTickBuffer(verifier)) {
      const auto* tick = sdn::runtime::GetTimerTick(frame->payload);
      fired_ms = tick->FIRED_MS();
      interval_ms = tick->INTERVAL_MS();
    }
  }

  const Upstream u = upstream_get(base + "/revision");
  if (!u.ok) return fail("upstream", u.error);
  std::string_view body(u.body);
  while (!body.empty() && (body.back() == '\n' || body.back() == '\r' || body.back() == ' ')) body.remove_suffix(1);
  while (!body.empty() && (body.front() == ' ' || body.front() == '\n')) body.remove_prefix(1);
  const size_t space = body.find(' ');
  const std::string_view revision = body.substr(0, space);
  uint64_t count = 0;
  bool has_count = false;
  if (space != std::string_view::npos) {
    for (const char c : body.substr(space + 1)) {
      if (c < '0' || c > '9') return fail("upstream", "the record count is not a whole number");
      count = count * 10 + static_cast<uint64_t>(c - '0');
      has_count = true;
    }
  }

  DSRT dsr;
  dsr.SOURCE_ID = source_id;
  dsr.NAME = "Test proxy";
  dsr.PROVIDER = "e2e";
  dsr.REFRESH_CADENCE_S = sdm::proxy::refreshCadenceS(interval_ms);
  dsr.REVISION = std::string(revision);
  dsr.LAST_CHECKED_AT_MS = static_cast<int64_t>(fired_ms);
  auto served = std::make_unique<DSRServedTypeT>();
  served->SCHEMA_CODE = "OMM";
  served->HAS_UPSTREAM_RECORD_COUNT = has_count;
  served->UPSTREAM_RECORD_COUNT = count;
  dsr.SERVED_TYPES.push_back(std::move(served));
  flatbuffers::FlatBufferBuilder b(512);
  FinishDSRBuffer(b, DSR::Pack(b, &dsr, nullptr));
  if (plugin_push_output_ex("source", "DSR.fbs", "$DSR", PLUGIN_PAYLOAD_WIRE_FORMAT_FLATBUFFER, "DSR", 0, 0,
                            b.GetBufferPointer(), b.GetSize()) < 0) {
    return fail("output", "could not emit the $DSR");
  }
  return 0;
}

}  // namespace

extern "C" int serve(void) {
  plugin_reset_output_state();
  return serve_request();
}

extern "C" int refresh(void) {
  plugin_reset_output_state();
  error_code.clear();
  error_message.clear();
  if (refresh_source() != 0) {
    plugin_reset_output_state();
    plugin_set_error(error_code.empty() ? "failed" : error_code.c_str(), error_message.c_str());
    return 1;
  }
  return 0;
}
