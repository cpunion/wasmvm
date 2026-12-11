# wasmvm

[![License](https://img.shields.io/badge/license-MIT-blue)](LICENSE)
[![CI](https://github.com/cpunion/wasmvm/actions/workflows/ci.yml/badge.svg?event=pull_request)](https://github.com/cpunion/wasmvm/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8)](go.mod)
[![API](https://img.shields.io/badge/API-experimental_v0.1.0-orange)](docs/releases/v0.1.0.md)
[![Coverage gate](https://img.shields.io/badge/coverage_gate-%E2%89%A590%25_per_package-blue)](scripts/check_coverage.py)

**wasmvm** is a self-contained WebAssembly runtime written in Go, with its own **portable interpreter** (`CGO_ENABLED=0`) and **amd64/arm64 native JIT compiler**. The exact same codebase builds and runs with **Go**, **LLGo**, and **llgo2**.

It implements **Core 2.0 / 3.0**, **WasmGC**, **Core Threads**, **5 Phase 3–4 non-JS extensions**, the **Component Model**, and versioned **WASI Preview 1 / 2 / 3** (including async HTTP services and streams) — with zero wrapper dependency on Wasmtime, WasmEdge, Wasmer, or Wazero.

> [!NOTE]
> **Experimental status (`v0.1.0`):** The public `pkg/...` APIs and Phase 3 proposal snapshots are experimental; full multi-platform controlled performance acceptance and an independent security audit remain open. See [v0.1.0 release notes](docs/releases/v0.1.0.md) and the [release contract](docs/release-readiness.md).

---

## Why wasmvm?

- **One owned engine, two execution tiers** — switch between the zero-cgo portable interpreter (`CGO_ENABLED=0`) and the native `amd64`/`arm64` JIT compiler without changing guest or host code.
- **Modern WebAssembly out of the box** — full Core 3.0 (`WasmGC`, tail calls, `try_table` exceptions, `memory64`, multi-memory, relaxed SIMD), Core Threads (67 atomics + `wait`/`notify`), Component Model Canonical ABI, and WASI **0.2.12** / **0.3.2**.
- **Competitive speed and low tail latency** — on Apple M4 Max (`darwin/arm64`), `wasmvm` native averages **1.87×–1.92×** Wasmtime 48 across 79 Core/SIMD/GC/Threads benchmarks, the interpreter averages **1.28×–1.51×** WasmEdge 0.17 and **2.22×–2.62×** Wazero 1.12, and WASI P3 4-worker HTTP reaches **91k–94k RPS** (`16 B`) with **0.86–1.27 ms p99** on `llgo2` (vs `3.39–3.86 ms` on Wasmtime 48).
- **Strict isolation & resource governance** — explicit per-`Store` quotas for frames, slots, linear memory, tables, GC heap, and native code, deterministic `--fuel` metering, cooperative cancellation, and capability-based filesystem/network grants.

```mermaid
flowchart LR
    Guest["Guest .wasm (Core 2/3, Component, WASI P1/P2/P3)"] --> Frontend["Decode & Validate"]
    Frontend --> IR["Shared Typed SSA / Slot IR"]
    IR --> Interp["Portable Interpreter (CGO_ENABLED=0)"]
    IR --> JIT["Native JIT Compiler (amd64 / arm64)"]
    Interp --> Runtime["Store: WasmGC, Threads, Fuel, Cancellation"]
    JIT --> Runtime
    Runtime --> WASI["Component Scheduler & WASI P1 / P2 / P3 Host"]
```

---

## Quick Start

### 1. Build & Run the CLI

Requires **Go 1.26+** (tested with Go 1.27.4). Native JIT on Go requires cgo + a C compiler; the portable interpreter builds with `CGO_ENABLED=0`.

```sh
git clone https://github.com/cpunion/wasmvm.git
cd wasmvm

# Default build (interpreter + native JIT on Linux amd64 / macOS arm64)
go build -o wasmvm ./cmd/wasmvm

# Portable zero-cgo build (interpreter only)
CGO_ENABLED=0 go build -o wasmvm-portable ./cmd/wasmvm

# LLGo release build (pinned toolchain: docs/design/llgo-ci.md)
llgo build -O3 -lto=full -o wasmvm-llgo ./cmd/wasmvm
```

Run Core modules and WASI commands (all flags precede the `.wasm` path):

```sh
# Validate and inspect a module
./wasmvm validate benchmarks/embedded/fixtures/call-control.wasm
./wasmvm inspect --profile core3 benchmarks/embedded/fixtures/call-control.wasm

# Execute an exported function (interpreter or native JIT)
./wasmvm run --export run benchmarks/embedded/fixtures/call-control.wasm i32:42 i32:1
./wasmvm run --backend native --export run benchmarks/embedded/fixtures/call-control.wasm i32:42 i32:1

# Run WASI Preview 1 / Preview 2 / Preview 3 / legacy wasi-threads
./wasmvm run --wasi --env MODE=test --dir /work=/tmp/work app-p1.wasm arg1
./wasmvm run --wasi-preview 2 app-p2.wasm arg1
./wasmvm run --wasi-preview 3 --backend native --timeout 10s app-p3.wasm
./wasmvm run --wasi-threads --profile core3 --backend native threaded.wasm
```

Environment variables, filesystem directories, and networking are **denied by default** unless explicitly granted. See the [CLI Guide](docs/cli.md) for fuel budgets, preopens, stdin/stdout, and quotas.

### 2. Embed in Go

```go
package main

import (
	"fmt"
	"os"

	"github.com/cpunion/wasmvm/pkg/vm"
)

func main() {
	binary, err := os.ReadFile("benchmarks/embedded/fixtures/call-control.wasm")
	if err != nil {
		panic(err)
	}

	cfg := vm.DefaultEngineConfig()
	cfg.Backend = "native" // or "interpreter"
	cfg.Profile = "core3"  // or "core2"

	engine, err := vm.NewEngineWithConfig(cfg)
	if err != nil {
		panic(err)
	}
	defer engine.Close()

	mod, err := engine.Compile(nil, binary)
	if err != nil {
		panic(err)
	}
	defer mod.Close()

	store, err := engine.NewStore(vm.DefaultStoreConfig())
	if err != nil {
		panic(err)
	}
	defer store.Close()

	inst, err := vm.NewLinker(store).Instantiate(nil, mod, vm.CallOptions{})
	if err != nil {
		panic(err)
	}
	run, err := inst.Export("run")
	if err != nil {
		panic(err)
	}
	res, err := run.Call(nil, []vm.Value{vm.I32(42), vm.I32(1)}, vm.CallOptions{})
	if err != nil {
		panic(err)
	}
	bits, _, _ := res.Values[0].Bits()
	fmt.Println(bits) // 42
}
```

### Public Go Packages (`github.com/cpunion/wasmvm/...`)

| Package | Purpose |
| --- | --- |
| [`pkg/wasm`](pkg/wasm) | Value types, feature flags, errors, and trap codes |
| [`pkg/vm`](pkg/vm) | `Engine`, `Store`, compilation, linking, typed calls, and reference roots |
| [`pkg/component`](pkg/component) | Component Model, Canonical ABI, resources, async tasks, futures/streams |
| [`pkg/wasi/preview1`](pkg/wasi/preview1) | WASI Preview 1 host capabilities (46 declared imports) |
| [`pkg/wasi/threads`](pkg/wasi/threads) | Legacy `wasi-threads` thread-spawn groups |
| [`pkg/wasi/preview2`](pkg/wasi/preview2) | Versioned WASI `0.2.12` CLI, filesystem, sockets, and HTTP providers |
| [`pkg/wasi/preview3`](pkg/wasi/preview3) | Versioned WASI `0.3.2` async CLI, streams, HTTP services, and middleware |

See [Embedding Guide](docs/embedding.md) and [executable examples](pkg/vm/example_test.go).

---

## Comparison with Other Runtimes

### Feature & Standards Matrix

Legend: 🟢 Supported · 🟡 Partial / Experimental · ⚪ Not supported / Out of scope (audited snapshots; see [capability audit](docs/research/status-2026-11-01.md)).

| Capability | **wasmvm** | Wasmtime 48 | WasmEdge 0.17 | Wazero 1.12 | Wasmer 7.3 |
| --- | --- | --- | --- | --- | --- |
| Host language | Go (Go / LLGo / llgo2) | Rust | C++ | Go | Rust |
| Zero-cgo pure-Go mode | 🟢 Interpreter | ⚪ | ⚪ | 🟢 Interpreter & JIT | ⚪ |
| Native JIT / AOT | 🟢 amd64 / arm64 JIT | 🟢 Cranelift / Winch | 🟢 LLVM AOT | 🟢 amd64 / arm64 JIT | 🟢 Cranelift / LLVM |
| Core 2.0 + Fixed SIMD (236 ops) | 🟢 Both backends | 🟢 | 🟢 | 🟢 | 🟢 |
| Core 3.0 (GC, Tail Calls, EH, Memory64, Multi-Memory, Relaxed SIMD) | 🟢 Both backends | 🟢 | 🟡 AOT GC issues on macOS | ⚪ No GC / Memory64 | ⚪ No GC |
| Core Threads (67 atomics + wait/notify) | 🟢 `--threads` | 🟢 | 🟢 | 🟡 Experimental | 🟢 |
| Phase 3–4 Extensions (Wide Arith, Compact Imports, Custom Pages, Custom Descriptors, Stack Switching) | 🟢 5 gated snapshots | 🟡 Selected flags | 🟡 Selected flags | ⚪ | 🟡 Selected flags |
| Component Model & Canonical ABI | 🟢 Sync & Async | 🟢 | 🟡 Partial | ⚪ | ⚪ |
| WASI Preview 1 | 🟢 72/72 suite | 🟢 | 🟢 | 🟢 | 🟢 (+ WASIX) |
| WASI Preview 2 (`0.2.12`) | 🟢 92/92 suite | 🟢 | 🟡 Partial | ⚪ | 🟡 Partial |
| WASI Preview 3 (`0.3.2` Async HTTP/Streams) | 🟢 60/60 suite | 🟢 | ⚪ | ⚪ | ⚪ |

<details>
<summary>Expand full Core 2.0 / Core 3.0 / Phase 3–5 proposal checklist (61,395 Core 3.0 binary assertions)</summary>

| Proposal / Feature | Profile / Phase | Gate / Status |
| --- | --- | --- |
| MVP, Mutable Globals, Sign-Extension, Non-Trapping Conversions, Multi-Value, Reference Types, Bulk Memory, Fixed SIMD (236 ops) | Core 2.0 (default) | 🟢 Implemented (51,139 binary assertions / 148 scripts) |
| Tail Calls, Extended Const, Typed Function Refs, WasmGC, Multi-Memory, Relaxed SIMD (20 ops), Final EH (`try_table`/`exnref`), Memory64/Table64 | Core 3.0 (`--profile core3`) | 🟢 Implemented (61,395 binary assertions / 259 scripts) |
| Branch Hinting | Core 3.0 | 🟡 Accepted & ignored |
| Threads (67 atomics, shared memory, wait/notify) | Phase 4 | 🟢 `--threads` |
| Compact Import Section | Phase 4 | 🟢 `--compact-imports` |
| Wide Arithmetic (4 ops) | Phase 4 | 🟢 `--wide-arithmetic` |
| Custom Page Sizes (1 B / 64 KiB) | Phase 3 (experimental) | 🟢 `--custom-page-sizes` |
| Custom Descriptors (non-JS) | Phase 3 (experimental) | 🟢 `--custom-descriptors` |
| Stack Switching (typed one-shot continuations) | Phase 3 (experimental) | 🟢 `--stack-switching` |
| JS BigInt, JS String Builtins, JSPI, Web CSP, ESM Integration | JS / Browser | ⚪ Out of scope |

</details>

---

### Performance Comparison (`v0.1.0`, measured at `2ede2570`)

Fresh paired measurements on **Apple M4 Max (16 cores, 128 GB RAM, macOS 27 / Darwin arm64, `load1` 4.10–5.88)** comparing `wasmvm` implementation head `2ede2570` against `origin/main` (`d68bbd64`) and pinned competitors (**Go 1.27.4**, **llgo2 `1fa55b2`**, **Wasmtime 48**, **WasmEdge 0.17**, **Wazero 1.12.0**; classic `xgo-dev/llgo` is `Unmeasured` in this campaign). Full per-family tables, CIs, preparation/first-call phases, and raw evidence are in [performance-v0.1.0-2026-12-11.md](docs/research/performance-v0.1.0-2026-12-11.md).

#### 1. Core 79 Native — Equal-Family Geomean Speedup (vs Wasmtime 48 = 1.00×, higher is faster)

```mermaid
xychart-beta
    title "Core 79 Native Equal-Family Geomean Speedup vs Wasmtime 48 (higher is faster)"
    x-axis ["Wazero 1.12*", "Wasmtime 48", "wasmvm Go", "wasmvm llgo2 -lto", "wasmvm llgo2 -O3"]
    y-axis "Speedup (x vs Wasmtime 48)" 0 --> 2.2
    bar [0.91, 1.00, 1.87, 1.89, 1.92]
```

*\*Wazero 1.12 does not support WasmGC (`n=75` vs `n=79` for Wasmtime and `wasmvm`).*

| Metric (Core 79 Native) | wasmvm Go 1.27.4 | wasmvm llgo2 -O3 | wasmvm llgo2 -O3 -lto | wasmvm LLGo | Wasmtime 48 | WasmEdge 0.17 | Wazero 1.12 |
| --- | ---: | ---: | ---: | :---: | ---: | :---: | ---: |
| Speedup vs `origin/main` (`d68bbd64`) | +18.0% (1.180×) | +18.3% (1.183×) | +17.7% (1.177×) | Unmeasured | Incomparable | Unmeasured | Incomparable |
| Speedup vs Wasmtime 48 (`n=79`) | **+87.4% (1.874×)** | **+92.0% (1.920×)** | **+89.2% (1.892×)** | Unmeasured | 0.0% (1.000×) | Unmeasured | -9.3% (0.907×, `n=75`) |
| Speedup vs Wazero 1.12 (`n=75`, no GC) | **+100.6% (2.006×)** | **+105.3% (2.053×)** | **+103.4% (2.034×)** | Unmeasured | +10.3% (1.103×) | Unmeasured | 0.0% (1.000×) |
| Modern 10 Sustained vs Wasmtime 48 | **+173.9% (2.739×)** | **+177.8% (2.778×)** | **+180.5% (2.805×)** | Unmeasured | 0.0% (1.000×) | Unmeasured | Unsupported (GC) |
| Preparation Geomean (lower is faster) | 0.286 ms | 0.304 ms | **0.267 ms** | Unmeasured | 0.832 ms | Unmeasured | **0.207 ms** |
| First-Call Geomean (lower is faster) | **0.088 ms** | **0.088 ms** | **0.088 ms** | Unmeasured | 0.224 ms | Unmeasured | 0.143 ms |

> Per-family Native vs Wasmtime 48 (`wasmvm llgo2 -O3`): `core` 0.88× (`-lto` 0.94×; single-call timer quantization on `call-control`), `float` 1.00×, `gc` **2.54×**, `global` **4.22×**, `memory` 0.97× (`Go` 1.03×), `runtime` **1.86×**, `table` **6.06×**, `threads` **5.31×**, `vector-float` **1.06×**, `vector-integer` **1.17×**. On `gc/struct-allocation`, `wasmvm` mean latency is **13.46–14.59 ns/iter** (no-GC min **6.17–6.32 ns**) vs Wasmtime 48 **60.17 ns/iter** mean (median `7.82 ns`, no-GC min `7.28 ns`).

#### 2. Core 79 Interpreter — Equal-Family Geomean Speedup (vs WasmEdge 0.17 = 1.00×, higher is faster)

```mermaid
xychart-beta
    title "Core 79 Interpreter Equal-Family Geomean Speedup vs WasmEdge 0.17 (higher is faster)"
    x-axis ["Wazero 1.12*", "WasmEdge 0.17", "wasmvm Go", "wasmvm llgo2 -O3", "wasmvm llgo2 -lto"]
    y-axis "Speedup (x vs WasmEdge 0.17)" 0 --> 1.8
    bar [0.58, 1.00, 1.28, 1.46, 1.51]
```

| Metric (Core 79 Interpreter) | wasmvm Go 1.27.4 | wasmvm llgo2 -O3 | wasmvm llgo2 -O3 -lto | wasmvm LLGo | Wasmtime 48 | WasmEdge 0.17 | Wazero 1.12 |
| --- | ---: | ---: | ---: | :---: | :---: | ---: | ---: |
| Speedup vs `origin/main` (`d68bbd64`) | +19.9% (1.199×) | +17.1% (1.171×) | +19.3% (1.193×) | Unmeasured | Unsupported | Incomparable | Incomparable |
| Speedup vs WasmEdge 0.17 (`n=79`) | **+27.8% (1.278×)** | **+45.8% (1.458×)** | **+50.6% (1.506×)** | Unmeasured | Unsupported | 0.0% (1.000×) | -42.4% (0.576×, `n=75`) |
| Speedup vs Wazero 1.12 (`n=75`, no GC) | **+122.0% (2.220×)** | **+152.9% (2.529×)** | **+162.2% (2.622×)** | Unmeasured | Unsupported | +73.6% (1.736×) | 0.0% (1.000×) |
| Preparation Geomean (lower is faster) | 0.111 ms | 0.114 ms | 0.108 ms | Unmeasured | Unsupported | 0.114 ms | **0.094 ms** |
| First-Call Geomean (lower is faster) | 1.516 ms | 1.349 ms | **1.272 ms** | Unmeasured | Unsupported | 1.635 ms | 3.629 ms |

> `wasmvm llgo2` (`-O3` and `-O3 -lto`) outperforms WasmEdge 0.17 across **all 10/10 interpreter families**, including `vector-float` (`1.03×–1.13×`) and `vector-integer` (`1.04×–1.13×`).

#### 3. WASI Preview 3 Async HTTP (4 Workers, 16 Clients, Native)

```mermaid
xychart-beta
    title "WASI P3 HTTP 4-Worker Throughput: 16 B & 64 KiB Snapshot (kRPS, higher is faster)"
    x-axis ["16B: Wasmtime", "16B: Go", "16B: llgo2-lto", "64K-buf: Wasmtime", "64K-buf: llgo2-lto", "64K-cb: Wasmtime", "64K-cb: Go", "64K-cb: llgo2-lto"]
    y-axis "Throughput (kRPS)" 0 --> 105
    bar [75.7, 94.2, 92.5, 67.5, 63.4, 67.2, 69.5, 68.8]
```

```mermaid
xychart-beta
    title "WASI P3 HTTP 4-Worker Tail Latency p99 (ms, lower is better)"
    x-axis ["16B: Wasmtime", "16B: Go", "16B: llgo2-lto", "64K-cb: Wasmtime", "64K-cb: Go", "64K-cb: llgo2-lto"]
    y-axis "p99 Latency (ms)" 0 --> 4.2
    bar [3.39, 2.46, 0.86, 3.86, 3.29, 1.17]
```

| WASI P3 HTTP Metric (4 Workers) | wasmvm Go 1.27.4 | wasmvm llgo2 -O3 | wasmvm llgo2 -O3 -lto | wasmvm LLGo | Wasmtime 48 | WasmEdge 0.17 | Wazero 1.12 |
| --- | ---: | ---: | ---: | :---: | ---: | :---: | :---: |
| 16 B Snapshot RPS (`vs Wasmtime`) | **94,200** (+25.6%) | **91,350** (+22.5%) | **92,488** (+23.3%) | Unmeasured | 75,742 | Unsupported | Unsupported |
| 64 KiB Snapshot buffered RPS (`vs Wasmtime`) | 60,685 (-11.3%) | 63,665 (-6.5%) | 63,400 (-5.5%) | Unmeasured | **67,465** | Unsupported | Unsupported |
| 64 KiB Snapshot caller-buffer RPS (`vs Wasmtime`) | **69,549** (+5.4%) | **68,595** (+3.1%) | **68,764** (+3.1%) | Unmeasured | 67,241 | Unsupported | Unsupported |
| 16 B Streaming RPS (`vs main`) | **67,855** (+20.3%) | **64,427** (+15.6%) | **64,129** (+9.9%) | Unmeasured | Incomparable | Unsupported | Unsupported |
| 64 KiB Streaming RPS (`vs main`) | **39,100** (+12.3%) | **40,676** (+11.4%) | **40,819** (+5.9%) | Unmeasured | Incomparable | Unsupported | Unsupported |
| 16 B Snapshot p99 (lower is better) | 2.459 ms | 0.881 ms | **0.855 ms** | Unmeasured | 3.390 ms | Unsupported | Unsupported |
| 64 KiB caller-buffer p99 (lower is better) | 3.289 ms | **1.145 ms** | 1.165 ms | Unmeasured | 3.860 ms | Unsupported | Unsupported |
| 16 B Snapshot CPU/req (quantity, lower is less) | 47.4 µs | 49.8 µs | 49.3 µs | Unmeasured | **28.8 µs** | Unsupported | Unsupported |
| 16 B Snapshot Peak RSS (quantity, lower is less) | 118.6 MB | 120.0 MB | 119.1 MB | Unmeasured | **32.2 MB** | Unsupported | Unsupported |
| 16 B Snapshot mallocs/req (`vs main`) | **51.8** (-71.5%) | **61.1** (-68.0%) | **61.3** (-68.0%) | Unmeasured | Unmeasured | Unsupported | Unsupported |
| 16 B Streaming mallocs/req (`vs main`) | **100.3** (-68.3%) | **114.3** (-65.1%) | **114.2** (-65.1%) | Unmeasured | Incomparable | Unsupported | Unsupported |

> [!IMPORTANT]
> **Trade-offs & open acceptance gates:**
> - **Host CPU & Memory Footprint:** On WASI P3 HTTP, `wasmvm` uses **+64.6% to +97.1% higher host CPU quantity** than Wasmtime 48 (`47.4–68.4 µs` vs `28.8–34.7 µs`; equivalently, Wasmtime uses `-39.2%` to `-49.3%` less host CPU) and **+260% to +273% higher peak RSS** (`118.6–123.2 MB` vs `32.2–33.0 MB`, ~`3.6×–3.7×` due to the Go/GC host runtime).
> - **Buffered 64 KiB Snapshot:** Wasmtime 48 still leads the extra-copy buffered mode (`67.5k` vs `wasmvm llgo2` `63.4k–63.7k`, `-5.5%` to `-6.5%`), whereas zero-extra-copy `caller-buffer` mode beats Wasmtime (`+3.1%` to `+5.4%`) with **3.3× lower p99 latency**.
> - **Platform Scope:** The charts above are Darwin/arm64 measurements; controlled Linux/amd64 acceptance and classic `xgo-dev/llgo` comparison remain tracked separately. Historical benchmark records (2026-11-01 to 2026-11-20) are preserved in [`docs/research/`](docs/research/).

---

## Supported Platforms & CI Quality Gates

| Target | Go (`1.27`) | LLGo (`-O3 -lto=full`) | `llgo2` (`-O3` / `-lto`) | Status |
| --- | --- | --- | --- | --- |
| Portable Interpreter (`CGO_ENABLED=0`) | 🟢 Supported | 🟢 Supported | 🟢 Supported | Same semantic suites |
| Linux `amd64` Native JIT | 🟢 cgo required | 🟢 Pinned CI target | 🟢 Supported | Validated target |
| macOS `arm64` Native JIT | 🟢 cgo required | 🟢 Pinned CI target | 🟢 Supported | Validated target |
| Other OS / Arch Native JIT | ⚪ Not validated | ⚪ Not validated | ⚪ Not validated | Interpreter only |

Every PR is gated on **all 32 root test packages + P3 benchmark module** across Go and LLGo shards, race detection (`-race`), `GOEXPERIMENT=cgocheck2`, fuzz smoke checks, and a **≥90% statement coverage floor for every executable package** (verified locally at `90.91%–100.00%` on `2ede2570`).

---

## Development & Documentation

```sh
# Run Go test suite and per-package >=90% coverage gate
go test -coverpkg=./internal/...,./pkg/... -coverprofile=cov.out ./internal/... ./pkg/...
python3 scripts/check_coverage.py --minimum 90 cov.out

# Verify race safety and checked-in extension corpora
go test -race -count=1 ./pkg/vm ./pkg/component ./pkg/wasi/preview3
python3 scripts/core_extensions_corpus.py
```

| Documentation | Purpose |
| --- | --- |
| [v0.1.0 Release Notes](docs/releases/v0.1.0.md) | Release scope, verification summary, and known limitations |
| [v0.1.0 Benchmark Report](docs/research/performance-v0.1.0-2026-12-11.md) | Complete Core 79, Modern 10, and WASI P3 HTTP competitor tables |
| [CLI Guide](docs/cli.md) · [Embedding Guide](docs/embedding.md) | Lifetimes, capabilities, quotas, and API usage |
| [Architecture](docs/design/architecture.md) · [Core Compiler](docs/design/core-compiler.md) · [Native ABI](docs/design/native-abi.md) | IR, slot lowering, codegen, GC roots, and resumption contracts |
| [Core Extensions](docs/design/core-extensions.md) · [WASI Worlds](docs/design/wasi-worlds.md) | Feature gates, proposal pins, and WASI inventories |
| [Release Readiness](docs/release-readiness.md) · [Roadmap](docs/roadmap.md) · [Validation](docs/validation.md) | Versioning policy, boundary review, and open acceptance gates |

---

## License

Licensed under the [MIT License](LICENSE). Third-party conformance suites and fixtures retain their upstream licenses and provenance manifests (e.g., [Core 2 provenance](testdata/core2/README.md#provenance-and-notices)).
