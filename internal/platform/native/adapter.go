//go:build (cgo || llgo) && ((linux && amd64) || (darwin && arm64))

package native

/*
#cgo CFLAGS: -std=gnu11
#cgo linux LDFLAGS: -lm
#include "adapter.h"
*/
import "C"

import (
	"sync"
	"unsafe"
)

const Available = true

var (
	arm64CPUFeatures = sync.OnceValue(func() uint32 { return uint32(C.wasmvm_arm64_features()) })
	x86CPUFeatures   = sync.OnceValue(func() uint32 {
		var ecx1, ebx7, ecx7 C.uint32_t
		var xcr0 C.uint64_t
		C.wasmvm_cpu_probe(&ecx1, &ebx7, &ecx7, &xcr0)
		return x86FeatureMask(uint32(ecx1), uint32(ebx7), uint32(ecx7), uint64(xcr0))
	})
)

// ARM64CPUFeatures reports FEAT_LSE in bit zero; an unavailable probe returns zero.
func ARM64CPUFeatures() uint32 { return arm64CPUFeatures() }

// CPUFeatures reports SSSE3/SSE4.1/AVX2/AVX512F+VL/AVX512BITALG+VL in bits 0-4.
// AVX-512 requires XMM/YMM/opmask/ZMM OS state even for 128-bit instructions.
// Other targets return zero.
func CPUFeatures() uint32 { return x86CPUFeatures() }

func publish(code []byte) unsafe.Pointer {
	return C.wasmvm_publish(unsafe.Pointer(&code[0]), C.size_t(len(code)))
}
func publishBegin(total uint64) unsafe.Pointer {
	return C.wasmvm_publish_begin(C.size_t(total))
}
func publishWrite(p unsafe.Pointer, offset uint64, chunk []byte) {
	if len(chunk) != 0 {
		C.wasmvm_publish_write(p, C.size_t(offset), unsafe.Pointer(&chunk[0]), C.size_t(len(chunk)))
	}
}
func publishFinish(p unsafe.Pointer, total uint64) bool {
	return C.wasmvm_publish_finish(p, C.size_t(total)) != 0
}
func publishAbort(p unsafe.Pointer, total uint64) {
	C.wasmvm_publish_abort(p, C.size_t(total))
}
func unpublish(p unsafe.Pointer, n uint64) { C.wasmvm_unpublish(p, C.size_t(n)) }
func guardPagesSupported() bool            { return C.wasmvm_guard_pages_supported() != 0 }
func trapTableCreate(base unsafe.Pointer, size uint64, sites []TrapSite) unsafe.Pointer {
	if len(sites) == 0 {
		return nil
	}
	return unsafe.Pointer(C.wasmvm_trap_table_create(base, C.size_t(size), (*C.struct_wasmvm_trap_site)(unsafe.Pointer(&sites[0])), C.size_t(len(sites))))
}
func trapTableDestroy(table unsafe.Pointer) {
	if table != nil {
		C.wasmvm_trap_table_destroy((*C.struct_wasmvm_trap_table)(table))
	}
}
func allocate(n uint64) unsafe.Pointer { return C.wasmvm_allocate(C.size_t(n)) }
func deallocate(p unsafe.Pointer)      { C.wasmvm_deallocate(p) }
func reserve(n uint64) unsafe.Pointer  { return C.wasmvm_reserve(C.size_t(n)) }
func commit(p unsafe.Pointer, previous, size uint64) bool {
	return C.wasmvm_commit(p, C.size_t(previous), C.size_t(size)) != 0
}
func unreserve(p unsafe.Pointer, n uint64) { C.wasmvm_unreserve(p, C.size_t(n)) }

// Guest addresses below always refer to retained native allocations. Numeric
// C parameters avoid generated pointer-check closures; host-buffer transfers
// keep pointer parameters and their Go liveness/pinning checks.
func sharedTransfer(dst, src unsafe.Pointer, size uint64, mode uint32) {
	C.wasmvm_shared_transfer(dst, src, C.size_t(size), C.uint32_t(mode))
}
func layout(field uint32) uint64 { return uint64(C.wasmvm_layout(C.uint32_t(field))) }
func probeFP(entry, record unsafe.Pointer, expected Exit) bool {
	return C.wasmvm_probe_fp(entry, (*C.struct_wasmvm_record)(record), C.uint32_t(expected), 0) != 0
}
func probeIntegerFP(entry, record unsafe.Pointer, expected Exit) bool {
	return C.wasmvm_probe_fp(entry, (*C.struct_wasmvm_record)(record), C.uint32_t(expected), 1) != 0
}
func probeRegisters(entry, record unsafe.Pointer) bool {
	return C.wasmvm_probe_registers(entry, (*C.struct_wasmvm_record)(record)) != 0
}
