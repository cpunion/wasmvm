//go:build (cgo || llgo) && ((linux && amd64) || (darwin && arm64))

#define _GNU_SOURCE
#include "adapter.h"
#include <fenv.h>
#include <pthread.h>
#include <signal.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>
#ifdef __APPLE__
#include <sys/ucontext.h>
#else
#include <ucontext.h>
#endif
#if defined(__APPLE__) && defined(__aarch64__)
#include <sys/sysctl.h>
#endif
#ifdef __x86_64__
#include <cpuid.h>
#endif

uint32_t wasmvm_arm64_features(void) {
#if defined(__APPLE__) && defined(__aarch64__)
    int value = 0;
    size_t size = sizeof(value);
    if (sysctlbyname("hw.optional.arm.FEAT_LSE", &value, &size, 0, 0) == 0 && value)
        return 1;
#endif
    return 0;
}

void wasmvm_cpu_probe(uint32_t *ecx1, uint32_t *ebx7, uint32_t *ecx7, uint64_t *xcr0) {
    *ecx1 = *ebx7 = *ecx7 = 0;
    *xcr0 = 0;
#ifdef __x86_64__
    unsigned int eax, ebx, ecx, edx;
    if (!__get_cpuid(1, &eax, &ebx, &ecx, &edx)) return;
    *ecx1 = ecx;
    const unsigned int avx_state = (1u << 26) | (1u << 27) | (1u << 28);
    if ((ecx & avx_state) == avx_state) {
        unsigned int low, high;
        __asm__ volatile ("xgetbv" : "=a"(low), "=d"(high) : "c"(0));
        *xcr0 = ((uint64_t)high << 32) | low;
    }
    if (__get_cpuid_max(0, NULL) >= 7) {
        __cpuid_count(7, 0, eax, ebx, ecx, edx);
        *ebx7 = ebx;
        *ecx7 = ecx;
    }
#endif
}
#ifdef __APPLE__
#include <libkern/OSCacheControl.h>

/* One bounded MAP_JIT arena also supports hardened processes which permit only
 * a single JIT mapping. All metadata lives outside the executable mapping.
 * Reserve 1 GiB of virtual address space; pages become resident only as code
 * is published. Per-module code quotas remain separate. Large real Go guests
 * exceed the former 64 MiB process arena even with an explicit larger quota.
 * The embedding application supplies its own entitlements. */
#define JIT_BYTES (1024u * 1024u * 1024u)
struct block { size_t start, size; int used; struct block *next; };
static pthread_mutex_t jit_lock = PTHREAD_MUTEX_INITIALIZER;
static void *jit_base;
static struct block *jit_blocks;

static void *jit_reserve(size_t size) {
    if (size == 0 || size > JIT_BYTES) return NULL;
    size_t needed = (size + 63u) & ~(size_t)63u;
    pthread_mutex_lock(&jit_lock);
    if (!jit_base) {
        struct block *first = calloc(1, sizeof(*first));
        if (!first) { pthread_mutex_unlock(&jit_lock); return NULL; }
        void *base = mmap(NULL, JIT_BYTES, PROT_READ | PROT_WRITE | PROT_EXEC,
                         MAP_PRIVATE | MAP_ANON | MAP_JIT, -1, 0);
        if (base == MAP_FAILED) { free(first); pthread_mutex_unlock(&jit_lock); return NULL; }
        first->size = JIT_BYTES;
        jit_base = base;
        jit_blocks = first;
    }
    for (struct block *b = jit_blocks; b; b = b->next) {
        if (b->used || b->size < needed) continue;
        if (b->size > needed) {
            struct block *tail = calloc(1, sizeof(*tail));
            if (!tail) { pthread_mutex_unlock(&jit_lock); return NULL; }
            tail->start = b->start + needed;
            tail->size = b->size - needed;
            tail->next = b->next;
            b->next = tail;
            b->size = needed;
        }
        b->used = 1;
        void *dest = (char *)jit_base + b->start;
        pthread_mutex_unlock(&jit_lock);
        return dest;
    }
    pthread_mutex_unlock(&jit_lock);
    return NULL;
}

