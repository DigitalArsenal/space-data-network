// hostio_native.h: the C host I/O module for partition-store instances
// (design §5.4, A21, A23, A29). It satisfies the seven env.flatsql_io_*
// imports as C WasmEdge host functions, so no Go code (and no WasmEdge-go
// host-function lock, and no cgo callback) runs per I/O call.
//
// Handles are virtual: (slot << 8 | gen), scoped to one instance, backed by an
// fd LRU with a per-instance fd budget, and revocable with drain (fencing).
// CONNECTORS ONLY: nothing here knows what a record, partition or segment is.
#ifndef SDN_HOSTIO_NATIVE_H
#define SDN_HOSTIO_NATIVE_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

// Open flags. 0x0001-0x0080 mirror flatsql cpp/include/flatsql/flatsql_io.h;
// 0x0100-0x0400 are the partition-store additions (design §5.4, A38). The
// flatsql header must define the same values.
#define SDN_IO_READ 0x0001
#define SDN_IO_WRITE 0x0002
#define SDN_IO_CREATE 0x0004
#define SDN_IO_EXCL 0x0008
#define SDN_IO_TRUNC 0x0010
#define SDN_IO_DELETE_ON_CLOSE 0x0020
#define SDN_IO_PROBE 0x0040
#define SDN_IO_UNLINK 0x0080
#define SDN_IO_CREATE_PARENTS 0x0100  // mkdir -p + parent dir fsyncs
#define SDN_IO_UNLINK_IF_UNUSED 0x0200 // BUSY while any instance holds the path
#define SDN_IO_OPEN_DEFERRED 0x0400   // browser hint; a synchronous open here
#define SDN_IO_KNOWN_FLAGS 0x07FF

// Status codes (all negative). -1..-6 mirror flatsql_io.h; -7 is A12's BUSY.
#define SDN_IO_OK 0
#define SDN_IO_ERR_GENERIC (-1)
#define SDN_IO_ERR_NOENT (-2)
#define SDN_IO_ERR_ACCESS (-3)
#define SDN_IO_ERR_IO (-4)
#define SDN_IO_ERR_NOSPACE (-5)
#define SDN_IO_ERR_BADHANDLE (-6)
#define SDN_IO_ERR_BUSY (-7)

// Instance classes. BULK threads get OS nice +10 on their first I/O call.
#define SDN_HIO_CLASS_WRITER 0
#define SDN_HIO_CLASS_READER 1
#define SDN_HIO_CLASS_BULK 2
#define SDN_HIO_CLASS_CONTROL 3

// Fault injection (tests): a delay before the syscall of one operation kind.
#define SDN_HIO_FAULT_WRITE 0
#define SDN_HIO_FAULT_SYNC 1
#define SDN_HIO_FAULT_SYNC_HARD 2 // not cut short by release: a stuck kernel call
#define SDN_HIO_FAULT_CLOSE 3     // between a close claiming its slot and releasing it

// Latency histogram shape shared with the probe (8 ns steps below 1 us, then
// 32 sub-buckets per power of two up to 2^39 ns).
#define SDN_HIO_HIST_BUCKETS 1088

typedef struct sdn_hio_store sdn_hio_store;
typedef struct sdn_hio_inst sdn_hio_inst;

typedef struct {
  uint64_t opens, reopens, closes, lru_evictions;
  uint64_t reads, writes, truncates, syncs, sizes;
  uint64_t bytes_read, bytes_written, errors;
  uint64_t calls_after_revoke;    // calls that arrived after revoke began
  uint64_t writes_after_revoke;   // successful writes that returned after revoke finished (must be 0)
  uint64_t parked;                // callers parked after revoke
  uint64_t open_fds, max_open_fds, dir_syncs, dirs_created, unlink_busy;
  uint64_t revoke_drain_ns;       // time revoke spent draining mutating calls
  // The instance's own table lock (never held across a syscall).
  uint64_t lock_acquisitions, lock_hold_total_ns, lock_hold_max_ns, lock_classes;
} sdn_hio_stats;

typedef struct {
  // The store-wide path registry lock, shared by every instance of a store
  // (open, close, unlink only; never on read/write/sync).
  uint64_t lock_acquisitions, lock_hold_total_ns, lock_hold_max_ns, lock_classes;
  uint64_t registered_paths;
} sdn_hio_store_stats;

// Store: one confined root directory shared by the instances that use it.
sdn_hio_store *sdn_hio_store_open(const char *root, char *err, int errlen);
void sdn_hio_store_release(sdn_hio_store *st);
void sdn_hio_store_get_stats(sdn_hio_store *st, sdn_hio_store_stats *out);

