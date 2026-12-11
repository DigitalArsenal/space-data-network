//go:build cgo

// Package fsmeta stops the daemon from wedging macOS on an OpenZFS krwlock.
//
// On 2026-12-10 the owner's Mac Studio (Darwin 25.3.1, arm64, OpenZFS 2.4.1)
// watchdog-panicked after configd's IPMonitorQueue spent 60 seconds blocked
// in FSEvents. The spin report names the cycle:
//
//	spacedatanetwork [5650] thread 0x6ad6e11 -> thread 0x6ab5a42 -> thread 0x6ad6e11
//
// Both threads had been off CPU for about 15 hours. Each entered the kernel
// from spacedatanetwork+589912, which is the one Go syscall trampoline (the
// Go stacks are truncated, and the two threads then called different
// libsystem stubs, so that offset is not one source line). The kernel path
// crosses a run of unsymbolicated frames — the OpenZFS kext is not in the
// kernel shared cache — and waits in lck_rw. Thread 0x6ab5a42 held a krwlock
// for reading and waited for a write lock owned by 0x6ad6e11. Thread
// 0x6ad6e11 held that write lock and waited for the read lock. Two more
// daemon threads and fseventsd's disk logger piled up on the read lock, so
// configd could not check in and the watchdog fired.
//
// That reader/writer inversion is OpenZFS 2.4.1's rw_tryupgrade bug against
// ZAP leaf locks (openzfsonosx #105/#106), fixed in zfs-macOS-2.4.1p3 along
// with vnode ops that hold the teardown lock across ERESTART. The kext on
// the machine is 2.4.1, not 2.4.1p3. Userspace cannot unlock a krwlock another
// thread already holds inside the kext. It can refuse to put two threads in
// those vnode operations at once, and it can kill itself if one of them
// stays in the kernel long enough to stall fseventsd.
//
// On darwin the gate interposes rename, unlink, mkdir, rmdir, link, symlink
// and creating/truncating open. Reads and writes of an open file do not take
// the gate. SDN_FS_METADATA_GATE=0 turns it off. SDN_FS_METADATA_BUDGET is the
// in-kernel budget in seconds (default 30). SDN_FS_METADATA_ACQUIRE is how
// long a second caller waits before the call fails with EAGAIN (default 5).
package fsmeta

/*
#cgo CFLAGS: -I${SRCDIR}
#cgo LDFLAGS: -pthread

#include "meta_lock.h"
*/
import "C"

func init() {
	// Darwin installs the interpose from a C constructor in interpose_darwin.c.
	// Other systems have nothing to interpose; the lock still exists so tests
	// can prove the two-thread exclusion.
}

func metaEnter() int { return int(C.sdn_meta_enter()) }
func metaLeave()     { C.sdn_meta_leave() }
func metaConfigure(disabled, budgetMS, acquireMS int) {
	C.sdn_meta_configure(C.int(disabled), C.int(budgetMS), C.int(acquireMS))
}
func metaHeld() int          { return int(C.sdn_meta_held()) }
func metaOverdue() int       { return int(C.sdn_meta_overdue_flag()) }
func metaStartTestWatchdog() { C.sdn_meta_start_test_watchdog() }
