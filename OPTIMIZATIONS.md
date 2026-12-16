# Zero-Codegen Runtime Optimizations & L1i Cache Analysis

This fork of [`protocolbuffers/protobuf-go`](https://github.com/protocolbuffers/protobuf-go) answers a question raised by Go serialization benchmarks such as [`tillknuesting/golang-protobuf-json`](https://github.com/tillknuesting/golang-protobuf-json):

> **Why is `google.golang.org/protobuf` 2–4× slower than code-generating alternatives like `vtprotobuf` in Go microbenchmarks—and can a pure table-driven runtime beat codegen *both* on single-message benchmarks *and* under L1i cache pressure without generating per-message code?**

**Yes.** Without generating a single line of per-message marshal/unmarshal code, while preserving **100% Proto3 UTF-8 validation**, **`Reset()` semantics** (both of which `vtprotobuf` skips), and passing the entire upstream `protobuf-go` test suite:

- **Beats `vtprotobuf` on 9 of 10 single-message workloads** in `golang-protobuf-json` (up to **6.0× faster than `v1.36.12`** and **28–38% faster than `vtprotobuf` codegen** on `LargeBatch`, `Telemetry`, and `LogEntry`), while cutting Unmarshal heap allocations by **3×–8.6×** vs `vtprotobuf` (**5×–20×** vs `v1.36.12`), and **beats `buf.build/go/hyperpb` (default safe mode) on 3 of 5 Unmarshal payloads** while keeping standard mutable Go structs and fast Marshal.
- **Accelerates Google's `API_OPAQUE` & `[lazy=true]`** (`LargeBatch` Proxy Pass-Through: **364 µs / 6 allocs** — **14.6× faster than Stock Open**, **4.8× faster than `vtprotobuf`**, and even faster than `hyperpb-arena` Unmarshal-only!).
- **Beats `vtprotobuf` Marshal at every working-set size `N = 1..512`** (up to **2.96× faster** under L1i/L2 pressure) and **beats both `vtprotobuf` AND default `hyperpb` Unmarshal at every `N = 1..512`** (up to **1.70× faster than `vtprotobuf`**, with **3.8× fewer allocs**) on a Raspberry Pi 4 (Cortex-A72, **48 KiB L1i** / **1 MiB L2**), using **44.0 KiB** of hot VM `.text` instead of **5.1 MiB** (**119× smaller**).

---

## Why Stock `google.golang.org/protobuf` Was Slow

Profiling `google.golang.org/protobuf` revealed seven concrete bottlenecks in the runtime—none of which require codegen to fix:

1. **Reflective map encoding/decoding (~43–48% of CPU, 4 extra heap allocs per entry):**
   `internal/impl/codec_map.go` still carried a `// TODO: Consider generating specialized map coders` comment from 2019. Even on upstream `HEAD` (which added `mapKVPool`), maps still went through `reflect.Value`, `reflect.MapRange()`, `sync.Pool`, `protoreflect.Value` boxing (`PBValueOf`/`GoValueOf`), `convTstring`, and `reflect.Value.SetMapIndex()`.
2. **Two-pass Marshal (`Size()` + `Marshal()`):**
   Every `proto.Marshal(m)` walked the entire message tree twice, called `maps.Iter.Init` (and `chacha8rand`) twice per map, zeroed the freshly allocated output buffer via `makeslice` before immediately overwriting it, and unconditionally called `checkInitialized(m)` even on proto3 messages that cannot have required fields.
3. **Pointer-chasing metadata + indirect function calls per field:**
   `MessageInfo.orderedCoderFields` and `denseCoderFields` are slices of pointers (`[]*coderFieldInfo`) pointing to ~160-byte structs. Every scalar field executed an indirect function pointer call, blocking inlining and register allocation.
4. **Unconditional atomic `sizecache` stores & forward `append()` capacity checks:**
   Forward marshaling ran slice capacity/`growslice` branches on every tag, varint, and string, and unconditionally ran `atomic.StoreInt32` (`STLRW` on ARM64) on every message—causing MESI cache-line invalidation storms in concurrent marshaling.
5. **Per-string `mallocgc` + repeated-field `growslice` chains + per-struct `reflect.New` on Unmarshal:**
   Every decoded string triggered a separate `runtime.slicebytetostring` heap allocation (38–4,500+ tiny allocs per message), repeated slices grew `1 → 2 → 4 → 8 → ...`, maps rehashed on >8 entries, and repeated submessages called `reflect.New` one struct at a time.
6. **Element-by-element loops on little-endian packed floats/doubles/fixed slices:**
   On little-endian CPUs (`arm64`, `amd64`), wire-format packed `double`/`float`/`fixed64`/`fixed32` slices are bit-for-bit identical to Go's in-memory slice layout, yet were encoded/decoded one element at a time.
7. **Byte-by-byte UTF-8 validation on short ASCII strings:**
   Stdlib `unicode/utf8.ValidString` only enters its 8-byte SWAR loop when `len(s) > 9`, looping 1 byte at a time on short ASCII keys/IDs.

---

## Architectural Changes (Zero Codegen)

All changes live inside `internal/impl`, `internal/flags`, and `proto` with seamless fallback for MessageSets, lazy fields, opaque presence bitmaps, extensions, oneofs, and custom `protoreflect` messages:

### 1. Zero-Reflection Typed Map Coders (`codec_map_fast.go`, `codec_map.go`)
- Specializes `map[string]string` and common concrete scalar `map[K]V` types via Go generics matched on exact `reflect.Type`.
- Direct `for k, v := range m` and `(*mp)[k] = v` with inline tag/varint parsing, deterministic sorting via `slices.Sort`, and `makemap_small` for maps ≤ 8 entries.
- Eliminates **4 extra heap allocations per map entry** on Unmarshal.

### 2. Compact 32-Byte `fastField` Table + Inline Opcode VM (`codec_fast.go`, `codec_message.go`, `decode.go`)
- Packs hot per-field metadata (`offset uint32`, `wiretag uint32`, `tagsize uint8`, `op fastOp`, `flags uint8`, `mi`, `cf`) into a contiguous **32-byte struct** (2 fields per 64-byte cache line) in both field order (`fastFields`) and dense field-number order (`denseFast`).
- Single tight L1i-resident `switch f.op` loop in `sizePointerFast`, `marshalBackward`, and `unmarshalPointerFast`—the same table-driven VM idea behind `upb` and `hyperpb-go`, in pure Go.

### 3. Single-Pass Pooled Backward Marshaling & Fast Proto3 Entry (`codec_fast.go`, `encode.go`, `proto/encode.go`)
- Uses a per-P `sync.Pool` scratch buffer (4 KiB initial, growing up to 256 KiB) to marshal **backwards in a single pass**—completely eliminating the `Size()` pass, second map iteration (`chacha8rand`), nested `sizecache` reloads, and `append()`/`growslice` checks.
- Copies the exact slice out via `src := buf[pos:]; out := make([]byte, len(src)); copy(out, src)` which Go 1.27 compiles to `runtime.mallocgc(len, nil, false)` + `memmove` (allocates **without zeroing**).
- Also supports single-pass zero-allocation `MarshalAppend(buf[:0], m)` (`marshalOnePassInto`) directly into a caller-supplied buffer.
- Internal flags (`SupportMarshalOnePass`, `SupportNoInitCheck`) let `proto.Marshal` skip `methods.Size` and skip `checkInitialized` on messages with no transitive required fields.
- Guards `sizecache` stores with `atomic.LoadInt32(scPtr) != want` to prevent cross-core cache-line bouncing.

### 4. Upfront Private Wire Clone + Noscan String Slab + Field-Order Prediction + Batched Struct Allocation (`codec_fast.go`, `decode.go`, `proto/decode.go`)
- **Upfront wire clone for small/medium multi-string messages (`len(b) <= 4096`):** Makes one unzeroed `mallocgc(needzero=false)` + `memmove` copy of `in.Buf`, letting every decoded string slice directly into this private immutable copy (`unsafe.String`) with zero per-string copies or allocations while never aliasing `in.Buf` (and keeping `[]byte` fields copied so mutation cannot affect strings).
- **Noscan `stringSlab` (for > 4 KiB messages like `LargeBatch`):** Coalesces decoded strings into contiguous noscan chunks (≤ 1 KiB each) using fused SWAR copy+UTF8 (`allocUTF8String`).
- **Field-order prediction:** Checks if the next wire byte `b[0]` matches `fastFields[fi].wiretag` (or `fi+1` for 1 skipped zero field), bypassing tag shifting, field-number range checks, `EndGroup` checks, and `denseFast` lookup on ~95%+ of fields.
- **Consecutive repeated-field peek-ahead (`countConsecutiveLenDelim`):** Counts consecutive matching 1-byte tags for `repeated Message`, `repeated string`, and `map<string, string>` to pre-grow slices once, pre-size maps > 8 entries (using `makemap_small` for ≤ 8 entries), and batch-allocate repeated submessage structs in contiguous GC-typed batches of up to 32 via `reflect.MakeSlice`.
- **Single-`Reset` ordering in `proto.Unmarshal`:** Calls `mr.Reset()` before `m.ProtoReflect()` so `StoreMessageInfo` executes once instead of twice.

### 5. Little-Endian Bulk `copy` for Packed Float/Double/Fixed Slices (`codec_fast.go`)
- On little-endian architectures, packed `[]float64`, `[]float32`, `[]fixed64`, `[]sfixed64`, `[]fixed32`, and `[]sfixed32` marshal and unmarshal in a single `copy()` (`memmove`) instead of element-by-element loops.

### 6. Fused Single-Pass SWAR Copy + ASCII UTF-8 Validation (`utf8_fast.go`)
- `copyAndValidateUTF8String` and `copyAndValidateUTF8Bytes` read each `uint32`/`uint64` word **once**, copy it directly into `dst`, and check `(acc & 0x8080...) == 0` in the same register pass—eliminating both separate `utf8.ValidString` scans and `runtime.memmove` calls on 1–16 byte ASCII strings, while falling back to `unicode/utf8` immediately on any non-ASCII byte.

### 7. Opaque API (`API_OPAQUE`) & `[lazy = true]` FastVM (`codec_message_opaque.go`, `codec_field_opaque.go`, `validate.go`, `lazy.go`)
- Wires `initFastTables()` into `makeOpaqueCoderMethods`, adds `opOpaqueMessageSlice` (`*[]*T`) and packs `fastFlagHasPresence` / `fastFlagIsLazy` into the same 32-byte `fastField` table.
- Uses `LoadPresenceCache()` / `PresentInCache()` in `marshalBackward` & `sizePointerFast`, plus backward raw wire passthrough (`FindFieldInProto`) so untouched lazy submessages re-marshal without ever decoding.
- Replaces slow byte-by-byte lazy wire validation with an inline field-order-predicted SWAR `validateFast` loop + stack-backed `var statesBuf [16]validationState`, uses `makeslicecopy` for lazy buffer copying, batches `unmarshalLazyFastMessageSlice`, and adds `unmarshalLazyAliasStringField` for ≤ 4 KiB lazy submessages. Passes all 13 `go test -race ./internal/race_test/lazy` tests.

---

## Benchmarks

**Hardware & Toolchain:**
- Raspberry Pi 4 Model B Rev 1.4 — 4× ARM Cortex-A72 (`aarch64`)
- **L1i:** 48 KiB / core | **L1d:** 32 KiB / core | **L2:** 1 MiB shared
- Go `go1.27.4 linux/arm64`

### Part 1: Single-Message Suite (`tillknuesting/golang-protobuf-json`, refreshed Dec 2026)

| Scenario | Operation | Stock `v1.36.12` | `vtprotobuf` (Codegen, No UTF-8) | **This Fork (Drop-in VM, UTF-8)** | `hyperpb` *(Read-Only Default)* | `hyperpb-arena` *(Reused Arena + Alias)* | Fork vs `vtprotobuf` | Fork vs `v1.36.12` |
|---|---|---:|---:|---:|---:|---:|---|---|
| **SmallEvent** | Marshal | 4,671 ns (14) | 1,269 ns (2) | **1,073 ns** (2) | *6,421 ns (fallback)* | *n/a (read-only)* | **18.3% faster** | **4.35×** |
| **MediumOrder** | Marshal | 11,222 ns (26) | 3,040 ns (2) | **2,938 ns** (2) | *22,542 ns (fallback)* | *n/a (read-only)* | **3.5% faster** | **3.82×** |
| **LargeBatch** | Marshal | 2,168,777 ns (6002) | 499,770 ns (2) | **360,383 ns** (2) | *4,252,183 ns (fallback)* | *n/a (read-only)* | **38.7% faster** | **6.02×** |
| **Telemetry** | Marshal | 97,606 ns (2) | 113,982 ns (2) | **71,329 ns** (2) | *773,105 ns (fallback)* | *n/a (read-only)* | **59.8% faster** | **1.37×** |
| **LogEntry** | Marshal | 24,310 ns (82) | 6,592 ns (2) | **5,309 ns** (2) | *24,402 ns (fallback)* | *n/a (read-only)* | **24.2% faster** | **4.58×** |
| **MarshalParallel** | MediumOrder | 4,379 ns (25) | 1,716 ns (1) | **1,299 ns** (1) | — | — | **32.1% faster** | **3.37×** |
| **SmallEvent** | Unmarshal | 6,644 ns (24) | **2,336 ns** (12) | **2,660 ns** (**4**) | 3,972 ns (5) | **1,153 ns** (0) | ~12% slower, **3× fewer allocs** *(1.49× faster than default hyperpb)* | **2.50×** |
| **MediumOrder** | Unmarshal | 20,141 ns (75) | 8,875 ns (51) | **7,896 ns** (**10**) | 8,716 ns (6) | **3,203 ns** (0) | **12.4% faster, 5.1× fewer allocs** *(1.10× faster than default hyperpb)* | **2.55×** |
| **LargeBatch** | Unmarshal | 3,270,336 ns (11873) | 1,196,603 ns (5873) | **1,084,994 ns** (**1087**) | **966,224 ns** (16) | **444,196 ns** (0) | **10.3% faster, 5.4× fewer allocs** *(hyperpb wins fresh alloc via arena maps)* | **3.01×** |
| **Telemetry** | Unmarshal | 112,581 ns (5) | 125,703 ns (5) | **106,110 ns** (5) | **94,509 ns** (5) | **32,223 ns** (0) | **18.5% faster** *(hyperpb-arena zero-copy packed slice: 1.12 GB/s)* | **1.06×** |
| **LogEntry** | Unmarshal | 38,034 ns (140) | 15,661 ns (60) | **11,474 ns** (**7**) | 15,832 ns (7) | **5,685 ns** (0) | **36.5% faster, 8.6× fewer allocs** *(1.38× faster than default hyperpb)* | **3.31×** |

*(Parentheses show heap `allocs/op`. `buf.build/go/hyperpb v0.1.3` is a pure-Go read-only dynamic `protoreflect.Message` parser with no mutation and no custom Marshal fast path; `hyperpb-arena` reuses a manual `hyperpb.Shared` arena + `WithAllowAlias(true)` zero-copy. Experimental `hyperpb` online PGO `Recompile` failed `proto.Equal` on `repeated string` fields in v0.1.3 and is excluded.)*

#### Part 1A: `API_OPAQUE` & `[lazy = true]` FastVM (Pi 4, Go 1.27.4)

| Workload | Stock Open `v1.36.12` | Stock Opaque / Lazy `v1.36.12` | **This Fork (Opaque / Lazy FastVM)** | Speedup vs Stock Opaque/Lazy |
|---|---:|---:|---:|---|
| `SmallEvent` Marshal (`API_OPAQUE`) | 4,555 ns (13) | 5,046 ns (13) | **887 ns** (1) | **5.69×** |
| `MediumOrder` Marshal (`API_OPAQUE`) | 10,712 ns (25) | 11,001 ns (25) | **2,460 ns** (1) | **4.47×** |
| `LargeBatch` Marshal (`API_OPAQUE`) | 2,174,356 ns (6001) | 2,227,988 ns (6001) | **384,767 ns** (1) | **5.79×** |
| `LargeBatch` Unmarshal (`API_OPAQUE`) | 3,010,086 ns (11873) | 3,098,307 ns (11874) | **1,298,067 ns** (1088) | **2.39× (10.9× fewer allocs)** |
| `MediumOrder` Proxy RT (`[lazy=true]`) | 31,535 ns (100) | 24,247 ns (78) | **8,964 ns** (12) | **2.71× (3.52× vs Stock Open)** |
| `LargeBatch` UnmarshalOnly (`[lazy=true]`) | 3,010,086 ns (11873) | 532,906 ns (5) | **313,747 ns** (5) | **1.70× (9.59× vs Stock Open)** |
| `LargeBatch` Proxy RT (`[lazy=true]`) | 5,308,477 ns (17874) | 576,748 ns (6) | **364,151 ns** (6) | **1.58× (14.6× vs Open · 4.8× vs `vtprotobuf`)** |

---

### Part 1B: Cloud x86_64 Single-Message Suite (GCP `e2-micro`, Intel Xeon @ 2.20 GHz)

**Hardware:** GCP `e2-micro` (`us-central1-a`), `Intel(R) Xeon(R) CPU @ 2.20GHz` (`x86_64`), **32 KiB L1i** | **32 KiB L1d** | **256 KiB L2** | **55 MiB L3**, Go `go1.27.4 linux/amd64`.

| Scenario | Operation | Stock `v1.36.12` | `vtprotobuf` (Codegen, No UTF-8) | **This Fork (No Codegen)** | vs `vtprotobuf` | vs `v1.36.12` |
|---|---|---:|---:|---:|---|---|
| **SmallEvent** | Marshal | 2,418 ns (14 allocs) | 690.9 ns (2 allocs) | **561.8 ns** (276 MB/s) | **23.0% faster** | **4.30×** |
| **MediumOrder** | Marshal | 5,765 ns (26 allocs) | 1,769 ns (2 allocs) | **1,458 ns** (330 MB/s) | **21.3% faster** | **3.95×** |
| **LargeBatch** | Marshal | 1,095,008 ns (6002 allocs) | 285,362 ns (2 allocs) | **192,455 ns** (410 MB/s) | **48.3% faster** | **5.69×** |
| **Telemetry** | Marshal | 49,432 ns (2 allocs) | 50,488 ns (2 allocs) | **40,441 ns** (891 MB/s) | **24.8% faster** | **1.22×** |
| **LogEntry** | Marshal | 12,823 ns (82 allocs) | 4,108 ns (2 allocs) | **2,730 ns** (647 MB/s) | **50.5% faster** | **4.70×** |
| **MarshalParallel** | MediumOrder | 5,900 ns (25 allocs) | 1,636 ns (1 alloc) | **1,273 ns** (378 MB/s) | **28.5% faster** | **4.63×** |
| **SmallEvent** | Unmarshal | 3,186 ns (24 allocs) | 1,224 ns (12 allocs) | **1,289 ns** (**4 allocs**) | ~tied (5%), **3× fewer allocs** | **2.47×** |
| **MediumOrder** | Unmarshal | 9,477 ns (75 allocs) | 4,666 ns (51 allocs) | **3,819 ns** (**10 allocs**) | **22.2% faster, 5.1× fewer allocs** | **2.48×** |
| **LargeBatch** | Unmarshal | 1,534,501 ns (11873 allocs) | 648,080 ns (5873 allocs) | **580,187 ns** (**1087 allocs**) | **11.7% faster, 5.4× fewer allocs** | **2.64×** |
| **Telemetry** | Unmarshal | 66,736 ns (5 allocs) | 71,126 ns (5 allocs) | **58,420 ns** (617 MB/s) | **21.7% faster** | **1.14×** |
| **LogEntry** | Unmarshal | 19,350 ns (140 allocs) | 8,616 ns (60 allocs) | **5,230 ns** (**7 allocs**, 338 MB/s) | **64.7% faster, 8.6× fewer allocs** | **3.70×** |

On x86_64, `vtprotobuf` generates **5,753 KiB (5.6 MiB)** of hot `.text` for 512 message types vs **38.8 KiB** for this fork's table-driven VM (**148× smaller**). On the same `e2-micro` (`32 KiB L1i` / `256 KiB L2`), running `benchmarks/icache` (`-cpu=1`) scaled Marshal from **1.28× faster** at `N = 1` up to **1.93× faster** at `N = 512`, and Unmarshal from **1.32× faster** at `N = 1` up to **1.98×–2.19× faster** at `N = 128..512` *(note: `e2-micro` entered sustained CPU burst throttling during the third suite, so absolute `ns/op` were uniformly scaled while relative Fork-vs-`vtprotobuf` ratios at each `N` confirm the L1i/L2 advantage on x86_64 as well)*.

---

### Part 3: Go Stdlib & Zero-GC Findings

1. **Go GC Overhead (`GOGC=off GOMEMLIMIT=256MiB`):**
   Default `GOGC=100` spent 13–25% of total CPU scanning the tiny benchmark heap. Running with `GOGC=off GOMEMLIMIT=256MiB` pushed `MarshalParallel` from **1,455 ns → 685.5 ns (701.6 MB/s, 2.1× faster)**, `LogEntry` Marshal to **4,221 ns (418 MB/s)**, `Telemetry` Marshal to **61.1 µs (590 MB/s)**, and `LargeBatch` Unmarshal sub-millisecond (**995.6 µs**).
2. **Go 1.27 Stdlib Map Randomization (`internal/runtime/maps/table.go:757`):**
   Every `for k, v := range m` calls `chacha8rand` **twice** (`it.entryOffset = rand(); it.dirOffset = rand()`)—even on small maps (`dirLen == 0`, ≤ 8 entries) where `dirOffset` is unused. Benchmarking a direct linear SwissTable scan vs Go `range` on `map[string]string` measured **14.0 ns vs 172.8 ns (12.3× faster)** for 3 entries and **23.8 ns vs 203.2 ns (8.5× faster)** for 6 entries. (Kept out of this fork for Go-version portability; belongs in Go's stdlib.)
3. **Zero-GC Reuse (`0 B/op`, `0 allocs/op`, 0% GC):**
   - **Marshal (`MarshalOptions{}.MarshalAppend(buf[:0], m)`):** **578 ns (253 MB/s)** on `SmallEvent` (vs `vtprotobuf-reusebuf` 540 ns) and **1,963 ns (507 MB/s)** on `LogEntry` (**27% faster** than `vtprotobuf-reusebuf` 2,487 ns).
   - **Unmarshal (pooled struct + Go `clear(map)` + `slice[:0]` + `UnmarshalAliasStringsAndBytes` on immutable wire frames):** **760 ns (192 MB/s, 0 allocs)** on `SmallEvent` (**8.8× faster than `v1.36.12`, 3.4× faster than `vtprotobuf`**) and **3,270 ns (305 MB/s, 0 allocs)** on `LogEntry` (**12.7× faster than `v1.36.12`, 5.3× faster than `vtprotobuf`**).

---

### Part 2: L1i Cache-Thrashing Simulation (`benchmarks/icache`)

Measures Marshal and Unmarshal throughput across **512 distinct Protobuf message types** (`Msg000`–`Msg511`, 12 fields each) visited in shuffled order across working sets `N = 1..512`, pinned to 1 Cortex-A72 core (`-cpu=1`).

#### Compiled `.text` Footprint (`go tool nm -size`)

| Implementation | Hot `.text` Size (512 types) | Scaling with `N` | Fits in 48 KiB L1i? |
|---|---:|---|---|
| **`vtprotobuf` Marshal + Size** | **2,184 KiB** (~4.3 KiB / type) | `O(N)` linear | Exceeds L1i at **N ≈ 12**, exceeds 1 MiB L2 at **N ≈ 240** |
| **`vtprotobuf` Unmarshal** | **3,064 KiB** (~6.0 KiB / type) | `O(N)` linear | Exceeds L1i at **N ≈ 8**, exceeds 1 MiB L2 at **N ≈ 170** |
| **`vtprotobuf` Combined** | **5,248 KiB (5.1 MiB)** | `O(N)` linear | 7.0 MB generated `.go` source |
| **`hyperpb` TDP VM + thunks** | **199.2 KiB** (614.8 KiB pkg total) | **`O(1)` constant** | Fits in 1 MiB L2 regardless of `N` (Unmarshal-only) |
| **This Fork (Table-Driven VM, incl. Opaque/Lazy)** | **44.0 KiB total** | **`O(1)` constant** | **Always (~92% of 48 KiB L1i total, 119× smaller than `vtprotobuf`)** |

#### Marshal Latency Across Working Set Size (`ns/op`, `-cpu=1`)

| Working Set (`N` types) | `vtprotobuf` `.text` | Stock `v1.36.12` | **This Fork (No Codegen)** | `vtprotobuf` (Codegen) | This Fork vs `vtprotobuf` |
|---:|---:|---:|---:|---:|---|
| **1** | 4.3 KiB | 6,112 ns | **1,487 ns** | 1,685 ns | **Fork 1.13× faster** |
| **8** | 34.1 KiB | — | **1,534 ns** | 1,868 ns | **Fork 1.22× faster** |
| **16** | 68.3 KiB *(> L1i)* | — | **1,562 ns** | 2,073 ns | **Fork 1.33× faster** |
| **32** | 136.5 KiB | 6,515 ns | **1,661 ns** | 2,251 ns | **Fork 1.36× faster** |
| **64** | 273.0 KiB | — | **1,707 ns** | 2,481 ns | **Fork 1.45× faster** |
| **128** | 546.0 KiB | 7,341 ns | **1,776 ns** | 3,552 ns | **Fork 2.00× faster** |
| **256** | 1,092 KiB *(> L2)* | — | **2,068 ns** | 6,112 ns | **Fork 2.96× faster** |
| **512** | 2,184 KiB | 8,976 ns | **2,716 ns** | 7,150 ns | **Fork 2.63× faster** |

#### Unmarshal Latency Across Working Set Size (`ns/op`, `-cpu=1`)

| Working Set (`N` types) | `vtprotobuf` `.text` | Stock `v1.36.12` | **This Fork (5 allocs, 784 B)** | `vtprotobuf` (19 allocs, 818 B) | `hyperpb` Default (5 allocs, Read-Only) | `hyperpb-arena` (0 allocs, Read-Only) | This Fork vs `vtprotobuf` |
|---:|---:|---:|---:|---:|---:|---:|---|
| **1** | 6.0 KiB | 9,540 ns | **4,115 ns** | 4,628 ns | 6,343 ns | **1,386 ns** | **Fork 1.12× faster** *(beats default hyperpb 1.54×)* |
| **8** | 47.9 KiB | — | **4,293 ns** | 4,916 ns | 6,211 ns | **1,414 ns** | **Fork 1.15× faster** |
| **16** | 95.8 KiB *(> L1i)* | — | **4,350 ns** | 5,114 ns | 6,371 ns | **1,414 ns** | **Fork 1.18× faster** |
| **32** | 191.5 KiB | 9,917 ns | **4,458 ns** | 5,493 ns | 6,461 ns | **1,420 ns** | **Fork 1.23× faster** |
| **64** | 383.0 KiB | — | **4,593 ns** | 5,796 ns | 6,523 ns | **1,457 ns** | **Fork 1.26× faster** |
| **128** | 766.0 KiB | 11,427 ns | **4,850 ns** | 7,532 ns | **6,594 ns** *(crosses vt!)* | **1,485 ns** | **Fork 1.55× faster** |
| **256** | 1,532 KiB *(> L2)* | — | **5,525 ns** | 9,368 ns | **7,133 ns** | **1,536 ns** | **Fork 1.70× faster** *(hyperpb-arena 6.10× vs vt)* |
| **512** | 3,064 KiB | 12,702 ns | **6,141 ns** | 10,059 ns | **7,266 ns** (+15%) | **1,886 ns** | **Fork 1.64× faster** *(hyperpb-arena 5.33× vs vt)* |

---

## Reproducing

### Run the full `protobuf-go` test suite
```bash
go test ./proto/... ./internal/... ./encoding/... ./reflect/... ./types/...
```

### Run the L1i cache-thrashing benchmark
```bash
cd benchmarks/icache
go run ./cmd/genproto
go test -bench=. -benchmem -benchtime=500ms -cpu=1 -run=^$
```
*(Requires `protoc-gen-go` and `protoc-gen-go-vtproto` on `PATH` or in `$(go env GOPATH)/bin`.)*
