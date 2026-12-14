// A minimal data_proxy test guest (stack #2365), built by the space-data-module-sdk compiler (build.mjs). It proves
// the node's source route class end to end; scripts/source-proxy-node.e2e.mjs runs it. One module, two methods:
//
//   serve    $HTQ in, $HTR out. GET takes the $QRP request in the query string (lowercase $QRP field names,
//            form-urlencoded; this proxy honours schema_name and limit and refuses any other parameter), POST a
//            size-prefixed $QRP{KIND=Request} body. Either becomes ONE upstream GET
//            <upstream_url>/records?schema=<SCHEMA_NAME>&limit=<LIMIT>. The answer is a size-prefixed
//            $QRP{KIND=Page, SCHEMA_NAME, RECORD_COUNT=n} followed by the n upstream frames byte for byte, with the
//            upstream ETag. A malformed request is a 400 with one $QRP{KIND=Error, ERROR_CODE="bad-query"} frame.
//   refresh  TimerTick in, FlowNotice out. GETs <upstream_url>/revision and storage.writes the source's $DSR
//            (DSR.fbs). LAST_CHECKED_AT_MS is left unset, so the $DSR bytes change only when the revision does.
//
// Config (plugin.getConfig, fed from flows.mounts[].config / flows.services[].config): upstream_url, source_id.
// Host calls go through typedHostcall.hpp (SDS $PIV): http.request and storage.write.
//
// build.mjs inlines the SDK's $HTQ / $HTR headers and the SDS header (QRP, DSR at the SDS 1.339.0 pin) ahead of
// this file, in place of the SDS_HEADERS line below.
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <string>
#include <string_view>
#include <vector>

#include "FlowNotice_generated.h"
#include "space_data_module_invoke.h"
#include "typedHostcall.hpp"
// SDS_HEADERS

