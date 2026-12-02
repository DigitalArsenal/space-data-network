package format4

import "github.com/spacedatanetwork/sdn-server/internal/flatsqlrt"

// FenceForTest fences the engine's instance as a trap does.
func FenceForTest(e *Engine, cause error) bool {
	inst, ok := e.ctl.(*flatsqlrt.P4Instance)
	if !ok {
		return false
	}
	inst.Fence(cause)
	return true
}

// Engine stats entries the heap log reads (memory.go).
const (
	StatReaderConns = statReaderConns
	StatHeap        = statHeap
	StatHeapPeak    = statHeapPeak
	StatWriterConns = statWriterConns
)

// HeapLineForTest is the engine's heap log line now.
func HeapLineForTest(e *Engine) (string, bool) { return e.heapLine() }