// Instance: one wasm instance's view of the store.
sdn_hio_inst *sdn_hio_inst_new(sdn_hio_store *st, int cls, uint32_t fd_budget, uint32_t max_handles);
// Frees an instance. Returns 0, or -1 (and frees nothing) while any call or
// fd is still outstanding; a revoked instance must be reaped first.
int sdn_hio_inst_free(sdn_hio_inst *in);
void sdn_hio_get_stats(sdn_hio_inst *in, sdn_hio_stats *out);

// Adds the seven flatsql_io_* functions to a WasmEdge module instance
// (the "env" module). `env` is a WasmEdge_ModuleInstanceContext*.
int sdn_hio_install(sdn_hio_inst *in, void *env);
// How many of the seven imports in env are this instance's C functions.
int sdn_hio_installed_count(sdn_hio_inst *in, void *env);

// Revocation (A23): set revoked, point every fd at a closed-pipe sentinel
// (dup2, so no fd number is ever reused), wait only for in-flight MUTATING
// calls, and release the instance's path registrations. Returns the drain
// time in ns. Later calls park (A21) until sdn_hio_release_parked.
uint64_t sdn_hio_revoke(sdn_hio_inst *in);
void sdn_hio_release_parked(sdn_hio_inst *in);
// Closes the sentinel duplicates once no call is in flight. Returns the fds
// still held (0 = fully reaped), or -1 if the instance was never revoked.
int sdn_hio_reap(sdn_hio_inst *in);

// The same operations the host functions perform, on host pointers.
int32_t sdn_hio_open(sdn_hio_inst *in, const char *path, int32_t len, int32_t flags);
int32_t sdn_hio_read(sdn_hio_inst *in, int32_t h, void *dst, int32_t len, double off);
int32_t sdn_hio_write(sdn_hio_inst *in, int32_t h, const void *src, int32_t len, double off);
int32_t sdn_hio_truncate(sdn_hio_inst *in, int32_t h, double size);
int32_t sdn_hio_sync(sdn_hio_inst *in, int32_t h);
double sdn_hio_size(sdn_hio_inst *in, int32_t h);
int32_t sdn_hio_close(sdn_hio_inst *in, int32_t h);

void sdn_hio_set_fault(sdn_hio_inst *in, int op, uint32_t delay_us);

// RLIMIT_NOFILE: raise the soft limit to min(hard, want). Reports both.
int sdn_hio_raise_nofile(uint64_t want, uint64_t *soft, uint64_t *hard);
// Sets the soft limit exactly (tests run this in a child process).
int sdn_hio_set_nofile(uint64_t soft);
int sdn_hio_count_open_fds(void);

// The raw-syscall baseline for the overhead measurement: `threads` pthreads
// each pread/pwrite `ops` random `size`-byte blocks of their own file in dir,
// timing every call exactly as the probe does. hist: threads*2*BUCKETS.
int sdn_hio_bench_raw(const char *dir, int threads, int ops, int size, int file_bytes, uint64_t *hist);

// Whether this build has a real implementation (0 on Windows).
int sdn_hio_supported(void);

// ---- Remote tier (stack #3224) ------------------------------------------------------
// A store with a tier attached keeps the files it routes (relative path
// prefix + suffix) in fixed-size chunks that are either RESIDENT (the bytes
// are in the local file) or EVICTED (a hole in the local file; the bytes are
// in the remote store). Every read, write and truncate that reaches an
// EVICTED chunk parks the calling thread until the host (Go) has fetched the
// chunk back, and refuses with SDN_IO_ERR_IO after a bounded wait: a hole is
// never returned as zeros. Files the tier does not route take no new path.
// CONNECTORS ONLY: the tier knows bytes and paths, never frames or records.
#define SDN_HIO_TC_RESIDENT 0
#define SDN_HIO_TC_EVICTED 1
#define SDN_HIO_TC_FETCHING 2
#define SDN_HIO_TC_EVICTING 3

typedef struct {
  uint64_t synced;    // bytes [0, synced) were synced at the latest good sync, cut by later truncates
  uint64_t gen;       // bumps on every truncate, truncating open and unlink
  uint64_t cut_floor; // the lowest truncate size since the last take (UINT64_MAX: none)
  uint64_t fail_seq;  // bumps on every failed fetch
  uint32_t unlinked;  // the path was unlinked (and not created again since)
  uint32_t cap;       // chunks tracked
} sdn_hio_tier_info;

