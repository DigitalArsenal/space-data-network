package flatsqlrt

// C host I/O module tests (design §5.4, §18 T5 #3/#4, A12, A23, A29). These
// call the module's C entry points directly; psinstance_test.go drives the
// same code through real guest threads.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const childEnv = "SDN_HIO_CHILD"

// runChild runs a scenario that needs its own RLIMIT_NOFILE, in a child
// process, and prints its JSON result on stdout.
func runChild(name string) int {
	var res interface{}
	var err error
	switch name {
	case "lru":
		res, err = childLRU()
	case "revoke":
		res, err = childRevokeReplacement()
	default:
		err = fmt.Errorf("unknown child scenario %q", name)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_ = json.NewEncoder(os.Stdout).Encode(res)
	return 0
}

type lruResult struct {
	Rlimit, Files, Rounds, Budget   int
	Ops, Errors, Evictions, Reopens int64
	MaxOpen                         int64
	ProcessFDs                      int
}

func childLRU() (lruResult, error) {
	res := lruResult{Rlimit: 256, Files: 10000, Rounds: 3, Budget: 160}
	if err := setNoFileSoft(uint64(res.Rlimit)); err != nil {
		return res, err
	}
	st, err := OpenNativeStore(os.Getenv("SDN_HIO_ROOT"))
	if err != nil {
		return res, err
	}
	h, err := NewNativeHostIO(st, HostIOWriter, res.Budget, 1<<15)
	if err != nil {
		return res, err
	}
	handles := make([]int32, res.Files)
	for i := range handles {
		// CREATE_PARENTS (and its directory fsyncs) only for each directory's
		// first file: this test is about fd cycling, not directory durability.
		flags := ioFlagRead | ioFlagWrite | ioFlagCreate
		if i < 97 {
			flags |= ioFlagCreateParents
		}
		handles[i] = h.Open(fmt.Sprintf("p/%04x/d-%06x.fsd", i%97, i), flags)
		if handles[i] <= 0 {
			return res, fmt.Errorf("open %d: %d", i, handles[i])
		}
	}
	peak := 0
	buf := make([]byte, 64)
	for round := 0; round < res.Rounds; round++ {
		for i, fd := range handles {
			copy(buf, fmt.Sprintf("file %06d round %d", i, round))
			if n := h.WriteAt(fd, buf, int64(64*round)); n != int32(len(buf)) {
				res.Errors++
			}
			got := make([]byte, 64)
			if n := h.ReadAt(fd, got, int64(64*round)); n != 64 || !bytes.Equal(got, buf) {
				res.Errors++
			}
			res.Ops += 2
			if i%1000 == 0 {
				if n := countOpenFDs(); n > peak {
					peak = n
				}
			}
		}
	}
	s := h.Stats()
	res.Errors += s.Errors
	res.Evictions, res.Reopens, res.MaxOpen, res.ProcessFDs = s.LRUEvictions, s.Reopens, s.MaxOpenFDs, peak
	return res, nil
}

type revokeResult struct {
	Rlimit             int
	RevokeDrain        time.Duration
	BlockedWriteResult int32
	WritesAfterRevoke  int64
	CallsAfterRevoke   int64
	Parked             int64
	RevokedFileChanges int
	ReplacementFiles   int
	ReplacementErrors  int
	ForeignBytes       int
}

func childRevokeReplacement() (revokeResult, error) {
	res := revokeResult{Rlimit: 64, ReplacementFiles: 1000}
	if err := setNoFileSoft(uint64(res.Rlimit)); err != nil {
		return res, err
	}
	root := os.Getenv("SDN_HIO_ROOT")
	st, err := OpenNativeStore(root)
	if err != nil {
		return res, err
	}
	old, err := NewNativeHostIO(st, HostIOWriter, 8, 1024)
	if err != nil {
		return res, err
	}
	const oldFiles = 8
	var handles [oldFiles]int32
	for i := range handles {
		if handles[i] = old.Open(fmt.Sprintf("old/f%d", i), ioFlagRead|ioFlagWrite|ioFlagCreate|ioFlagCreateParents); handles[i] <= 0 {
			return res, fmt.Errorf("old open %d", handles[i])
		}
	}
	marker := bytes.Repeat([]byte{0xEE}, 512)
	var stop atomic.Bool
	var wg sync.WaitGroup
	// Hammer threads: pwrite the marker as fast as they can, forever.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			runtime.LockOSThread()
			for i := 0; !stop.Load(); i++ {
				old.WriteAt(handles[(w+i)%oldFiles], marker, int64(512*(i%64)))
			}
		}(w)
	}
	time.Sleep(50 * time.Millisecond)
	// One writer blocked inside a host call across the revoke.
	old.SetFault(0, 150*time.Millisecond)
	blocked := make(chan int32, 1)
	go func() { blocked <- old.WriteAt(handles[0], marker, 0) }()
	time.Sleep(20 * time.Millisecond)

	// The replacement starts opening files the moment the revoke begins.
	replacement, err := NewNativeHostIO(st, HostIOWriter, 16, 4096)
	if err != nil {
		return res, err
	}
	replErrs := make(chan int, 1)
	go func() {
		errs := 0
		for i := 0; i < res.ReplacementFiles; i++ {
			flags := ioFlagRead | ioFlagWrite | ioFlagCreate
			if i == 0 {
				flags |= ioFlagCreateParents
			}
			fd := replacement.Open(fmt.Sprintf("new/f%04d", i), flags)
			if fd <= 0 {
				errs++
				continue
			}
			pattern := bytes.Repeat([]byte{byte(0x10 + i%64)}, 512)
			for off := int64(0); off < 4*512; off += 512 {
				if replacement.WriteAt(fd, pattern, off) != 512 {
					errs++
				}
			}
			if i%3 == 0 {
				replacement.Close(fd)
			}
		}
		replErrs <- errs
	}()
	res.RevokeDrain = old.Revoke()
	snapshot := func() []byte {
		var all []byte
		for i := 0; i < oldFiles; i++ {
			b, _ := os.ReadFile(filepath.Join(root, "old", fmt.Sprintf("f%d", i)))
			all = append(all, b...)
			all = append(all, '|')
		}
		return all
	}
	before := snapshot()
	time.Sleep(200 * time.Millisecond) // the hammers keep calling; they park now
	after := snapshot()
	if !bytes.Equal(before, after) {
		res.RevokedFileChanges = 1
	}
	res.ReplacementErrors = <-replErrs
	stop.Store(true)
	old.ReleaseParked()
	wg.Wait()
	res.BlockedWriteResult = <-blocked
	s := old.Stats()
	res.WritesAfterRevoke, res.CallsAfterRevoke, res.Parked = s.WritesAfterRevoke, s.CallsAfterRevoke, s.Parked
	// Every replacement byte must be its own pattern: no 0xEE anywhere.
	for i := 0; i < res.ReplacementFiles; i++ {
		b, err := os.ReadFile(filepath.Join(root, "new", fmt.Sprintf("f%04d", i)))
		if err != nil {
			res.ReplacementErrors++
			continue
		}
		want := byte(0x10 + i%64)
		for _, c := range b {
			if c != want {
				res.ForeignBytes++
			}
		}
	}
	return res, nil
}
