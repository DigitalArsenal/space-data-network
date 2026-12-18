package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spacedatanetwork/sdn-server/internal/peers"
)

// The admin-auth user routes (/api/auth/users, /api/auth/users/{xpub}) grant,
// change and revoke who administers this node. With admin.remote_requires_sealed
// at its default (true), the admin listener's wall serves them over a cookie
// session only to a request that originated on this box: a loopback RemoteAddr
// with no forwarding header. A request from another machine, whatever Host it
// names, is refused with sealed_required even when it carries a valid Admin
// cookie, and a loopback request that shows a proxy hop (X-Forwarded-Host and
// friends) is treated as remote, not local.
//
// This exercises the chain main.go builds in front of adminMux:
// adminSecurityMiddleware -> serveAdminMuxRequest.
func TestAuthUserRoutesStayLoopbackLocal(t *testing.T) {
	authHandler, token := newAdminSession(t, peers.Admin)

	reached := 0
	adminMux := http.NewServeMux()
	record := func(w http.ResponseWriter, r *http.Request) {
		reached++
		w.WriteHeader(http.StatusNoContent)
	}
	adminMux.HandleFunc("/api/auth/users", record)
	adminMux.HandleFunc("/api/auth/users/", record)

	wall := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveAdminMuxRequest(w, r, adminMux, true, false, authHandler, notPublicAPI, nil, true)
	})
	chain := adminSecurityMiddleware(wall, "", notPublicAPI)

	send := func(method, path, host, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(`{"trust_level":"admin"}`))
		req.Host = host
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/json")
		// Satisfies the CSRF check so the request reaches the wall it tests.
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.AddCookie(&http.Cookie{Name: "sdn_wallet_session", Value: token})
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req)
		return rec
	}

	refused := []struct {
		name       string
		method     string
		path       string
		host       string
		remoteAddr string
		headers    map[string]string
	}{
		{"foreign Host, remote peer, create", http.MethodPost, "/api/auth/users", "evil.example", "203.0.113.7:4444", nil},
		{"foreign Host, remote peer, update", http.MethodPut, "/api/auth/users/xpub-victim", "evil.example", "203.0.113.7:4444", nil},
		{"foreign Host, remote peer, revoke", http.MethodDelete, "/api/auth/users/xpub-victim", "evil.example", "203.0.113.7:4444", nil},
		{"local Host, remote peer, update", http.MethodPut, "/api/auth/users/xpub-victim", "127.0.0.1:5001", "203.0.113.7:4444", nil},
		{"loopback peer behind a proxy naming a foreign host", http.MethodPut, "/api/auth/users/xpub-victim", "127.0.0.1:5001", "127.0.0.1:50000",
			map[string]string{"X-Forwarded-Host": "evil.example"}},
		{"loopback peer behind a proxy forwarding a remote client", http.MethodPut, "/api/auth/users/xpub-victim", "127.0.0.1:5001", "127.0.0.1:50000",
			map[string]string{"X-Forwarded-For": "203.0.113.7"}},
	}
	for _, tc := range refused {
		rec := send(tc.method, tc.path, tc.host, tc.remoteAddr, tc.headers)
		if reached != 0 {
			t.Fatalf("%s: %s %s reached the user handler (status %d)", tc.name, tc.method, tc.path, rec.Code)
		}
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"sealed_required"`) {
			t.Fatalf("%s: %s %s = %d %s, want 403 sealed_required", tc.name, tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// The same Admin session from this box, with nothing in between, is served.
	for _, remote := range []string{"127.0.0.1:50000", "[::1]:50000"} {
		before := reached
		rec := send(http.MethodPut, "/api/auth/users/xpub-victim", "127.0.0.1:5001", remote, nil)
		if reached != before+1 || rec.Code != http.StatusNoContent {
			t.Fatalf("loopback %s admin update = %d (reached=%v), want it served", remote, rec.Code, reached == before+1)
		}
	}
}
