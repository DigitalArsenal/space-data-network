package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/DSS"
)

func newSyncTestMux(t *testing.T, deps *AdminMountDeps) (*http.ServeMux, *SyncHandler) {
	t.Helper()
	h := NewSyncHandler(deps)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux, h
}

func syncFrames(t *testing.T, mux *http.ServeMux, method, target string, body []byte) (*httptest.ResponseRecorder, [][]byte) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", StreamContentType)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	frames, err := SplitFrames(rec.Body.Bytes())
	if err != nil {
		t.Fatalf("%s %s: body is not a frame stream: %v", method, target, err)
	}
	if got := rec.Header().Get("Content-Type"); got != StreamContentType {
		t.Fatalf("%s %s: Content-Type = %q", method, target, got)
	}
	return rec, frames
}

func decodeDSSFrame(t *testing.T, frame []byte) *DSS.DSS {
	t.Helper()
	if got := FrameIdentifier(frame); got != "$DSS" {
		t.Fatalf("frame identifier = %q, want $DSS", got)
	}
	dss, err := DecodeDSS(frame)
	if err != nil {
		t.Fatalf("DecodeDSS: %v", err)
	}
	return dss
}

func findDSS(t *testing.T, frames [][]byte, schema, provider, source string) *DSS.DSS {
	t.Helper()
	for _, frame := range frames {
		dss := decodeDSSFrame(t, frame)
		if string(dss.SCHEMA_NAME()) == schema && string(dss.PROVIDER_ID()) == provider && string(dss.SOURCE_NAME()) == source {
			return dss
		}
	}
	t.Fatalf("no $DSS for %s/%s/%s among %d frames", schema, provider, source, len(frames))
	return nil
}