namespace {

namespace A = sdn::runtime::Aligned;
namespace R = sdn::runtime;

constexpr const char* kStream = "application/vnd.sdn.flatbuffers.stream";
constexpr const char* kPageCache = "public, max-age=60, stale-while-revalidate=60, stale-if-error=86400";
constexpr uint32_t kDefaultLimit = 100;
constexpr uint32_t kMaxLimit = 10000;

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

// One $QRP Error frame; the HTTP status stays honest beside it.
int push_error(uint16_t status, const char* code, const std::string& message) {
  QRPT qrp;
  qrp.KIND = qrpKind::Error;
  qrp.STATUS = qrpStatus::Error;
  qrp.ERROR_CODE = code;
  qrp.MESSAGE = message;
  return push_htr(status, {{"cache-control", "no-store"}, {"content-type", kStream}}, size_prefixed_qrp(qrp));
}

bool hex_digit(char c, int& out) {
  if (c >= '0' && c <= '9') out = c - '0';
  else if (c >= 'a' && c <= 'f') out = c - 'a' + 10;
  else if (c >= 'A' && c <= 'F') out = c - 'A' + 10;
  else return false;
  return true;
}

// application/x-www-form-urlencoded decoding: '+' is a space, %XX a byte; a broken escape is refused.
bool form_decode(std::string_view in, std::string& out) {
  out.clear();
  for (size_t i = 0; i < in.size(); ++i) {
    if (in[i] == '+') {
      out.push_back(' ');
    } else if (in[i] == '%') {
      int hi = 0, lo = 0;
      if (i + 2 >= in.size() || !hex_digit(in[i + 1], hi) || !hex_digit(in[i + 2], lo)) return false;
      out.push_back(static_cast<char>(hi * 16 + lo));
      i += 2;
    } else {
      out.push_back(in[i]);
    }
  }
  return true;
}

bool parse_u32(std::string_view text, uint32_t& out) {
  if (text.empty() || text.size() > 10) return false;
  uint64_t v = 0;
  for (char c : text) {
    if (c < '0' || c > '9') return false;
    v = v * 10 + static_cast<uint64_t>(c - '0');
  }
  if (v > 0xffffffffull) return false;
  out = static_cast<uint32_t>(v);
  return true;
}

// An SDS code: 1..16 upper-case letters and digits (it is put into the upstream URL verbatim).
bool schema_code(std::string_view s) {
  if (s.empty() || s.size() > 16) return false;
  for (char c : s) {
    if (!((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'))) return false;
  }
  return true;
}

struct Query {
  std::string schema;
  uint32_t limit = kDefaultLimit;
};

// The GET form (JANUS grammar): each parameter a lowercase $QRP field name. This proxy honours schema_name and
// limit; any other parameter, a repeated one, or one without '=' is refused with the reason.
bool parse_get(std::string_view query, Query& q, std::string& why) {
  bool have_schema = false, have_limit = false;
  size_t at = 0;
  while (at <= query.size()) {
    size_t end = query.find('&', at);
    if (end == std::string_view::npos) end = query.size();
    const std::string_view pair = query.substr(at, end - at);
    at = end + 1;
    if (pair.empty()) {
      if (end == query.size()) break;
      continue;
    }
    const size_t eq = pair.find('=');
    std::string key, value;
    if (eq == std::string_view::npos || !form_decode(pair.substr(0, eq), key) || !form_decode(pair.substr(eq + 1), value)) {
      why = "malformed query parameter";
      return false;
    }
    if (key == "schema_name") {
      if (have_schema) { why = "schema_name repeated"; return false; }
      have_schema = true;
      q.schema = value;
    } else if (key == "limit") {
      if (have_limit) { why = "limit repeated"; return false; }
      have_limit = true;
      if (!parse_u32(value, q.limit) || q.limit == 0) { why = "limit is not a positive integer"; return false; }
    } else {
      why = "parameter \"" + key.substr(0, 64) + "\" is not honoured by this proxy (schema_name, limit)";
      return false;
    }
    if (end == query.size()) break;
  }
  if (!have_schema) { why = "schema_name is required"; return false; }
  return true;
}

// The POST form: exactly one size-prefixed $QRP{KIND=Request}. A selection this proxy does not honour is refused.
bool parse_post(const flatbuffers::Vector<uint8_t>* body, Query& q, std::string& why) {
  if (!body || body->size() < 12) { why = "the body is not a size-prefixed $QRP request"; return false; }
  // Copied so the verifier sees an aligned buffer, whatever the envelope's layout.
  std::vector<uint8_t> bytes(body->data(), body->data() + body->size());
  uint32_t size = 0;
  std::memcpy(&size, bytes.data(), 4);
  if (static_cast<size_t>(size) + 4 != bytes.size() || std::memcmp(bytes.data() + 8, "$QRP", 4) != 0) {
    why = "the body is not exactly one size-prefixed $QRP frame";
    return false;
  }
  flatbuffers::Verifier verifier(bytes.data(), bytes.size());
  if (!VerifySizePrefixedQRPBuffer(verifier)) { why = "the $QRP request does not verify"; return false; }
  const QRP* r = GetSizePrefixedQRP(bytes.data());
  if (r->KIND() != qrpKind::Request) { why = "the $QRP frame is not KIND Request"; return false; }
  if ((r->FILTERS() && r->FILTERS()->size()) || (r->SQL() && r->SQL()->size()) || (r->SEARCH() && r->SEARCH()->size()) ||
      (r->CURSOR() && r->CURSOR()->size()) || (r->SORT_FIELD() && r->SORT_FIELD()->size()) || r->SORT_DESC() ||
      r->PAGE() > 1 || r->FROM_EPOCH_MS() || r->TO_EPOCH_MS()) {
    why = "the request selects with fields this proxy does not honour (SCHEMA_NAME, LIMIT)";
    return false;
  }
  q.schema = r->SCHEMA_NAME() ? r->SCHEMA_NAME()->str() : "";
  q.limit = r->LIMIT() ? r->LIMIT() : kDefaultLimit;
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
  if (!frame || !frame->payload || frame->payload_length < 8) return push_error(400, "bad-query", "no $HTQ request frame");
  flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
  if (!sdn::http::VerifyHttpRequestBuffer(verifier)) return push_error(400, "bad-query", "the request frame is not a $HTQ");
  const auto* request = sdn::http::GetHttpRequest(frame->payload);
  const std::string method = request->METHOD() ? request->METHOD()->str() : "GET";

  Query q;
  std::string why;
  bool parsed = false;
  if (method == "GET") {
    parsed = parse_get(request->QUERY() ? request->QUERY()->string_view() : std::string_view(), q, why);
  } else if (method == "POST") {
    parsed = parse_post(request->BODY(), q, why);
  } else {
    return push_error(405, "method-not-allowed", "the records route takes GET or POST");
  }
  if (parsed && !schema_code(q.schema)) {
    parsed = false;
    why = "SCHEMA_NAME is not an SDS code";
  }
  if (parsed && q.limit > kMaxLimit) {
    parsed = false;
    why = "LIMIT exceeds " + std::to_string(kMaxLimit);
  }
  if (!parsed) return push_error(400, "bad-query", why);

  const sdm_piv::Config config = sdm_piv::get_config();
  const std::string base = config_string(config, "upstream_url");
  if (base.empty()) return push_error(500, "unconfigured", "config upstream_url is not set");

  const Upstream u = upstream_get(base + "/records?schema=" + q.schema + "&limit=" + std::to_string(q.limit));
  if (!u.ok) return push_error(502, "upstream", u.error);

  // The upstream's size-prefixed frames, counted (at most LIMIT) and passed on byte for byte.
  uint32_t count = 0;
  size_t at = 0;
  while (at < u.body.size() && count < q.limit) {
    if (u.body.size() - at < 4) return push_error(502, "upstream", "upstream frame length truncated");
    uint32_t size = 0;
    std::memcpy(&size, u.body.data() + at, 4);
    if (size == 0 || u.body.size() - at - 4 < size) return push_error(502, "upstream", "upstream frame past the end");
    at += 4 + size;
    ++count;
  }

  QRPT page;
  page.KIND = qrpKind::Page;
  page.SCHEMA_NAME = q.schema;
  page.RECORD_COUNT = count;
  std::string body = size_prefixed_qrp(page);
  body.append(u.body, 0, at);

  std::vector<Header> headers = {{"cache-control", kPageCache}, {"content-type", kStream}};
  std::string etag = header_value(u.headers, "etag");
  if (!etag.empty()) {
    if (etag.front() != '"' && etag.rfind("W/", 0) != 0) etag = "\"" + etag + "\"";
    headers.push_back({"etag", etag});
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

  const Upstream u = upstream_get(base + "/revision");
  if (!u.ok) return fail("upstream", u.error);
  std::string_view revision(u.body);
  while (!revision.empty() && (revision.back() == '\n' || revision.back() == '\r' || revision.back() == ' ')) revision.remove_suffix(1);
  while (!revision.empty() && (revision.front() == ' ' || revision.front() == '\n')) revision.remove_prefix(1);

  DSRT dsr;
  dsr.SOURCE_ID = source_id;
  dsr.NAME = "Test proxy";
  dsr.PROVIDER = "e2e";
  dsr.REFRESH_CADENCE_S = 60;
  dsr.REVISION = std::string(revision);
  auto served = std::make_unique<DSRServedTypeT>();
  served->SCHEMA_CODE = "OMM";
  dsr.SERVED_TYPES.push_back(std::move(served));
  flatbuffers::FlatBufferBuilder b(512);
  FinishDSRBuffer(b, DSR::Pack(b, &dsr, nullptr));

  A::StorageWriteParams w{};
  if (!sdm_piv::put(w.SCHEMA, "DSR.fbs")) return fail("internal", "schema name");
  w.set_has_SCHEMA(true);
  auto written = sdm_piv::call("storage.write", "StorageWriteParams", w,
                               {sdm_piv::raw("data", b.GetBufferPointer(), b.GetSize())});
  if (!written.ok()) return fail("storage-write", written.error_code() + ": " + written.error_message());

  R::FlowNoticeT notice;
  notice.KIND = R::flowNoticeKind_Info;
  notice.SCHEMA = "DSR.fbs";
  notice.SOURCE_NAME = source_id;
  notice.COUNT = 1;
  notice.REASON = "dsr-written";
  notice.ITEMS = {"revision=" + std::string(revision)};
  flatbuffers::FlatBufferBuilder nb(256);
  R::FinishFlowNoticeBuffer(nb, R::FlowNotice::Pack(nb, &notice, nullptr));
  if (plugin_push_output_ex("report", "FlowNotice.fbs", "FNTC", PLUGIN_PAYLOAD_WIRE_FORMAT_FLATBUFFER, "FlowNotice", 0, 0,
                            nb.GetBufferPointer(), nb.GetSize()) < 0) {
    return fail("output", "could not emit the FlowNotice");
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
