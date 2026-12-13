#ifndef WASMVM_NATIVE_ADAPTER_H
#define WASMVM_NATIVE_ADAPTER_H
#include <stdint.h>
#include <stddef.h>

struct wasmvm_record {
    uint64_t version, arena, capacity, max_depth;
    uint64_t used, depth, function, continuation;
    uint64_t source, root_map, fuel, budget;
    uint64_t result_lo, result_hi, payload[4];
    /* Adapter accesses use __atomic_*; generated code uses aligned atomic loads. */
    uint64_t control;
    uint64_t memory_base, memory_size;
};
_Static_assert(sizeof(void *) == 8, "native ABI requires 64-bit pointers");
_Static_assert(sizeof(struct wasmvm_record) == 168, "record size");
_Static_assert(_Alignof(struct wasmvm_record) == 8, "record alignment");
_Static_assert(offsetof(struct wasmvm_record, control) == 144, "control offset");
_Static_assert(__atomic_always_lock_free(8, 0), "control must be lock-free");

void *wasmvm_publish(const void *source, size_t size);
void *wasmvm_publish_begin(size_t total);
void wasmvm_publish_write(void *code, size_t offset, const void *source, size_t len);
int wasmvm_publish_finish(void *code, size_t total);
void wasmvm_publish_abort(void *code, size_t total);
void wasmvm_unpublish(void *code, size_t size);
struct wasmvm_trap_site {
    uint32_t pc_offset;
    uint32_t handler_offset;
    uint64_t source;
};
_Static_assert(sizeof(struct wasmvm_trap_site) == 16, "trap site size");
_Static_assert(offsetof(struct wasmvm_trap_site, handler_offset) == 4, "handler_offset");
_Static_assert(offsetof(struct wasmvm_trap_site, source) == 8, "source");
struct wasmvm_trap_table;
int wasmvm_guard_pages_supported(void);
struct wasmvm_trap_table *wasmvm_trap_table_create(const void *code_base, size_t code_size,
                                                   const struct wasmvm_trap_site *sites, size_t count);
void wasmvm_trap_table_destroy(struct wasmvm_trap_table *table);
void *wasmvm_allocate(size_t size);
void wasmvm_deallocate(void *p);
void *wasmvm_reserve(size_t maximum);
int wasmvm_commit(void *p, size_t previous, size_t size);
void wasmvm_unreserve(void *p, size_t maximum);
struct wasmvm_atomic_result { uint64_t value, retry; };
struct wasmvm_atomic_result wasmvm_atomic_access(uintptr_t address, uint32_t width, uint32_t operation,
                              uint64_t a, uint64_t b);
uint64_t wasmvm_shared_load(uintptr_t address, uint32_t width);
void wasmvm_shared_store(uintptr_t address, uint32_t width, uint64_t value);
void wasmvm_shared_transfer(void *destination, const void *source, size_t size, uint32_t mode);
void wasmvm_shared_fill(uintptr_t destination, size_t size, uint8_t byte);
void wasmvm_shared_fence(void);
void wasmvm_cancel(uintptr_t ctx);
uint32_t wasmvm_enter(uintptr_t entry, uintptr_t ctx);
uint32_t wasmvm_enter_integer(uintptr_t entry, uintptr_t ctx);
uint32_t wasmvm_enter_trapped(uintptr_t entry, uintptr_t ctx,
                              uintptr_t traps, uint32_t integer_only);
uint64_t wasmvm_layout(uint32_t field);
/* Raw CPU/OS capabilities; all zero on other targets. */
void wasmvm_cpu_probe(uint32_t *ecx1, uint32_t *ebx7, uint32_t *ecx7, uint64_t *xcr0);
uint32_t wasmvm_arm64_features(void);
/* ABI diagnostic: invoke an entry under a non-default host FP environment. */
uint32_t wasmvm_probe_fp(const void *entry, struct wasmvm_record *ctx, uint32_t expected_status, uint32_t integer_only);
uint32_t wasmvm_probe_registers(const void *entry, struct wasmvm_record *ctx);
#endif
