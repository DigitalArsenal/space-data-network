package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/storage"
)

// TestStandardSchemaTextBrowserInterop supplies the browser tests with real
// handler responses from this build. No separate schema fixture is maintained.
func TestStandardSchemaTextBrowserInterop(t *testing.T) {
	h, _ := newTestCoreAPIHandler(t)
	type response struct {
		Code   string `json:"code"`
		Text   string `json:"text"`
		Table  string `json:"table"`
		FileID string `json:"fileId"`
	}
	responses := []response{}
	for _, row := range standardsList() {
		_, table, fileID, routed := storage.EngineRelationSchemaText(row.Code)
		if !routed {
			continue
		}
		rec := httptest.NewRecorder()
		h.handleStandardSchemaText(rec, httptest.NewRequest(http.MethodGet, "/api/v1/standards/"+row.Code+".fbs", nil))
		if rec.Code != http.StatusOK || rec.Header().Get(standardSchemaEngineTableHdr) != table || rec.Header().Get(standardSchemaEngineFileIDHdr) != fileID || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Fatalf("%s: response status=%d headers=%v", row.Code, rec.Code, rec.Header())
		}
		responses = append(responses, response{row.Code, rec.Body.String(), table, fileID})
	}
	if len(responses) < 200 {
		t.Fatalf("only %d routed responses", len(responses))
	}
	if os.Getenv("SDN_EXPORT_STANDARD_SCHEMAS") == "1" {
		data, err := json.Marshal(responses)
		if err != nil {
			t.Fatal(err)
		}
		t.Log("SDN_STANDARD_RESPONSES=" + string(data))
	}
}
