package node

import (
	"bufio"
	"context"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	logging "github.com/ipfs/go-log/v2"
)

// The handler line is held to one per handlerReportEvery. Copies dropped
// after the last line of a burst must still be logged once the interval ends,
// with no later message on the topic to trigger it: the rollout-races E2E sums
// these lines right after a flood, and before the trailing report it saw only
// the copies dropped in the flood's first interval (CI run 47521689434: 2952
// logged by the assertion, the other 3047 logged 2 ms after it, on the next
// message).
func TestUpdateSignalDroppedCopiesReportedAfterBurst(t *testing.T) {
	if err := logging.SetLogLevel("sdn-node", "info"); err != nil {
		t.Fatal(err)
	}
	pipe := logging.NewPipeReader(logging.PipeFormat(logging.PlaintextOutput))
	var mu sync.Mutex
	var lines []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(pipe)
		for scanner.Scan() {
			mu.Lock()
			lines = append(lines, scanner.Text())
			mu.Unlock()
		}
	}()
	t.Cleanup(func() { pipe.Close(); <-done })
	logged := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}

	data := []byte("not a signal: known by its bytes")
	s := &UpdateSignalSubscriber{}
	s.mu.Lock()
	s.inflight = map[[32]byte]bool{signalKey(data): true}
	// A line was just written: every copy below falls inside the interval.
	s.handlersReportedAt = time.Now()
	s.mu.Unlock()

	const copies = 500
	for i := 0; i < copies; i++ {
		s.dispatch(context.Background(), data)
	}

	line := regexp.MustCompile(`copies of signals being handled or just handled dropped: (\d+)`)
	total := func() int {
		n := 0
		for _, entry := range logged() {
			if m := line.FindStringSubmatch(entry); m != nil {
				v, _ := strconv.Atoi(m[1])
				n += v
			}
		}
		return n
	}
	if got := total(); got != 0 {
		t.Fatalf("logged %d dropped copies inside the interval, want the line held back", got)
	}
	deadline := time.Now().Add(handlerReportEvery + 2*time.Second)
	for total() < copies && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := total(); got != copies {
		t.Fatalf("after the burst and no further message, the handler lines report %d dropped copies, want %d", got, copies)
	}
	s.mu.Lock()
	pending := s.handlersReportDue
	s.mu.Unlock()
	if pending != nil {
		t.Fatal("a trailing report is still armed after it was written")
	}
	// Nothing more to report: no further line.
	before := len(logged())
	time.Sleep(handlerReportEvery + 500*time.Millisecond)
	if after := len(logged()); after != before {
		t.Fatalf("%d more handler lines with nothing to report", after-before)
	}
}
