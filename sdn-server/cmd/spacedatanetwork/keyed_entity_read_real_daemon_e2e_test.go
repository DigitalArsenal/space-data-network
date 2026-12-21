package main

// Stack #3229: Keyed read of one organization's $EPM (with logo) and its
// linked $SIT sites (via SITParty.ORGANIZATION_ID), plus compact prefix search
// over names/aliases without downloading logos, working signed out behind the
// production auth + remote_requires_sealed wall while strictly enforcing
// storage.private_schemas + storage.public_epm_providers.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/QRP"
	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/SIT"
	flatbuffers "github.com/google/flatbuffers/go"
)

func buildOrgEPMFrame(entityType EPM.EntityType, orgID, dn, legalName string, aliases []string, website, parentOrgID, photoURI string) []byte {
	b := flatbuffers.NewBuilder(len(photoURI) + 512)
	str := func(s string) flatbuffers.UOffsetT {
		if s == "" {
			return 0
		}
		return b.CreateString(s)
	}
	dnOff := str(dn)
	legalOff := str(legalName)
	orgOff := str(orgID)
	webOff := str(website)
	parentOff := str(parentOrgID)
	photoOff := str(photoURI)
	var aliasesVec flatbuffers.UOffsetT
	if len(aliases) > 0 {
		offs := make([]flatbuffers.UOffsetT, len(aliases))
		for i, a := range aliases {
			offs[i] = b.CreateString(a)
		}
		EPM.EPMStartALTERNATE_NAMESVector(b, len(offs))
		for i := len(offs) - 1; i >= 0; i-- {
			b.PrependUOffsetT(offs[i])
		}
		aliasesVec = b.EndVector(len(offs))
	}
	EPM.EPMStart(b)
	EPM.EPMAddENTITY_TYPE(b, entityType)
	if dnOff != 0 {
		EPM.EPMAddDN(b, dnOff)
	}
	if legalOff != 0 {
		EPM.EPMAddLEGAL_NAME(b, legalOff)
	}
	if aliasesVec != 0 {
		EPM.EPMAddALTERNATE_NAMES(b, aliasesVec)
	}
	if orgOff != 0 {
		EPM.EPMAddORGANIZATION_ID(b, orgOff)
	}
	if webOff != 0 {
		EPM.EPMAddWEBSITE(b, webOff)
	}
	if parentOff != 0 {
		EPM.EPMAddPARENT_ORGANIZATION_ID(b, parentOff)
	}
	if photoOff != 0 {
		EPM.EPMAddPHOTO(b, photoOff)
	}
	EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

func buildLinkedSITFrame(id, name string, partyOrgIDs ...string) []byte {
	b := flatbuffers.NewBuilder(512)
	idOff := b.CreateString(id)
	nameOff := b.CreateString(name)
	var partiesVec flatbuffers.UOffsetT
	if len(partyOrgIDs) > 0 {
		partyOffs := make([]flatbuffers.UOffsetT, len(partyOrgIDs))
		for i, oid := range partyOrgIDs {
			oidOff := b.CreateString(oid)
			pNameOff := b.CreateString("Party-" + oid)
			SIT.SITPartyStart(b)
			SIT.SITPartyAddNAME(b, pNameOff)
			SIT.SITPartyAddORGANIZATION_ID(b, oidOff)
			partyOffs[i] = SIT.SITPartyEnd(b)
		}
		SIT.SITStartPARTIESVector(b, len(partyOffs))
		for i := len(partyOffs) - 1; i >= 0; i-- {
			b.PrependUOffsetT(partyOffs[i])
		}
		partiesVec = b.EndVector(len(partyOffs))
	}
	SIT.SITStart(b)
	SIT.SITAddID(b, idOff)
	SIT.SITAddNAME(b, nameOff)
	if partiesVec != 0 {
		SIT.SITAddPARTIES(b, partiesVec)
	}
	SIT.FinishSizePrefixedSITBuffer(b, SIT.SITEnd(b))
	return append([]byte(nil), b.FinishedBytes()...)
}

func splitSizePrefixedFrames(t *testing.T, body []byte) [][]byte {
	t.Helper()
	var frames [][]byte
	for at := 0; at < len(body); {
		if at+4 > len(body) {
			t.Fatalf("truncated frame prefix at %d of %d", at, len(body))
		}
		n := int(binary.LittleEndian.Uint32(body[at : at+4]))
		if n <= 0 || at+4+n > len(body) {
			t.Fatalf("invalid frame length %d at %d of %d", n, at, len(body))
		}
		frames = append(frames, body[at+4:at+4+n])
		at += 4 + n
	}
	return frames
}

func TestKeyedEntityReadRealDaemon(t *testing.T) {
	const (
		publicProvider  = "org-directory-e2e"
		privateProvider = "private-internal-e2e"
	)
	exe := publicationBinary(t)
	d := newPublicationDaemon(t, exe, "keyed-entity-read", "", "", "keep-all")
	localPublishPort := freeLoopbackPort(t)
	localPublishAddr := fmt.Sprintf("127.0.0.1:%d", localPublishPort)
	rawCfg, err := os.ReadFile(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(rawCfg)
	cfg = strings.Replace(cfg, "  remote_requires_sealed: false", "  remote_requires_sealed: true", 1)
	cfg = strings.Replace(cfg,
		"storage:\n",
		fmt.Sprintf("storage:\n  private_schemas:\n    - \"EPM.fbs\"\n  public_epm_providers:\n    - %q\n", publicProvider), 1)
	cfg = strings.Replace(cfg,
		"publishing:\n  enabled: true\n",
		fmt.Sprintf("publishing:\n  enabled: true\n  local_publish_addr: %q\n", localPublishAddr), 1)
	if err := os.WriteFile(d.cfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d.start(t)

	// Publish helper using the loopback-only local_publish_addr (same as flows).
	publishRaw := func(schema, provider, source, batch string, frames ...[]byte) {
		t.Helper()
		var body []byte
		for _, f := range frames {
			body = append(body, f...)
		}
		q := url.Values{"provider_id": {provider}, "source_name": {source}, "batch_id": {batch}}
		req, err := http.NewRequest(http.MethodPost, "http://"+localPublishAddr+"/api/v1/data/publish/batch/"+schema+"?"+q.Encode(), bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", publicationStreamType)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("publish %s %s/%s HTTP %d: %s", schema, provider, source, resp.StatusCode, string(raw))
		}
	}

	// Signed-out remote client helper (X-Forwarded-For simulates Cloudflare / remote browser).
	signedOutReq := func(method, path string, headers map[string]string, body []byte) (int, http.Header, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, d.base+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-For", "203.0.113.42")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, out
	}

	// Confirm the production remote_requires_sealed wall IS active on /api/v1/data/query!
	if status, _, body := signedOutReq(http.MethodPost, "/api/v1/data/query", map[string]string{"Content-Type": publicationStreamType}, nil); status != http.StatusForbidden || !strings.Contains(string(body), "sealed_required") {
		t.Fatalf("signed-out /api/v1/data/query answered HTTP %d %s, want 403 sealed_required", status, string(body))
	}

	// Build realistic ~16 KiB logo data URIs per organization.
	logoA := "data:image/png;base64," + strings.Repeat("QUFB", 4096)
	logoB := "data:image/png;base64," + strings.Repeat("QkJC", 4096)
	logoSub := "data:image/png;base64," + strings.Repeat("Q0ND", 4096)

	// Seed 3 public Organization $EPMs, 1 private User $EPM in the SAME provider
	// (must NOT be exposed), and 1 Organization $EPM in a non-admitted provider
	// (must NOT be exposed).
	publishRaw("EPM.fbs", publicProvider, "organizations", "b1",
		buildOrgEPMFrame(EPM.EntityTypeOrganization, "org-orbital-alpha", "Orbital Alpha", "Orbital Alpha Aerospace Corp",
			[]string{"OAA", "Alpha Dynamics"}, "https://orbital-alpha.example", "", logoA),
		buildOrgEPMFrame(EPM.EntityTypeOrganization, "org-lunar-beta", "Lunar Beta", "Lunar Beta Systems Inc",
			[]string{"LBS", "Selene Works"}, "https://lunar-beta.example", "", logoB),
		buildOrgEPMFrame(EPM.EntityTypeOrganization, "org-orbital-sub", "Alpha Propulsion", "Alpha Propulsion LLC",
			[]string{"AP-Sub"}, "https://propulsion.orbital-alpha.example", "org-orbital-alpha", logoSub),
		buildOrgEPMFrame(EPM.EntityTypeUser, "user-secret-1", "Secret User", "Secret User Legal",
			[]string{"SecretAlias"}, "", "", ""),
	)
	publishRaw("EPM.fbs", privateProvider, "internal-orgs", "b1",
		buildOrgEPMFrame(EPM.EntityTypeOrganization, "org-private-hidden", "Hidden Corp", "Hidden Corp Private",
			[]string{"Orbital Secret"}, "", "", logoA),
	)

	// Seed 3 $SIT sites linked via SITParty.ORGANIZATION_ID.
	publishRaw("SIT.fbs", "site-directory-e2e", "ground-stations", "s1",
		buildLinkedSITFrame("sit-a1", "Alpha Ground Station 1", "org-orbital-alpha"),
		buildLinkedSITFrame("sit-a2", "Alpha Tracking Complex 2", "org-orbital-alpha", "org-lunar-beta"),
		buildLinkedSITFrame("sit-b1", "Beta Deep Space Dish", "org-lunar-beta"),
	)

	// 1. Search bar prefix search (signed out, NO logo bytes!).
	status, hdr, body := signedOutReq(http.MethodGet, "/api/v1/data/entities?q=orbital", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("signed-out prefix search HTTP %d: %s", status, string(body))
	}
	if ct := hdr.Get("Content-Type"); ct != publicationStreamType {
		t.Fatalf("prefix search Content-Type = %q, want %q", ct, publicationStreamType)
	}
	// Must be compact (strictly smaller than one 16 KiB logo — ZERO logo bytes!).
	if len(body) >= 4096 {
		t.Fatalf("prefix search response is %d bytes (too large; must not include logo bytes)", len(body))
	}
	if bytes.Contains(body, []byte("data:image/png")) {
		t.Fatal("prefix search response leaked logo data URI")
	}
	t.Logf("prefix search 'orbital' answer (no logo bytes): %d bytes", len(body))
	frames := splitSizePrefixedFrames(t, body)
	if len(frames) != 1 {
		t.Fatalf("prefix search returned %d frames, want 1 $QRP page", len(frames))
	}
	page := QRP.GetRootAsQRP(frames[0], 0)
	if page.ROWSLength() != 2 {
		t.Fatalf("prefix search 'orbital' returned %d rows, want 2 (org-orbital-alpha + org-orbital-sub; private/user must be hidden)", page.ROWSLength())
	}
	var gotIDs []string
	for r := 0; r < page.ROWSLength(); r++ {
		var row QRP.QRPRow
		var cell QRP.QRPValue
		page.ROWS(&row, r)
		row.CELLS(&cell, 0)
		gotIDs = append(gotIDs, string(cell.TEXT_VALUE()))
	}
	if !strings.Contains(strings.Join(gotIDs, ","), "org-orbital-alpha") || !strings.Contains(strings.Join(gotIDs, ","), "org-orbital-sub") {
		t.Fatalf("prefix search 'orbital' returned org IDs %v", gotIDs)
	}

	// Alias + word-start prefix search ("selene" matches Lunar Beta's alias "Selene Works";
	// "dynamics" matches Orbital Alpha's alias word "Alpha Dynamics").
	for _, tc := range []struct{ q, wantID string }{
		{"selene", "org-lunar-beta"},
		{"dynamics", "org-orbital-alpha"},
		{"org-lunar-beta", "org-lunar-beta"},
	} {
		st, _, raw := signedOutReq(http.MethodGet, "/api/v1/data/entities?q="+url.QueryEscape(tc.q), nil, nil)
		if st != http.StatusOK {
			t.Fatalf("search q=%q HTTP %d", tc.q, st)
		}
		fs := splitSizePrefixedFrames(t, raw)
		p := QRP.GetRootAsQRP(fs[0], 0)
		if p.ROWSLength() != 1 {
			t.Fatalf("search q=%q returned %d rows, want 1", tc.q, p.ROWSLength())
		}
		var row QRP.QRPRow
		var cell QRP.QRPValue
		p.ROWS(&row, 0)
		row.CELLS(&cell, 0)
		if got := string(cell.TEXT_VALUE()); got != tc.wantID {
			t.Fatalf("search q=%q got %q, want %q", tc.q, got, tc.wantID)
		}
	}

	// Privacy: searching for the User EPM or non-admitted provider org returns 0 rows.
	for _, hiddenQ := range []string{"secret", "hidden", "user-secret-1", "org-private-hidden"} {
		st, _, raw := signedOutReq(http.MethodGet, "/api/v1/data/entities?q="+url.QueryEscape(hiddenQ), nil, nil)
		if st != http.StatusOK {
			t.Fatalf("hidden search q=%q HTTP %d", hiddenQ, st)
		}
		p := QRP.GetRootAsQRP(splitSizePrefixedFrames(t, raw)[0], 0)
		if p.ROWSLength() != 0 {
			t.Fatalf("hidden search q=%q leaked %d rows", hiddenQ, p.ROWSLength())
		}
	}

	// 2. Single keyed $EPM fetch (signed out, full FlatBuffer WITH logo!).
	st, epmHdr, epmBody := signedOutReq(http.MethodGet, "/api/v1/data/entities/org-orbital-alpha", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET entity org-orbital-alpha HTTP %d: %s", st, string(epmBody))
	}
	if ct := epmHdr.Get("Content-Type"); ct != "application/x-flatbuffers" {
		t.Fatalf("entity Content-Type = %q, want application/x-flatbuffers", ct)
	}
	etag := epmHdr.Get("ETag")
	if etag == "" {
		t.Fatal("entity response missing ETag")
	}
	parsedEPM := EPM.GetRootAsEPM(epmBody, 0)
	if string(parsedEPM.ORGANIZATION_ID()) != "org-orbital-alpha" || string(parsedEPM.DN()) != "Orbital Alpha" {
		t.Fatalf("decoded EPM mismatch: org=%q dn=%q", string(parsedEPM.ORGANIZATION_ID()), string(parsedEPM.DN()))
	}
	if string(parsedEPM.PHOTO()) != logoA {
		t.Fatalf("decoded EPM PHOTO length = %d, want %d (logo must be preserved verbatim)", len(parsedEPM.PHOTO()), len(logoA))
	}
	t.Logf("single keyed $EPM answer with 16 KiB logo: %d bytes (ETag %s)", len(epmBody), etag)

	// Conditional GET -> 304 Not Modified; private/unknown entity -> 404.
	if st304, _, _ := signedOutReq(http.MethodGet, "/api/v1/data/entities/org-orbital-alpha", map[string]string{"If-None-Match": etag}, nil); st304 != http.StatusNotModified {
		t.Fatalf("conditional entity GET HTTP %d, want 304", st304)
	}
	for _, forbiddenID := range []string{"user-secret-1", "org-private-hidden", "org-nonexistent"} {
		if st404, _, _ := signedOutReq(http.MethodGet, "/api/v1/data/entities/"+forbiddenID, nil, nil); st404 != http.StatusNotFound {
			t.Fatalf("GET entity %s HTTP %d, want 404", forbiddenID, st404)
		}
	}

	// 3. Linked $SIT sites by ORGANIZATION_ID (signed out, $QRP + verbatim $SIT frames).
	st, _, sitBody := signedOutReq(http.MethodGet, "/api/v1/data/entities/org-orbital-alpha/records?schema=SIT.fbs", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET linked SIT HTTP %d: %s", st, string(sitBody))
	}
	sitFrames := splitSizePrefixedFrames(t, sitBody)
	if len(sitFrames) != 3 { // 1 $QRP Page header + 2 $SIT records (sit-a1, sit-a2)
		t.Fatalf("linked SIT stream returned %d frames, want 3 (1 QRP + 2 SIT)", len(sitFrames))
	}
	sitHeader := QRP.GetRootAsQRP(sitFrames[0], 0)
	if sitHeader.RECORD_COUNT() != 2 || sitHeader.TOTAL_COUNT() != 2 {
		t.Fatalf("linked SIT header count=%d total=%d, want 2/2", sitHeader.RECORD_COUNT(), sitHeader.TOTAL_COUNT())
	}
	gotSites := map[string]bool{}
	for _, sf := range sitFrames[1:] {
		s := SIT.GetRootAsSIT(sf, 0)
		gotSites[string(s.ID())] = true
	}
	if !gotSites["sit-a1"] || !gotSites["sit-a2"] || gotSites["sit-b1"] {
		t.Fatalf("linked SIT IDs for org-orbital-alpha = %v, want sit-a1 + sit-a2 only", gotSites)
	}

	// Linked child subsidiaries via PARENT_ORGANIZATION_ID (?schema=EPM.fbs).
	st, _, subBody := signedOutReq(http.MethodGet, "/api/v1/data/entities/org-orbital-alpha/records?schema=EPM.fbs", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET subsidiary EPM HTTP %d", st)
	}
	subFrames := splitSizePrefixedFrames(t, subBody)
	if len(subFrames) != 2 {
		t.Fatalf("subsidiary EPM stream returned %d frames, want 2 (1 QRP + 1 child EPM)", len(subFrames))
	}
	child := EPM.GetRootAsEPM(subFrames[1], 0)
	if string(child.ORGANIZATION_ID()) != "org-orbital-sub" {
		t.Fatalf("child EPM org_id = %q, want org-orbital-sub", string(child.ORGANIZATION_ID()))
	}

	// 4. Freshness after new ingest: new org + linked site become visible immediately.
	publishRaw("EPM.fbs", publicProvider, "organizations", "b2",
		buildOrgEPMFrame(EPM.EntityTypeOrganization, "org-mars-gamma", "Mars Gamma", "Mars Gamma Industries",
			[]string{"MGI"}, "https://mars-gamma.example", "", logoB),
	)
	publishRaw("SIT.fbs", "site-directory-e2e", "ground-stations", "s2",
		buildLinkedSITFrame("sit-g1", "Gamma Mars Relay", "org-mars-gamma"),
	)
	if st, _, raw := signedOutReq(http.MethodGet, "/api/v1/data/entities/org-mars-gamma", nil, nil); st != http.StatusOK {
		t.Fatalf("newly ingested org-mars-gamma HTTP %d: %s", st, string(raw))
	}
	st, _, gSites := signedOutReq(http.MethodGet, "/api/v1/data/entities/org-mars-gamma/records?schema=SIT.fbs", nil, nil)
	if st != http.StatusOK || len(splitSizePrefixedFrames(t, gSites)) != 2 {
		t.Fatalf("newly ingested org-mars-gamma linked sites HTTP %d frames=%d, want 200 / 2", st, len(splitSizePrefixedFrames(t, gSites)))
	}
}
