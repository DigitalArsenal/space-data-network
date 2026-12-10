#ifndef SDN_META_LOCK_H
#define SDN_META_LOCK_H

/* Process-wide gate for directory-mutating syscalls.
 *
 * The 2026-12-10 Mac Studio watchdog panic (Darwin 25.3.1, OpenZFS 2.4.1)
 * deadlocked two threads of one spacedatanetwork process on krwlocks: one
 * held the lock for reading and waited for the writer's lock, the other held
 * the writer lock and waited for the reader's lock. Both entered the kernel
 * from the Go syscall trampoline (spacedatanetwork+589912) via the same
 * libsystem stub. The kernel frames fall into an unsymbolicated kext (the
 * OpenZFS kext is not in the kernel shared cache) and come back out in
 * lck_rw. fseventsd's disk logger blocked on that same read lock, configd's
 * IPMonitorQueue blocked on com.apple.FSEvents, and the watchdog reset the
 * machine. OpenZFS 2.4.1's rw_tryupgrade drops a ZAP reader lock while
 * another thread holds a leaf lock (fixed in zfs-macOS-2.4.1p3). One metadata
 * syscall in the kernel at a time cannot form that two-thread cycle.
 */

/* Return 0 to proceed, -1 with errno EAGAIN when the gate is still held
 * after the acquire budget. A disabled gate returns 0 without waiting. */
int sdn_meta_enter(void);
void sdn_meta_leave(void);

/* disabled nonzero turns the gate into a no-op. budget_ms is how long a
 * holder may stay inside the syscall before the watchdog fires. acquire_ms
 * is how long a waiter blocks in userspace before it fails the call. */
void sdn_meta_configure(int disabled, int budget_ms, int acquire_ms);

/* Start the watchdog thread once. overdue, when non-NULL, replaces SIGKILL
 * and must return nonzero if it handled the overrun. */
void sdn_meta_start_watchdog(int (*overdue)(void));

/* sdn_meta_start_test_watchdog starts the watchdog with a hook that reports
 * the overrun and does not signal the process. */
void sdn_meta_start_test_watchdog(void);

/* Test observations. */
int sdn_meta_held(void);
int sdn_meta_overdue_flag(void);

#endif
