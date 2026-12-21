//go:build !windows && !wasmedge_unpatched

#include <stdint.h>

extern uint32_t WasmEdge_SDNIsAOTCodePC(uintptr_t pc);
extern void WasmEdge_SDNEmitAOTFault(int32_t sig, int32_t sigcode, uintptr_t pc);

int sdn_wasmedge_has_aot_pc_check(void) { return 1; }

int sdn_wasmedge_is_aot_code_pc(uintptr_t pc) {
  return WasmEdge_SDNIsAOTCodePC(pc) != 0 ? 1 : 0;
}

void sdn_wasmedge_emit_aot_fault(int sig, int sigcode, uintptr_t pc) {
  WasmEdge_SDNEmitAOTFault((int32_t)sig, (int32_t)sigcode, pc);
}
