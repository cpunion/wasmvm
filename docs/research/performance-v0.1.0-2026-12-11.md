# Complete Competitor Comparison — `v0.1.0` Candidate (`origin/main d68bbd64` vs `2ede2570`)

Measurement date: **2026-12-11**. This report publishes the fresh, complete competitor comparison required under the 2026-11-17 policy for merging `perf/wasmgc-prep-and-codegen` (`2ede2570`) into `main` (`d68bbd64`, PR #215) ahead of tagging experimental **`v0.1.0`**.

---

## 1. Pinned Versions, Hardware, and Controls

| Dimension | Pinned Value |
| --- | --- |
| Own PR base (`origin/main`) | `d68bbd64` (Merge PR #215) |
| Own PR head (`perf/wasmgc-prep-and-codegen`) | `2ede2570` (28 commits ahead of `d68bbd64`) |
| Host hardware / OS | Apple M4 Max (16 cores, 128 GiB RAM), macOS 27.0.0 (`Darwin arm64`, `xnu-13432.1.9`) |
| Go compiler | `go1.27.4 darwin/arm64` (identical for base & head) |
| `llgo2` compiler | `llgo2` `1fa55b2` with Homebrew `clang 22.1.8` (`-O 3` and `-O 3 -lto`, identical frozen binary for base & head) |
| Classic `xgo-dev/llgo` | `Unmeasured` in this campaign (deferred per owner instruction; CI LLGo semantic shards remain required prior to merge) |
| Wasmtime reference | `Wasmtime 48` (`wasmtime-phase` + pinned `wasmtime-go-runner`, Cranelift) |
| WasmEdge reference | `WasmEdge 0.17` (`wasmedge-phase` interpreter) |
| Wazero reference | `Wazero 1.12.0` (`wazero-phase` compiler & interpreter; WasmGC `Unsupported`) |
| Core 79 + Modern 10 harness | 79 workloads across 10 families (2 warmups + 7 samples/workload; 5 sustained blocks for Modern 10, 25 warm samples/block on `gc/struct-allocation`; `errors=0`, `load1` `5.15 -> 4.10 -> 4.80`) |
| WASI P3 HTTP harness | `world-rust-http.wasm`, 9 scenarios, 6 randomized paired blocks (2 warmups + 7 measured batches of 64 req/client; `GOMAXPROCS=4` for 4-worker cases; separate `--service-resources` allocation pass; `load1` `4.80 -> 5.88`) |

**Metric conventions:**
- **Speed change (Speedup):** positive means faster (`ref / cand - 1` for time/latency; `cand / ref - 1` for throughput RPS).
- **Quantity change (Qty):** negative means lower/fewer (`cand / ref - 1` for host CPU time, Peak RSS, bytes allocated/req, mallocs/req, GC cycles). Speed changes and quantity changes are strictly separated.
- **Unresolved controls:** macOS host background load (`load1` 4.10–5.88) and CPU frequency/thermal scaling are not pinned; these local Darwin/arm64 results are paired comparative evidence and do not by themselves close the controlled Linux/amd64 + macOS/arm64 production performance acceptance gate in [`docs/release-readiness.md`](../release-readiness.md).

---

## 2. Core 79 Native — Equal-Family Geomean, Per-Family Ratios, and Lifecycle Phases

### Summary (Equal-Family Geomean Speedup, `ref / cand`)

| Metric | wasmvm Go 1.27.4 | wasmvm llgo2 -O3 | wasmvm llgo2 -O3 -lto | wasmvm LLGo | Wasmtime 48 | WasmEdge 0.17 | Wazero 1.12 |
| --- | ---: | ---: | ---: | :---: | ---: | :---: | ---: |
| Speedup vs own `origin/main` (`d68bbd64`, `n=79`) | +18.0% (1.180×) | +18.3% (1.183×) | +17.7% (1.177×) | Unmeasured | Incomparable | Unmeasured | Incomparable |
| Speedup vs Go Head (`2ede2570`, `n=79`) | 0.0% (1.000×) | +2.5% (1.025×) | +1.0% (1.010×) | Unmeasured | -46.6% (0.534×) | Unmeasured | -50.1% (0.499×, `n=75`) |
| Speedup vs Wasmtime 48 (`n=79`) | **+87.4% (1.874×)** | **+92.0% (1.920×)** | **+89.2% (1.892×)** | Unmeasured | 0.0% (1.000×) | Unmeasured | -9.3% (0.907×, `n=75`) |
| Speedup vs Wazero 1.12 (`n=75`, no GC) | **+100.6% (2.006×)** | **+105.3% (2.053×)** | **+103.4% (2.034×)** | Unmeasured | +10.3% (1.103×) | Unmeasured | 0.0% (1.000×) |
| Preparation Geomean (ms, lower is faster) | 0.286 ms | 0.304 ms | **0.267 ms** | Unmeasured | 0.832 ms | Unmeasured | **0.207 ms** |
| Compile+Validate Geomean (ms, lower is faster) | 0.240 ms | 0.256 ms | **0.221 ms** | Unmeasured | 0.690 ms | Unmeasured | **0.111 ms** |
| First-Call Geomean (ms, lower is faster) | **0.088 ms** | **0.088 ms** | **0.088 ms** | Unmeasured | 0.224 ms | Unmeasured | 0.143 ms |

*Own `origin/main` (`d68bbd64`) Native baseline vs Wasmtime 48: Go `1.588×` (+58.8%), `llgo2 -O3` `1.623×` (+62.3%), `llgo2 -O3 -lto` `1.607×` (+60.7%); prep GM `0.298 / 0.296 / 0.274 ms`; first-call GM `0.093 / 0.084 / 0.091 ms`.*

### Per-Family Native Speedup vs Wasmtime 48 (`ref / cand`, >1.00× = faster than Wasmtime)

| Family | wasmvm Go 1.27.4 | wasmvm llgo2 -O3 | wasmvm llgo2 -O3 -lto | wasmvm Go vs `main` | wasmvm llgo2 -O3 vs `main` |
| --- | ---: | ---: | ---: | ---: | ---: |
| `core` | 0.81× | 0.88× | 0.94× | +9.0% (1.09×) | +8.0% (1.08×) |
| `float` | 0.98× | 1.00× | 0.99× | -1.0% (0.99×) | +1.0% (1.01×) |
| `gc` | 2.46× | 2.54× | 2.39× | +17.0% (1.17×) | +30.0% (1.30×) |
| `global` | 3.95× | 4.22× | 3.94× | +177.0% (2.77×) | +194.0% (2.94×) |
| `memory` | 1.03× | 0.97× | 0.96× | +16.0% (1.16×) | +6.0% (1.06×) |
| `runtime` | 1.79× | 1.86× | 1.92× | -2.0% (0.98×) | -1.0% (0.99×) |
| `table` | 6.28× | 6.06× | 5.93× | +2.0% (1.02×) | -1.0% (0.99×) |
| `threads` | 5.16× | 5.31× | 4.94× | +8.0% (1.08×) | +9.0% (1.09×) |
| `vector-float` | 1.01× | 1.06× | 1.07× | 0.0% (1.00×) | -1.0% (0.99×) |
| `vector-integer` | 1.15× | 1.17× | 1.17× | +19.0% (1.19×) | +15.0% (1.15×) |

*Note on `core` family: `core/call-control` is a single ultra-short call quantized to macOS `41.67 ns` clock ticks (`83 ns` Wasmtime vs `166–333 ns` `wasmvm`), pulling the `core` family geomean below `1.00×` even though sustained integer, function-call, and memory workloads match or outperform Wasmtime.*

---

## 3. Core 79 Interpreter — Equal-Family Geomean, Per-Family Ratios, and Lifecycle Phases

### Summary (Equal-Family Geomean Speedup, `ref / cand`)

| Metric | wasmvm Go 1.27.4 | wasmvm llgo2 -O3 | wasmvm llgo2 -O3 -lto | wasmvm LLGo | Wasmtime 48 | WasmEdge 0.17 | Wazero 1.12 |
| --- | ---: | ---: | ---: | :---: | :---: | ---: | ---: |
| Speedup vs own `origin/main` (`d68bbd64`, `n=79`) | +19.9% (1.199×) | +17.1% (1.171×) | +19.3% (1.193×) | Unmeasured | Unsupported | Incomparable | Incomparable |
| Speedup vs Go Head (`2ede2570`, `n=79`) | 0.0% (1.000×) | +14.0% (1.140×) | +17.8% (1.178×) | Unmeasured | Unsupported | -21.8% (0.782×) | -55.0% (0.450×, `n=75`) |
| Speedup vs WasmEdge 0.17 (`n=79`) | **+27.8% (1.278×)** | **+45.8% (1.458×)** | **+50.6% (1.506×)** | Unmeasured | Unsupported | 0.0% (1.000×) | -42.4% (0.576×, `n=75`) |
| Speedup vs Wazero 1.12 (`n=75`, no GC) | **+122.0% (2.220×)** | **+152.9% (2.529×)** | **+162.2% (2.622×)** | Unmeasured | Unsupported | +73.6% (1.736×) | 0.0% (1.000×) |
| Preparation Geomean (ms, lower is faster) | 0.111 ms | 0.114 ms | 0.108 ms | Unmeasured | Unsupported | 0.114 ms | **0.094 ms** |
| Compile+Validate Geomean (ms, lower is faster) | 0.064 ms | 0.063 ms | 0.061 ms | Unmeasured | Unsupported | **0.034 ms** | 0.041 ms |
| First-Call Geomean (ms, lower is faster) | 1.516 ms | 1.349 ms | **1.272 ms** | Unmeasured | Unsupported | 1.635 ms | 3.629 ms |

### Per-Family Interpreter Speedup vs WasmEdge 0.17 (`ref / cand`)

| Family | wasmvm Go 1.27.4 | wasmvm llgo2 -O3 | wasmvm llgo2 -O3 -lto | wasmvm Go vs `main` | wasmvm llgo2 -lto vs `main` |
| --- | ---: | ---: | ---: | ---: | ---: |
| `core` | 1.73× | 1.80× | 1.92× | +12.0% (1.12×) | +8.0% (1.08×) |
| `float` | 1.03× | 1.29× | 1.29× | +1.0% (1.01×) | -1.0% (0.99×) |
| `gc` | 1.27× | 1.46× | 1.46× | -5.0% (0.95×) | -1.0% (0.99×) |
| `global` | 1.30× | 1.58× | 1.60× | +8.0% (1.08×) | +10.0% (1.10×) |
| `memory` | 1.50× | 1.71× | 1.84× | +27.0% (1.27×) | +5.0% (1.05×) |
| `runtime` | 1.15× | 1.26× | 1.27× | +13.0% (1.13×) | +13.0% (1.13×) |
| `table` | 1.59× | 1.84× | 1.81× | +3.0% (1.03×) | +3.0% (1.03×) |
| `threads` | 1.70× | 1.92× | 1.92× | -5.0% (0.95×) | -1.0% (0.99×) |
| `vector-float` | 0.91× | **1.03×** | **1.13×** | **+124.0% (2.24×)** | **+116.0% (2.16×)** |
| `vector-integer` | 0.93× | **1.04×** | **1.13×** | **+67.0% (1.67×)** | **+93.0% (1.93×)** |

---

## 4. Modern 10 Sustained (5 Blocks, Native, Median ns/iter)

| Workload | Go Base (`d68bbd64`) | Go Head (`2ede2570`) | llgo2 -O3 Head | llgo2 -O3 -lto Head | Wasmtime 48 | Wazero 1.12 |
| --- | ---: | ---: | ---: | ---: | ---: | :---: |
| `gc/i31-roundtrip` | 1.34 | 1.33 | 1.32 | 1.33 | 1.80 | Unsupported |
| `gc/struct-access` | 1.01 | 1.03 | 1.02 | 1.02 | 1.02 | Unsupported |
| `gc/struct-allocation` (median) | 29.06 | **16.04** | **15.11** | **15.12** | **7.82** | Unsupported |
| `gc/struct-allocation` (mean incl. GC) | 27.12 | **14.59** | **13.59** | **13.46** | 60.17 | Unsupported |
| `gc/struct-allocation` (min no-GC) | 12.26 | **6.32** | **6.21** | **6.17** | 7.28 | Unsupported |
| `gc/struct-indirect-access` | 1.50 | 1.54 | 1.48 | 1.48 | 2.84 | Unsupported |
| `threads/private-memory` | 0.25 | 0.25 | 0.25 | 0.25 | 1.00 | Unmeasured |
| `threads/shared-memory` | 1.20 | 1.01 | 1.01 | 0.92 | 1.00 | Unmeasured |
| `threads/atomic-rmw` | 1.78 | 1.79 | 1.78 | 1.78 | 1.80 | Unmeasured |
| `threads/notify-empty` | 0.76 | 0.77 | 0.77 | 0.77 | 6.54 | Unmeasured |
| `threads/wait-mismatch` | 0.76 | 0.77 | 0.77 | 0.76 | 8.21 | Unmeasured |
| `threads/wait-timeout` | 0.77 | 0.78 | 0.77 | 0.77 | 42.19 | Unmeasured |
| **Modern 10 Geomean vs Wasmtime 48** | +155.3% (2.553×) | **+173.9% (2.739×)** | **+177.8% (2.778×)** | **+180.5% (2.805×)** | 0.0% (1.000×) | Unsupported |

---

## 5. WASI Preview 3 Async HTTP (6 Paired Blocks, `load1` 4.80–5.88)

WasmEdge `0.17` and Wazero `1.12` do not support WASI Preview 3 HTTP (`Unsupported`). The pinned Wasmtime P3 runner only implements buffered snapshot delivery; streaming scenarios are marked `Incomparable` for Wasmtime.

### Throughput (RPS, higher is faster)

| Scenario | wasmvm Go Base (`d68bbd64`) | wasmvm Go Head (`2ede2570`) | wasmvm llgo2 -O3 Head | wasmvm llgo2 -O3 -lto Head | wasmvm LLGo | Wasmtime 48 | WasmEdge 0.17 | Wazero 1.12 |
| --- | ---: | ---: | ---: | ---: | :---: | ---: | :---: | :---: |
| `16B/1w/snap` | 21,836 | 24,444 | 24,724 | **25,449** | Unmeasured | 19,961 | Unsupported | Unsupported |
| `16B/1w/stream` | 12,148 | 13,881 | 15,085 | **15,366** | Unmeasured | Incomparable | Unsupported | Unsupported |
| `64K/1w/snap` | 16,235 | 17,285 | **18,668** | 18,368 | Unmeasured | 17,271 | Unsupported | Unsupported |
| `64K/1w/stream` | 8,835 | 9,881 | 10,523 | **10,724** | Unmeasured | Incomparable | Unsupported | Unsupported |
| `16B/4w/snap` | 79,487 | **94,200** | 91,350 | 92,488 | Unmeasured | 75,742 | Unsupported | Unsupported |
| `16B/4w/stream` | 56,871 | **67,855** | 64,427 | 64,129 | Unmeasured | Incomparable | Unsupported | Unsupported |
| `64K/4w/snap` (buffered) | 53,635 | 60,685 | 63,665 | 63,400 | Unmeasured | **67,465** | Unsupported | Unsupported |
| `64K/4w/snap-cb` (caller-buffer) | 61,354 | **69,549** | 68,595 | 68,764 | Unmeasured | 67,241 | Unsupported | Unsupported |
| `64K/4w/stream` | 34,525 | 39,100 | 40,676 | **40,819** | Unmeasured | Incomparable | Unsupported | Unsupported |

### Paired Throughput Speedup (`cand / ref - 1`, 95% Bootstrap CI, positive = faster)

| Scenario & Reference | wasmvm Go 1.27.4 | wasmvm llgo2 -O3 | wasmvm llgo2 -O3 -lto |
| --- | ---: | ---: | ---: |
| `16B/1w/snap` vs own `origin/main` | +11.8% [+7.4%, +15.6%] | +10.9% [+8.3%, +13.6%] | +9.1% [+7.6%, +11.8%] |
| `16B/1w/snap` vs Wasmtime 48 | +23.0% [+20.9%, +25.0%] | +24.0% [+21.7%, +26.3%] | **+27.2% [+25.5%, +28.6%]** |
| `16B/1w/stream` vs own `origin/main` | +15.1% [+8.5%, +21.7%] | +17.5% [+13.4%, +22.6%] | **+16.1% [+13.3%, +20.6%]** |
| `64K/1w/snap` vs Wasmtime 48 | +1.7% [-2.2%, +5.6%] | **+6.4% [+4.7%, +7.9%]** | **+5.9% [+4.3%, +7.3%]** |
| `64K/1w/stream` vs own `origin/main` | +11.7% [+9.6%, +14.4%] | +13.3% [+10.4%, +15.4%] | +9.0% [+6.5%, +12.2%] |
| `16B/4w/snap` vs own `origin/main` | +18.8% [+16.3%, +21.3%] | +12.9% [+10.2%, +15.2%] | +9.9% [+9.0%, +10.6%] |
| `16B/4w/snap` vs Wasmtime 48 | **+25.6% [+20.6%, +31.3%]** | +22.5% [+19.1%, +25.5%] | +23.3% [+20.9%, +25.7%] |
| `16B/4w/stream` vs own `origin/main` | **+20.3% [+15.0%, +25.5%]** | +15.6% [+13.8%, +17.8%] | +9.9% [+6.7%, +14.3%] |
| `64K/4w/snap` vs own `origin/main` | +11.2% [+7.9%, +14.6%] | +7.8% [+5.0%, +10.3%] | +8.1% [+5.5%, +10.5%] |
| `64K/4w/snap` vs Wasmtime 48 | -11.3% [-13.4%, -9.5%] | -6.5% [-9.0%, -4.8%] | -5.5% [-6.8%, -3.9%] |
| `64K/4w/snap-cb` vs own `origin/main` | +15.5% [+10.4%, +20.8%] | +10.1% [+8.5%, +11.9%] | +6.8% [+5.4%, +8.4%] |
| `64K/4w/snap-cb` vs Wasmtime 48 | **+5.4% [+0.6%, +10.5%]** | **+3.1% [+1.1%, +4.9%]** | **+3.1% [+1.5%, +4.7%]** |
| `64K/4w/stream` vs own `origin/main` | +12.3% [+9.9%, +14.8%] | +11.4% [+9.3%, +13.3%] | +5.9% [+3.0%, +9.5%] |
| `64K/4w/stream` vs Go Head | 0.0% | **+4.3% [+2.8%, +5.9%]** | **+4.0% [+1.6%, +6.5%]** |

### 4-Worker Tail Latency, Preparation, First-Call, and Resource Quantities (lower is better)

| Metric (4 Workers) | wasmvm Go Head | wasmvm llgo2 -O3 Head | wasmvm llgo2 -O3 -lto Head | Wasmtime 48 |
| --- | ---: | ---: | ---: | ---: |
| `16B/4w/snap` p99 (`vs Wasmtime` speedup) | 2.459 ms (+35.7%) | 0.881 ms (+285.6%) | **0.855 ms (+297.3%)** | 3.390 ms |
| `64K/4w/snap` p99 (`vs Wasmtime` speedup) | 3.003 ms (+26.6%) | 1.275 ms (+196.3%) | **1.266 ms (+202.0%)** | 3.814 ms |
| `64K/4w/snap-cb` p99 (`vs Wasmtime` speedup) | 3.289 ms (+13.5%) | **1.145 ms (+230.4%)** | 1.165 ms (+231.0%) | 3.860 ms |
| `16B/4w/stream` p99 | 0.712 ms | 0.555 ms | **0.553 ms** | Incomparable |
| `64K/4w/stream` p99 | 0.966 ms | **0.728 ms** | 0.746 ms | Incomparable |
| `16B/4w/snap` Prep / First-Call | 45.7 ms / 11.37 ms | 45.0 ms / 11.88 ms | **44.1 ms** / 12.10 ms | 50.0 ms / 14.71 ms |
| `16B/4w/snap` CPU/req (`qty vs main`) | 47.4 µs (-15.3%) | 49.8 µs (-10.6%) | 49.3 µs (-8.8%) | **28.8 µs** |
| `64K/4w/snap` CPU/req (`qty vs main`) | 68.4 µs (-11.8%) | 68.4 µs (-8.3%) | 67.4 µs (-7.3%) | **34.7 µs** |
| `64K/4w/snap-cb` CPU/req (`qty vs main`) | 60.5 µs (-13.7%) | 64.0 µs (-9.1%) | 63.5 µs (-6.5%) | **34.7 µs** |
| `16B/4w/stream` CPU/req (`qty vs main`) | 65.4 µs (-17.1%) | 68.4 µs (-12.8%) | 68.4 µs (-9.7%) | Incomparable |
| `64K/4w/stream` CPU/req (`qty vs main`) | 106.4 µs (-11.3%) | **102.1 µs (-10.7%)** | 103.5 µs (-6.1%) | Incomparable |
| `16B/4w/snap` Peak RSS (`qty vs main`) | 118.6 MB (-8.0%) | 120.0 MB (-10.1%) | 119.1 MB (-10.2%) | **32.2 MB** |
| `64K/4w/snap` Peak RSS (`qty vs main`) | 123.2 MB (-4.2%) | 121.3 MB (-4.0%) | 119.1 MB (-4.7%) | **33.0 MB** |
| `16B/4w/snap` alloc/req · mallocs/req (`qty vs main`) | 15,434 B · **51.8** (-71.5%) | 15,386 B · **61.1** (-68.0%) | 15,386 B · **61.3** (-68.0%) | Unmeasured |
| `64K/4w/snap-cb` alloc/req · mallocs/req (`qty vs main`) | 16,289 B · **51.2** (-72.0%) | 16,129 B · **60.3** (-68.5%) | 16,133 B · **60.4** (-68.6%) | Unmeasured |
| `16B/4w/stream` alloc/req · mallocs/req (`qty vs main`) | 22,502 B · **100.3** (-68.3%) | 22,773 B · **114.3** (-65.1%) | 22,768 B · **114.2** (-65.1%) | Incomparable |
| `64K/4w/stream` alloc/req · mallocs/req (`qty vs main`) | 160,999 B · **114.8** (-65.8%) | 172,146 B · **128.6** (-63.3%) | 172,153 B · **128.3** (-63.2%) | Incomparable |

---

## 6. Rejected Experiments, Adverse Diagnostics, and Remaining Gaps

1. **Rejected / reverted experiments during this cycle:**
   - Renaming `AfterFunc` to `AfterCancel` in `8fc5c01d` broke Go stdlib `context.afterFuncer` matching and pushed `context.WithCancel(opCtx)` onto `context.go:523` bridge goroutines, regressing `16B/1w/stream` by `-12.1%` and `64K/1w/stream` by `-10.4%` on `llgo2` (and adding `+5–10 KiB/req` in `llgo2` `select_state`/`recvq_shards` allocations). Diagnosed via commit bisection and `sample`, and resolved cleanly in `2ede2570` by restoring `AfterFunc` and introducing lazy `hostCallContext`.
   - Removing `&& coalesced == nil` in `memory_loops.go` broke single-iteration private fuel-poll semantics (`TestCoalescedLoopEveryPCFullFramesMemoryAndGeneratedPoll`); reverted.
   - `nativeexec` `lastCompiled`/`lastLease` pointer cache increased validation cost on stale-module checks and slowed `16B/4w/snap`; reverted.
   - `execute.RunNativeReturn` fast path showed `0 ns` gain on timer-quantized `core/call-control` while adding branch cost (`47.9 -> 49.8 µs`) on multi-step P3 calls; reverted.
2. **Remaining gaps & open acceptance gates:**
   - **Host CPU & RSS:** On WASI P3 HTTP, `wasmvm` uses `+64.6%` to `+97.1%` higher host CPU quantity than Wasmtime 48 (`47.4–68.4 µs` vs `28.8–34.7 µs`; equivalently, Wasmtime uses `-39.2%` to `-49.3%` lower host CPU quantity) and `+260%` to `+273%` higher peak RSS (`118.6–123.2 MB` vs `32.2–33.0 MB`, ~`3.6×–3.7×` Go/GC runtime footprint).
   - **64 KiB buffered snapshot:** `wasmvm` remains `-5.5%` to `-11.3%` below Wasmtime 48 when allocating/copying a fresh buffered response slice; `caller-buffer` mode beats Wasmtime by `+3.1%` to `+5.4%`.
   - **Test-timeout note under unoptimized TSan:** `llgo2 test -O 0 -race ./pkg/wasi/preview3` hits the 30 s per-test timeout on `TestUpstreamWASIConsumers/interpreter/p3_sockets_tcp_streams` (passes 3/3 solo at `28.05–29.14 s` with 0 TSan warnings; full `preview3` passes cleanly in `139.04 s` under `llgo2 test -O 2 -race` with 0 TSan warnings).
   - **Multi-platform controlled acceptance:** Controlled Linux/amd64 benchmarks and classic `xgo-dev/llgo` CI/benchmark verification remain required to close production performance acceptance under [`docs/release-readiness.md`](../release-readiness.md).
