package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// Manual live test (SDN_BOND_LIVE=1): drives the embedded module against the
// real free services with real addresses. Not part of CI — network-dependent.
func TestBondModuleLiveManual(t *testing.T) {
	if os.Getenv("SDN_BOND_LIVE") != "1" {
		t.Skip("set SDN_BOND_LIVE=1 for the live attestation test")
	}
	addrs := bondAddresses{Btc: "bc1qmkz6j54pqnx8f65qupktz35xyw4xqn5scjnqxk"}
	if v := os.Getenv("SDN_BOND_ADDRS"); v != "" { // btc,eth,sol
		parts := append(strings.Split(v, ","), "", "", "")
		addrs = bondAddresses{Btc: parts[0], Eth: parts[1], Sol: parts[2]}
	}
	ctx := context.Background()
	out, err := invokeBondAttestation(ctx, addrs)
	if err != nil {
		t.Fatalf("attest: %v", err)
	}
	body, _ := bondJSON(out, "live", time.Now())
	t.Logf("attestation: %s", body)
	if !bondComplete(out) {
		t.Fatalf("live balances are incomplete: %s", body)
	}
	// Repeated GETs must not receive a bodyless 304 from host validator reuse.
	out, err = invokeBondAttestation(ctx, addrs)
	if err != nil {
		t.Fatal(err)
	}
	if !bondComplete(out) {
		t.Fatalf("repeat lookup failed: %x", out)
	}
}
