//go:build !windows && wasmedge_unpatched

#include <stdint.h>

int sdn_wasmedge_has_aot_pc_check(void) { return 0; }

int sdn_wasmedge_is_aot_code_pc(uintptr_t pc) {
  (void)pc;
  return 0;
}

void sdn_wasmedge_emit_aot_fault(int sig, int sigcode, uintptr_t pc) {
  (void)sig;
  (void)sigcode;
  (void)pc;
}