typedef struct {
  uint64_t misses, refused, fetched, fetch_failed, evicted, punched, punch_failed, waits_ns, refused_cuts;
} sdn_hio_tier_stats;

// Attaches the tier before any instance does I/O. chunk is a multiple of
// 64 KiB; margin is how far below the synced end a chunk must end to be
// evictable; wait_ms bounds a parked caller; a chunk written in the last
// hold_s seconds is not evictable. A truncate that would discard bytes of a
// chunk that is not local is refused (SDN_IO_ERR_IO). Returns 0 or -1.
int sdn_hio_tier_attach(sdn_hio_store *st, uint64_t chunk, uint64_t margin, uint32_t wait_ms, uint32_t hold_s,
                        const char *suffix, const char *const *routes, int nroutes);
int sdn_hio_tier_attached(sdn_hio_store *st);
int sdn_hio_tier_routed(sdn_hio_store *st, const char *rel);
// The file id for rel (created when asked), or -1.
int32_t sdn_hio_tier_file(sdn_hio_store *st, const char *rel, int create);
uint32_t sdn_hio_tier_count(sdn_hio_store *st);
// Copies a file's state; take_cut resets cut_floor. Returns 0 or -1.
int sdn_hio_tier_info_get(sdn_hio_store *st, uint32_t id, sdn_hio_tier_info *out, char *rel, int relcap, int take_cut);
// Copies up to n chunk states, sticky bits, pin counts and access seconds. Returns the chunks tracked.
uint32_t sdn_hio_tier_chunks(sdn_hio_store *st, uint32_t id, uint8_t *state, uint8_t *sticky, uint32_t *atime, uint32_t n);
// Registers a routed file that exists on disk: its holes become EVICTED
// chunks and its size counts as synced (the engine's first open of a routed
// file does the same). Returns the file id or a negative status.
int32_t sdn_hio_tier_adopt(sdn_hio_store *st, const char *rel);
// Eviction: begin claims a RESIDENT, unpinned, non-sticky chunk that ends at
// least margin below the synced end while the file's gen is expect_gen
// and was not written in the last hold_s seconds (0 claimed, negative
// refused); end settles it (ok: EVICTED, else RESIDENT).
int sdn_hio_tier_evict_begin(sdn_hio_store *st, uint32_t id, uint32_t c, uint64_t expect_gen);
void sdn_hio_tier_evict_end(sdn_hio_store *st, uint32_t id, uint32_t c, int ok);
// Misses: the host waits for the next chunk to fetch (1 got, 0 timeout, -1 closed) and settles it.
int sdn_hio_tier_next_miss(sdn_hio_store *st, uint32_t timeout_ms, uint32_t *id, uint32_t *c);
void sdn_hio_tier_miss_done(sdn_hio_store *st, uint32_t id, uint32_t c, int ok);
// Marks chunk c of file id sticky (never evicted this run). Returns 0 or -1.
int sdn_hio_tier_set_sticky(sdn_hio_store *st, uint32_t id, uint32_t c);
// Makes chunk c of file id local (fetching it when evicted), waiting up to
// wait_ms. Returns 0 or a status.
int sdn_hio_tier_fault(sdn_hio_store *st, uint32_t id, uint32_t c, uint32_t wait_ms);
// Chunks read while booting become sticky (never evicted this run).
void sdn_hio_tier_set_booting(sdn_hio_store *st, int on);
void sdn_hio_tier_close(sdn_hio_store *st);
void sdn_hio_tier_get_stats(sdn_hio_store *st, sdn_hio_tier_stats *out);
// File access for the host, confined to the root like every other open:
// pread of [off, off+len); fill writes a fetched chunk and syncs it; punch
// deallocates a chunk (the file keeps its size); scan reports which chunks of
// the file are holes or part holes (1) and which hold data (0). Each returns
// bytes, 0, or a negative SDN_IO_ERR status.
int64_t sdn_hio_tier_pread(sdn_hio_store *st, const char *rel, void *dst, int64_t len, int64_t off);
int sdn_hio_tier_fill(sdn_hio_store *st, const char *rel, const void *src, int64_t len, int64_t off);
int sdn_hio_tier_punch(sdn_hio_store *st, const char *rel, int64_t off, int64_t len);
int64_t sdn_hio_tier_scan(sdn_hio_store *st, const char *rel, uint64_t chunk, uint8_t *holes, uint32_t n);

#ifdef __cplusplus
}
#endif

#endif
