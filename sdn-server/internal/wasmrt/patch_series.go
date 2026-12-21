//go:build !wasmedge_unpatched

package wasmrt

// The runtime patch series this package requires. Patch 11-series-marker
// (scripts/build-static-wasmedge.sh) exports WasmEdge_SDNPatchSeries11 from
// libwasmedge, and this package calls it, so a binary linked against a
// runtime without patches 01 to 11 fails at link time with
//
//	undefined reference to `WasmEdge_SDNPatchSeries11'
//
// (`_WasmEdge_SDNPatchSeries11` on darwin) instead of starting with a runtime
// the self-test passes: it has no check for 08 or 09.
// Rebuild the prefix with scripts/build-static-wasmedge.sh. A build that must
// link an upstream runtime (CodeQL's Go build) says so with the
// wasmedge_unpatched build tag.

/*
#include <stdint.h>
uint32_t WasmEdge_SDNPatchSeries11(void);
uint32_t WasmEdge_SDNIsAOTCodePC(uintptr_t pc);
static uint32_t sdn_patch_series(void) { return WasmEdge_SDNPatchSeries11(); }
static uint32_t sdn_is_aot_code_pc(uintptr_t pc) { return WasmEdge_SDNIsAOTCodePC(pc); }
*/
import "C"

// PatchSeries is the SDN runtime patch series the linked libwasmedge carries.
func PatchSeries() int { return int(C.sdn_patch_series()) }

// IsAOTCodePC reports whether pc lies inside a currently loaded WasmEdge AOT
// executable text section (patch 10-fault-aot-pc-and-no-unwind).
func IsAOTCodePC(pc uintptr) bool { return C.sdn_is_aot_code_pc(C.uintptr_t(pc)) != 0 }
