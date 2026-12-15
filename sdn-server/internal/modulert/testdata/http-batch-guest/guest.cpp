// http.request_batch test guest (stack #2391): one request to the flow's HTTP mount fetches N upstream URLs through
// sdm_http::fetch, which makes ONE http.request_batch hostcall when the node serves it, and answers one text line per
// request, in request order:
//
//   <index> <STATUS> <RETRIEVED_MS> <URL> <BODY or -> <ERROR or ->
//
// Query: n=<N> (1-64), step=<ms>, timeout=<ms>, hang=<index>. Request i GETs
// <upstream_url>/item/<i>?delay=<(N-1-i)*step>, so the upstream completes them in reverse order; request <hang> GETs
// <upstream_url>/hang/<i> with TIMEOUT_MS <timeout> instead. Config (flows.mounts[].config): upstream_url.
// Host calls go through space_data_module_http.hpp (typedHostcall.hpp, SDS $PIV).
#include <cstdint>
#include <cstdlib>
#include <string>
#include <string_view>
#include <vector>

#include "HttpRequestAbi_generated.h"
#include "HttpResponseAbi_generated.h"
#include "space_data_module_invoke.h"
#include "typedHostcall.hpp"
#include "space_data_module_http.hpp"

namespace {

namespace R = sdn::runtime;

int push_text(uint16_t status, const std::string& body) {
  flatbuffers::FlatBufferBuilder b(body.size() + 256);
  std::vector<flatbuffers::Offset<sdn::http::HttpHeader>> headers = {
      sdn::http::CreateHttpHeader(b, b.CreateString("cache-control"), b.CreateString("no-store")),
      sdn::http::CreateHttpHeader(b, b.CreateString("content-type"), b.CreateString("text/plain; charset=utf-8")),
  };
  const auto header_vector = b.CreateVectorOfSortedTables<sdn::http::HttpHeader>(&headers);
  const auto body_vector = b.CreateVector(reinterpret_cast<const uint8_t*>(body.data()), body.size());
  sdn::http::FinishHttpResponseBuffer(b, sdn::http::CreateHttpResponse(b, status, header_vector, body_vector, 0, 0));
  return plugin_push_output_ex("response", "HttpResponseAbi.fbs", "$HTR", PLUGIN_PAYLOAD_WIRE_FORMAT_FLATBUFFER,
                               "HttpResponse", 0, 0, b.GetBufferPointer(), b.GetSize());
}

// The value of one name=value pair of a query string (no decoding: the test sends digits only).
long query_number(std::string_view query, std::string_view name, long fallback) {
  size_t at = 0;
  while (at <= query.size()) {
    size_t end = query.find('&', at);
    if (end == std::string_view::npos) end = query.size();
    const std::string_view pair = query.substr(at, end - at);
    if (pair.size() > name.size() && pair.substr(0, name.size()) == name && pair[name.size()] == '=') {
      return std::strtol(std::string(pair.substr(name.size() + 1)).c_str(), nullptr, 10);
    }
    at = end + 1;
  }
  return fallback;
}

std::string text_of(const flatbuffers::String* s) { return s && s->size() ? s->str() : std::string("-"); }

int serve_request() {
  const int32_t index = plugin_find_input_index("request", 0);
  const plugin_input_frame_t* frame = index < 0 ? nullptr : plugin_get_input_frame(static_cast<uint32_t>(index));
  if (!frame || !frame->payload || frame->payload_length < 8) return push_text(400, "no $HTQ request frame\n");
  flatbuffers::Verifier verifier(frame->payload, frame->payload_length);
  if (!sdn::http::VerifyHttpRequestBuffer(verifier)) return push_text(400, "the request frame is not a $HTQ\n");
  const auto* request = sdn::http::GetHttpRequest(frame->payload);
  const std::string_view query = request->QUERY() ? std::string_view(request->QUERY()->c_str(), request->QUERY()->size()) : std::string_view();

  const sdm_piv::Config config = sdm_piv::get_config();
  const std::string base = config.ok() ? std::string(config.string("upstream_url")) : std::string();
  if (base.empty()) return push_text(500, "config upstream_url is required\n");
  const long n = query_number(query, "n", 8);
  const long step = query_number(query, "step", 100);
  const long timeout = query_number(query, "timeout", 30000);
  const long hang = query_number(query, "hang", -1);
  if (n < 1 || n > 64 || step < 0 || timeout < 1) return push_text(400, "n is 1-64, step >= 0, timeout >= 1\n");

  std::vector<std::vector<uint8_t>> buffers;
  for (long i = 0; i < n; ++i) {
    flatbuffers::FlatBufferBuilder b(256);
    const std::string url = i == hang ? base + "/hang/" + std::to_string(i)
                                      : base + "/item/" + std::to_string(i) + "?delay=" + std::to_string((n - 1 - i) * step);
    const auto url_offset = b.CreateString(url);
    const auto method = b.CreateString("GET");
    R::HttpRequestBuilder rb(b);
    rb.add_METHOD(method);
    rb.add_URL(url_offset);
    rb.add_TIMEOUT_MS(static_cast<uint32_t>(i == hang ? timeout : 30000));
    R::FinishHttpRequestBuffer(b, rb.Finish());
    buffers.emplace_back(b.GetBufferPointer(), b.GetBufferPointer() + b.GetSize());
  }
  std::vector<const R::HttpRequest*> requests;
  for (const auto& buffer : buffers) requests.push_back(R::GetHttpRequest(buffer.data()));

  std::string out;
  const auto answers = sdm_http::fetch(requests);
  for (size_t i = 0; i < answers.size(); ++i) {
    const auto* answer = R::GetHttpResponse(answers[i].data());
    const std::string body = answer->BODY() && answer->BODY()->size()
                                 ? std::string(reinterpret_cast<const char*>(answer->BODY()->data()), answer->BODY()->size())
                                 : std::string("-");
    out += std::to_string(i) + " " + std::to_string(answer->STATUS()) + " " + std::to_string(answer->RETRIEVED_MS()) + " " +
           text_of(answer->URL()) + " " + body + " " + text_of(answer->ERROR()) + "\n";
  }
  return push_text(200, out);
}

}  // namespace

extern "C" int serve(void) {
  plugin_reset_output_state();
  return serve_request();
}
