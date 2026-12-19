package trust

import (
	"testing"
)

// fixture: eve evaluates subjects over this web.
//
//	eve -> alice (0.9)      alice, bob, carol all trust dave
//	eve -> bob   (0.8)      stranger also trusts dave (outside eve's web)
//	alice -> carol (0.7)    → dave's trusters: alice, bob, carol, stranger
//	                          among eve's web: alice, bob, carol (3 of 4)
func fixtureGraph(t *testing.T) *Graph {
	t.Helper()
	g := NewGraph()
	for _, e := range []Edge{
		{Truster: "eve", Trustee: "alice", Weight: 0.9},
		{Truster: "eve", Trustee: "bob", Weight: 0.8},
		{Truster: "alice", Trustee: "carol", Weight: 0.7},
		{Truster: "alice", Trustee: "dave", Weight: 0.6},
		{Truster: "bob", Trustee: "dave", Weight: 0.5},
		{Truster: "carol", Trustee: "dave", Weight: 0.4},
		{Truster: "stranger", Trustee: "dave", Weight: 1.0},
	} {
		if err := g.SetEdge(e); err != nil {
			t.Fatalf("fixture edge %s->%s: %v", e.Truster, e.Trustee, err)
		}
	}
	return g
}

func fixtureFunds() MemoryFundsProvider {
	return MemoryFundsProvider{
		"dave": {
			{Type: FundStablecoin, Location: "0xdave", Amount: 50_000},
			{Type: FundBTC, Location: "bc1dave", Amount: 10_000},
			{Type: "exotic", Location: "?", Amount: 1_000}, // unknown type → FundOther weight
		},
		"alice":    {{Type: FundStablecoin, Location: "0xalice", Amount: 100_000}},
		"bob":      {{Type: FundETH, Location: "0xbob", Amount: 200_000}},
		"carol":    {{Type: FundBTC, Location: "bc1carol", Amount: 50_000}},
		"stranger": {{Type: FundStablecoin, Location: "0xs", Amount: 1_000_000}},
	}
}
