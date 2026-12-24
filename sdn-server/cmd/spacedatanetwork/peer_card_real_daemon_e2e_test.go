package main

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalArsenal/spacedatastandards.org/lib/go/EPM"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
)

// oneTextManyKeys is an identity card under the 64 KiB limit whose 4,000 key
// entries all name one 45 KB string.
func oneTextManyKeys() []byte {
	b := flatbuffers.NewBuilder(epm.MaxEPMSize)
	text, signature := b.CreateString(strings.Repeat("k", 45_000)), b.CreateString("00")
	EPM.CryptoKeyStart(b)
	EPM.CryptoKeyAddPUBLIC_KEY(b, text)
	EPM.CryptoKeyAddKEY_ADDRESS(b, text)
	EPM.CryptoKeyAddKEY_TYPE(b, EPM.KeyTypeSigning)
	key := EPM.CryptoKeyEnd(b)
	const entries = 4_000
	EPM.EPMStartKEYSVector(b, entries)
	for i := 0; i < entries; i++ {
		b.PrependUOffsetT(key)
	}
	keys := b.EndVector(entries)
	EPM.EPMStart(b)
	EPM.EPMAddKEYS(b, keys)
	EPM.EPMAddSIGNATURE(b, signature)
	EPM.EPMAddSIGNATURE_TIMESTAMP(b, time.Now().Unix())
	EPM.FinishSizePrefixedEPMBuffer(b, EPM.EPMEnd(b))
	return b.FinishedBytes()
}

// TestPeerCardStaysSmall: a peer that answers the node's request for its
// identity card with one that expands far past its size costs the node nothing
// (stack #3985).
func TestPeerCardStaysSmall(t *testing.T) {
	if os.Getenv("SDN_E2E_PUBLICATION") != "1" {
		t.Skip("set SDN_E2E_PUBLICATION=1 for a peer's card on a real daemon")
	}
	card := oneTextManyKeys()
	if len(card) > epm.MaxEPMSize {
		t.Fatalf("the card has %d bytes", len(card))
	}
	d := newPublicationDaemon(t, publicationBinary(t), "peer-card", "", "", "keep-all")
	d.start(t)
	memory := func() int {
		t.Helper()
		out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(d.cmd.Process.Pid)).Output()
		if err != nil {
			t.Fatal(err)
		}
		kb, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			t.Fatal(err)
		}
		return kb / 1024
	}

	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var sent atomic.Int32
	h.SetStreamHandler(epm.EPMExchangeProtocolID, func(s network.Stream) {
		defer s.Close()
		_ = s.SetDeadline(time.Now().Add(30 * time.Second))
		var request [4]byte
		if _, err := io.ReadFull(s, request[:]); err != nil {
			return
		}
		header := make([]byte, 8)
		binary.LittleEndian.PutUint32(header[4:], uint32(len(card)))
		if _, err := s.Write(append(header, card...)); err == nil {
			sent.Add(1)
		}
	})
	node, err := peer.AddrInfoFromString(d.address)
	if err != nil {
		t.Fatal(err)
	}
	before := memory()
	if err := h.Connect(context.Background(), *node); err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(3 * time.Minute); sent.Load() == 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the node never asked the peer for its card")
		}
	}
	most := before
	for until := time.Now().Add(10 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		most = max(most, memory())
	}
	t.Logf("a card of %d bytes, sent %d time(s): the node's memory went from %d to %d MB at most", len(card), sent.Load(), before, most)
	if most-before > 150 {
		t.Fatalf("one card cost the node %d MB", most-before)
	}
	d.request(t, http.MethodGet, "/api/v1/id", "", nil, http.StatusOK)
}