static void *jit_publish(const void *source, size_t size) {
    void *dest = jit_reserve(size);
    if (!dest) return NULL;
    /* One C call keeps this entire transaction on one OS thread. Published
     * ranges are never patched; this range has no retained entry/lease. */
    pthread_jit_write_protect_np(0);
    memcpy(dest, source, size);
    sys_icache_invalidate(dest, size);
    pthread_jit_write_protect_np(1);
    return dest;
}
#endif

void *wasmvm_publish(const void *source, size_t size) {
#ifdef __APPLE__
    return jit_publish(source, size);
#else
    void *p = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    if (p == MAP_FAILED) return NULL;
    memcpy(p, source, size);
    __builtin___clear_cache(p, (char *)p + size);
    if (mprotect(p, size, PROT_READ | PROT_EXEC) != 0) { munmap(p, size); return NULL; }
    return p;
#endif
}

void *wasmvm_publish_begin(size_t total) {
#ifdef __APPLE__
    return jit_reserve(total);
#else
    if (total == 0) return NULL;
    void *p = mmap(NULL, total, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    return p == MAP_FAILED ? NULL : p;
#endif
}

void wasmvm_publish_write(void *code, size_t offset, const void *source, size_t len) {
    if (!code || !source || len == 0) return;
#ifdef __APPLE__
    pthread_jit_write_protect_np(0);
    memcpy((char *)code + offset, source, len);
    pthread_jit_write_protect_np(1);
#else
    memcpy((char *)code + offset, source, len);
#endif
}

int wasmvm_publish_finish(void *code, size_t total) {
    if (!code || total == 0) return 0;
#ifdef __APPLE__
    sys_icache_invalidate(code, total);
    return 1;
#else
    __builtin___clear_cache(code, (char *)code + total);
    if (mprotect(code, total, PROT_READ | PROT_EXEC) != 0) {
        munmap(code, total);
        return 0;
    }
    return 1;
#endif
}

void wasmvm_publish_abort(void *code, size_t total) {
    if (code) wasmvm_unpublish(code, total);
}

void wasmvm_unpublish(void *code, size_t size) {
#ifdef __APPLE__
    (void)size;
    pthread_mutex_lock(&jit_lock);
    size_t freed_off = (size_t)((char *)code - (char *)jit_base);
    for (struct block *b = jit_blocks; b; b = b->next) {
        if ((char *)jit_base + b->start == code) { b->used = 0; break; }
    }
    struct block *coalesced = NULL;
    for (struct block *b = jit_blocks; b;) {
        struct block *next = b->next;
        if (next && !b->used && !next->used) {
            b->size += next->size;
            b->next = next->next;
            free(next);
            continue;
        }
        if (!b->used && b->start <= freed_off && freed_off < b->start + b->size) {
            coalesced = b;
        }
        b = next;
    }
    /* Return strictly interior freed pages in the reusable MAP_JIT arena to the OS. */
    if (coalesced) {
        long page = sysconf(_SC_PAGESIZE);
        if (page > 0) {
            size_t ps = (size_t)page;
            size_t page_start = (coalesced->start + ps - 1u) & ~(ps - 1u);
            size_t page_end = (coalesced->start + coalesced->size) & ~(ps - 1u);
            if (page_end > page_start) {
                (void)madvise((char *)jit_base + page_start, page_end - page_start, MADV_FREE);
            }
        }
    }
    pthread_mutex_unlock(&jit_lock);
#else
    munmap(code, size);
#endif
}

void *wasmvm_allocate(size_t size) { return calloc(1, size); }
void wasmvm_deallocate(void *p) { free(p); }

/* Reserve address space without touching uncommitted pages. Growth only changes
   permissions on newly exposed anonymous zero pages; existing addresses stay. */
static size_t wasmvm_page_round(size_t size, size_t page) {
    if (!page || size > SIZE_MAX - (page - 1)) return 0;
    return (size + page - 1) / page * page;
}
void *wasmvm_reserve(size_t maximum) {
    long page = sysconf(_SC_PAGESIZE);
    size_t rounded = page > 0 ? wasmvm_page_round(maximum ? maximum : 1, (size_t)page) : 0;
    if (!rounded) return NULL;
    int flags = MAP_PRIVATE | MAP_ANONYMOUS;
#ifdef MAP_NORESERVE
    flags |= MAP_NORESERVE;
#endif
    void *p = mmap(NULL, rounded, PROT_NONE, flags, -1, 0);
    return p == MAP_FAILED ? NULL : p;
}
int wasmvm_guard_pages_supported(void) {
    long page = sysconf(_SC_PAGESIZE);
    return page > 0 && page <= 65536 && (65536 % page) == 0;
}
int wasmvm_commit(void *p, size_t previous, size_t size) {
    long page = sysconf(_SC_PAGESIZE);
    if (page <= 0 || size < previous) return 0;
    size_t from = wasmvm_page_round(previous, (size_t)page);
    size_t to = wasmvm_page_round(size, (size_t)page);
    if (size && !to) return 0;
    return to == from || mprotect((char *)p + from, to - from, PROT_READ | PROT_WRITE) == 0;
}
void wasmvm_unreserve(void *p, size_t maximum) {
    long page = sysconf(_SC_PAGESIZE);
    size_t rounded = page > 0 ? wasmvm_page_round(maximum ? maximum : 1, (size_t)page) : 0;
    if (rounded) munmap(p, rounded);
}
void wasmvm_cancel(uintptr_t ctx) { __atomic_store_n(&((struct wasmvm_record *)ctx)->control, 1, __ATOMIC_RELEASE); }

#ifdef __aarch64__
struct wasmvm_fp_environment { uint64_t control, status; };
static inline struct wasmvm_fp_environment wasmvm_fp_read(void) {
    struct wasmvm_fp_environment env;
    __asm__ volatile ("mrs %0, fpcr\n\tmrs %1, fpsr"
                      : "=r"(env.control), "=r"(env.status) : : "memory");
    return env;
}
static inline void wasmvm_fpsr_write(uint64_t status) {
    __asm__ volatile ("msr fpsr, %0" : : "r"(status) : "memory");
}
static inline void wasmvm_fp_write(struct wasmvm_fp_environment env) {
    __asm__ volatile ("msr fpcr, %0\n\tmsr fpsr, %1\n\tisb"
                      : : "r"(env.control), "r"(env.status) : "memory");
}
#else
/* FNSTENV/FNINIT are non-waiting: an unmasked pending host exception must
   survive entry rather than be raised by the environment transition. Keep
   the full x87 environment, even though generated floating code uses SSE. */
struct wasmvm_fp_environment {
    unsigned char x87[28];
    uint32_t mxcsr;
};
static inline struct wasmvm_fp_environment wasmvm_fp_begin(void) {
    struct wasmvm_fp_environment saved;
    const uint32_t default_mxcsr = 0x1f80;
    __asm__ volatile ("fnstenv %0\n\tstmxcsr %1\n\tfninit\n\tldmxcsr %2"
                      : "=m"(saved.x87), "=m"(saved.mxcsr)
                      : "m"(default_mxcsr) : "memory");
    return saved;
}
static inline void wasmvm_fp_write(struct wasmvm_fp_environment env) {
    __asm__ volatile ("fldenv %0\n\tldmxcsr %1"
                      : : "m"(env.x87), "m"(env.mxcsr) : "memory");
}
#endif

static uint32_t wasmvm_enter_impl(const void *entry, struct wasmvm_record *ctx, uint32_t integer_only) {
    if (ctx->version != 2 || ctx->used > ctx->capacity || ctx->depth > ctx->max_depth) return 0;
    if (__atomic_load_n(&ctx->control, __ATOMIC_ACQUIRE)) return 6; /* Poll */
    /* jit_publish always restores pthread_jit_write_protect_np(1) before
     * returning, so every thread enters native code already in execute mode. */
    if (integer_only) {
        return ((uint32_t (*)(struct wasmvm_record *))entry)(ctx);
    }
#ifdef __aarch64__
    /* FPCR=0 gives nearest-even, gradual underflow and masked exceptions.
       Preserve FPSR too: guest exceptions and SIMD saturation cannot leak.
       Skip serializing msr fpcr + isb flushes when FPCR is already 0 and
       unchanged; FPSR writes are self-synchronizing in program order. */
    struct wasmvm_fp_environment saved = wasmvm_fp_read();
    if (__builtin_expect(saved.control != 0, 0)) {
        wasmvm_fp_write((struct wasmvm_fp_environment){0, 0});
    } else if (__builtin_expect(saved.status != 0, 0)) {
        wasmvm_fpsr_write(0);
    }
    uint32_t result = ((uint32_t (*)(struct wasmvm_record *))entry)(ctx);
    struct wasmvm_fp_environment after = wasmvm_fp_read();
    if (__builtin_expect(after.control != saved.control, 0)) {
        wasmvm_fp_write(saved);
    } else if (__builtin_expect(after.status != saved.status, 0)) {
        wasmvm_fpsr_write(saved.status);
    }
    return result;
#else
    struct wasmvm_fp_environment saved = wasmvm_fp_begin();
    uint32_t result = ((uint32_t (*)(struct wasmvm_record *))entry)(ctx);
    wasmvm_fp_write(saved);
    return result;
#endif
}
uint32_t wasmvm_enter(uintptr_t entry, uintptr_t ctx) {
    return wasmvm_enter_impl((const void *)entry, (struct wasmvm_record *)ctx, 0);
}
uint32_t wasmvm_enter_integer(uintptr_t entry, uintptr_t ctx) {
    return wasmvm_enter_impl((const void *)entry, (struct wasmvm_record *)ctx, 1);
}

struct wasmvm_trap_table {
    uintptr_t base;
    uintptr_t end;
    size_t count;
    struct wasmvm_trap_site sites[];
};

struct wasmvm_active_trap {
    const struct wasmvm_trap_table *table;
    struct wasmvm_record *ctx;
};

static pthread_once_t wasmvm_trap_once = PTHREAD_ONCE_INIT;
#ifdef __linux__
static __thread struct wasmvm_active_trap *wasmvm_tls_trap = NULL;
#else
static pthread_key_t wasmvm_trap_key;
#endif
static int wasmvm_trap_ready = 0;
static struct sigaction wasmvm_prev_segv;
static struct sigaction wasmvm_prev_bus;

static void wasmvm_trap_signal_handler(int sig, siginfo_t *si, void *uap) {
    if (__atomic_load_n(&wasmvm_trap_ready, __ATOMIC_ACQUIRE) && si != NULL && uap != NULL) {
#ifdef __linux__
        struct wasmvm_active_trap *active = wasmvm_tls_trap;
#else
        struct wasmvm_active_trap *active =
            (struct wasmvm_active_trap *)pthread_getspecific(wasmvm_trap_key);
#endif
        if (active != NULL && active->table != NULL && active->ctx != NULL) {
            const struct wasmvm_trap_table *table = active->table;
            ucontext_t *uc = (ucontext_t *)uap;
#if defined(__APPLE__) && defined(__aarch64__)
            uintptr_t pc = (uintptr_t)uc->uc_mcontext->__ss.__pc;
#elif defined(__linux__) && defined(__x86_64__)
            uintptr_t pc = (uintptr_t)uc->uc_mcontext.gregs[REG_RIP];
#else
            uintptr_t pc = 0;
#endif
            if (pc >= table->base && pc < table->end) {
                uintptr_t mem_base = (uintptr_t)active->ctx->memory_base;
                uintptr_t fault_addr = (uintptr_t)si->si_addr;
                if (mem_base != 0 && fault_addr >= mem_base &&
                    (fault_addr - mem_base) < ((uintptr_t)6 << 30)) {
                    uint32_t offset = (uint32_t)(pc - table->base);
                    size_t lo = 0, hi = table->count;
                    while (lo < hi) {
                        size_t mid = lo + (hi - lo) / 2;
                        uint32_t mid_pc = table->sites[mid].pc_offset;
                        if (mid_pc < offset) {
                            lo = mid + 1;
                        } else if (mid_pc > offset) {
                            hi = mid;
                        } else {
                            active->ctx->source = table->sites[mid].source;
#if defined(__APPLE__) && defined(__aarch64__)
                            uc->uc_mcontext->__ss.__pc =
                                (__uint64_t)(table->base + table->sites[mid].handler_offset);
#elif defined(__linux__) && defined(__x86_64__)
                            uc->uc_mcontext.gregs[REG_RIP] =
                                (greg_t)(table->base + table->sites[mid].handler_offset);
#endif
                            return;
                        }
                    }
                }
            }
        }
    }
    const struct sigaction *prev = (sig == SIGBUS) ? &wasmvm_prev_bus : &wasmvm_prev_segv;
    if ((prev->sa_flags & SA_SIGINFO) && prev->sa_sigaction != NULL) {
        prev->sa_sigaction(sig, si, uap);
        return;
    }
    if (prev->sa_handler != SIG_DFL && prev->sa_handler != SIG_IGN) {
        prev->sa_handler(sig);
        return;
    }
    struct sigaction dfl;
    memset(&dfl, 0, sizeof(dfl));
    dfl.sa_handler = SIG_DFL;
    sigaction(sig, &dfl, NULL);
}

static void wasmvm_install_trap_handlers(void) {
    if (!wasmvm_guard_pages_supported()) {
        return;
    }
#ifndef __linux__
    if (pthread_key_create(&wasmvm_trap_key, NULL) != 0) {
        return;
    }
#endif
    if (sigaction(SIGSEGV, NULL, &wasmvm_prev_segv) != 0 ||
        sigaction(SIGBUS, NULL, &wasmvm_prev_bus) != 0) {
#ifndef __linux__
        pthread_key_delete(wasmvm_trap_key);
#endif
        return;
    }
    __atomic_thread_fence(__ATOMIC_RELEASE);
    struct sigaction sa;
    memset(&sa, 0, sizeof(sa));
    sa.sa_sigaction = wasmvm_trap_signal_handler;
    sa.sa_flags = SA_SIGINFO | SA_ONSTACK;
    sigemptyset(&sa.sa_mask);
    if (sigaction(SIGSEGV, &sa, NULL) != 0) {
#ifndef __linux__
        pthread_key_delete(wasmvm_trap_key);
#endif
        return;
    }
    if (sigaction(SIGBUS, &sa, NULL) != 0) {
        sigaction(SIGSEGV, &wasmvm_prev_segv, NULL);
#ifndef __linux__
        pthread_key_delete(wasmvm_trap_key);
#endif
        return;
    }
    __atomic_store_n(&wasmvm_trap_ready, 1, __ATOMIC_RELEASE);
}

struct wasmvm_trap_table *wasmvm_trap_table_create(const void *code_base, size_t code_size,
                                                   const struct wasmvm_trap_site *sites, size_t count) {
    if (code_base == NULL || code_size == 0 || sites == NULL || count == 0) {
        return NULL;
    }
    if (count > (SIZE_MAX - sizeof(struct wasmvm_trap_table)) / sizeof(struct wasmvm_trap_site)) {
        return NULL;
    }
    pthread_once(&wasmvm_trap_once, wasmvm_install_trap_handlers);
    if (!__atomic_load_n(&wasmvm_trap_ready, __ATOMIC_ACQUIRE)) {
        return NULL;
    }
    struct wasmvm_trap_table *table =
        (struct wasmvm_trap_table *)malloc(sizeof(*table) + count * sizeof(struct wasmvm_trap_site));
    if (table == NULL) {
        return NULL;
    }
    table->base = (uintptr_t)code_base;
    table->end = table->base + code_size;
    table->count = count;
    memcpy(table->sites, sites, count * sizeof(struct wasmvm_trap_site));
    return table;
}

void wasmvm_trap_table_destroy(struct wasmvm_trap_table *table) {
    free(table);
}

uint32_t wasmvm_enter_trapped(uintptr_t entry, uintptr_t ctx,
                              uintptr_t traps, uint32_t integer_only) {
    const void *entry_ptr = (const void *)entry;
    struct wasmvm_record *rec = (struct wasmvm_record *)ctx;
    const struct wasmvm_trap_table *table = (const struct wasmvm_trap_table *)traps;
    if (table == NULL) {
        return wasmvm_enter_impl(entry_ptr, rec, integer_only);
    }
    struct wasmvm_active_trap active = { table, rec };
#ifdef __linux__
    struct wasmvm_active_trap *prev = wasmvm_tls_trap;
    wasmvm_tls_trap = &active;
    __asm__ volatile("" ::: "memory");
    uint32_t result = wasmvm_enter_impl(entry_ptr, rec, integer_only);
    __asm__ volatile("" ::: "memory");
    wasmvm_tls_trap = prev;
    return result;
#else
    void *prev = pthread_getspecific(wasmvm_trap_key);
    pthread_setspecific(wasmvm_trap_key, &active);
    __asm__ volatile("" ::: "memory");
    uint32_t result = wasmvm_enter_impl(entry_ptr, rec, integer_only);
    __asm__ volatile("" ::: "memory");
    pthread_setspecific(wasmvm_trap_key, prev);
    return result;
#endif
}

uint64_t wasmvm_layout(uint32_t field) {
    const uint64_t offsets[] = {
        sizeof(struct wasmvm_record),
        offsetof(struct wasmvm_record, arena), offsetof(struct wasmvm_record, capacity),
        offsetof(struct wasmvm_record, max_depth), offsetof(struct wasmvm_record, used),
        offsetof(struct wasmvm_record, depth), offsetof(struct wasmvm_record, function),
        offsetof(struct wasmvm_record, continuation), offsetof(struct wasmvm_record, source),
        offsetof(struct wasmvm_record, root_map), offsetof(struct wasmvm_record, fuel),
        offsetof(struct wasmvm_record, budget), offsetof(struct wasmvm_record, result_lo),
        offsetof(struct wasmvm_record, result_hi), offsetof(struct wasmvm_record, payload),
        offsetof(struct wasmvm_record, control),
        offsetof(struct wasmvm_record, memory_base), offsetof(struct wasmvm_record, memory_size)
    };
    return field < sizeof(offsets)/sizeof(offsets[0]) ? offsets[field] : UINT64_MAX;
}

uint32_t wasmvm_probe_fp(const void *entry, struct wasmvm_record *ctx, uint32_t expected_status, uint32_t integer_only) {
    fenv_t original;
    if (feholdexcept(&original) != 0) return 0;
    if (fesetround(FE_DOWNWARD) != 0 || feraiseexcept(FE_INVALID | FE_INEXACT) != 0) {
        fesetenv(&original);
        return 0;
    }
#ifdef __aarch64__
    struct wasmvm_fp_environment expected = wasmvm_fp_read();
    /* Include flush-to-zero, default NaNs and cumulative SIMD saturation. */
    expected.control |= (1u << 24) | (1u << 25);
    expected.status |= 1u << 27;
    wasmvm_fp_write(expected);
#else
    uint32_t expected_mxcsr, supported;
    struct { unsigned char bytes[512]; } __attribute__((aligned(16))) fx;
    __asm__ volatile ("fxsave %0" : "=m"(fx));
    memcpy(&supported, fx.bytes + 28, sizeof(supported));
    if (!supported) supported = 0xffbf;
    __asm__ volatile ("stmxcsr %0" : "=m"(expected_mxcsr));
    expected_mxcsr |= supported & 0x8040; /* FZ and optional DAZ. */
    __asm__ volatile ("ldmxcsr %0" : : "m"(expected_mxcsr) : "memory");
    unsigned char expected_x87[28];
    __asm__ volatile ("fnstenv %0\n\tfldenv %0" : "=m"(expected_x87) : : "memory");
#endif
    uint32_t status = wasmvm_enter_impl(entry, ctx, integer_only);
    int restored = fegetround() == FE_DOWNWARD &&
                   fetestexcept(FE_ALL_EXCEPT) == (FE_INVALID | FE_INEXACT);
#ifdef __aarch64__
    struct wasmvm_fp_environment actual = wasmvm_fp_read();
    restored = restored && actual.control == expected.control && actual.status == expected.status;
#else
    uint32_t actual_mxcsr;
    __asm__ volatile ("stmxcsr %0" : "=m"(actual_mxcsr));
    unsigned char actual_x87[28];
    __asm__ volatile ("fnstenv %0\n\tfldenv %0" : "=m"(actual_x87) : : "memory");
    restored = restored && actual_mxcsr == expected_mxcsr &&
               memcmp(actual_x87, expected_x87, sizeof(actual_x87)) == 0;
#endif
    fesetenv(&original);
    return status == expected_status && restored;
}

uint32_t wasmvm_probe_registers(const void *entry, struct wasmvm_record *ctx) {
#ifdef __aarch64__
    register uint64_t a __asm__("x19") = 19, b __asm__("x20") = 20;
    register uint64_t c __asm__("x21") = 21, d __asm__("x22") = 22;
    register uint64_t e __asm__("x23") = 23, f __asm__("x24") = 24;
    register uint64_t g __asm__("x25") = 25, h __asm__("x26") = 26;
    register uint64_t i __asm__("x27") = 27, j __asm__("x28") = 28;
    register double v0 __asm__("d8") = 8, v1 __asm__("d9") = 9;
    register double v2 __asm__("d10") = 10, v3 __asm__("d11") = 11;
    register double v4 __asm__("d12") = 12, v5 __asm__("d13") = 13;
    register double v6 __asm__("d14") = 14, v7 __asm__("d15") = 15;
    __asm__ volatile("" : "+r"(a),"+r"(b),"+r"(c),"+r"(d),"+r"(e),"+r"(f),"+r"(g),"+r"(h),"+r"(i),"+r"(j));
    __asm__ volatile("" : "+w"(v0),"+w"(v1),"+w"(v2),"+w"(v3),"+w"(v4),"+w"(v5),"+w"(v6),"+w"(v7));
    uint32_t status = wasmvm_enter_impl(entry, ctx, 0);
    __asm__ volatile("" : "+r"(a),"+r"(b),"+r"(c),"+r"(d),"+r"(e),"+r"(f),"+r"(g),"+r"(h),"+r"(i),"+r"(j));
    __asm__ volatile("" : "+w"(v0),"+w"(v1),"+w"(v2),"+w"(v3),"+w"(v4),"+w"(v5),"+w"(v6),"+w"(v7));
    return status == 1 && a==19 && b==20 && c==21 && d==22 && e==23 && f==24 && g==25 && h==26 && i==27 && j==28
        && v0==8 && v1==9 && v2==10 && v3==11 && v4==12 && v5==13 && v6==14 && v7==15;
#else
    register uint64_t a __asm__("rbx") = 11, b __asm__("r12") = 12;
    register uint64_t c __asm__("r13") = 13, d __asm__("r14") = 14, e __asm__("r15") = 15;
    __asm__ volatile("" : "+r"(a),"+r"(b),"+r"(c),"+r"(d),"+r"(e));
    uint32_t status = wasmvm_enter_impl(entry, ctx, 0);
    __asm__ volatile("" : "+r"(a),"+r"(b),"+r"(c),"+r"(d),"+r"(e));
    return status == 1 && a==11 && b==12 && c==13 && d==14 && e==15;
#endif
}
