# Zero-Codegen Runtime Optimizations, CNCF Real-World & L1 Cache Analysis

This fork of [`protocolbuffers/protobuf-go`](https://github.com/protocolbuffers/protobuf-go) answers a question raised by Go serialization benchmarks such as [`tillknuesting/golang-protobuf-json`](https://github.com/tillknuesting/golang-protobuf-json):

> **Why is `google.golang.org/protobuf` 3–7× slower than code-generating alternatives like `vtprotobuf`—and can a pure drop-in, table-driven runtime beat codegen *both* on single-message benchmarks *and* on complex CNCF / L1-cache-thrashing workloads without generating per-message code?**

**Yes.** Without generating a single line of per-message marshal/unmarshal code, while preserving **100% Proto2/Proto3/Editions UTF-8 validation**, **`Reset()` semantics** (both of which `vtprotobuf` skips), and passing the entire upstream `protobuf-go` test suite:

- **Beats `vtprotobuf` on all 10 of 10 single-message workloads** in `golang-protobuf-json` (up to **7.46× faster than `v1.36.12`** and **79.5%–93.1% faster than `vtprotobuf` codegen** on `LargeBatch` Marshal and `Telemetry` Unmarshal), while cutting Unmarshal heap allocations by **6×–66×** vs `vtprotobuf` (`LargeBatch` `5,873 → 89 allocs`, **133×** vs `v1.36.12`) and **beating `buf.build/go/hyperpb` (default safe mode) on all 5 of 5 Unmarshal payloads**.
- **Dominates real-world CNCF & L1d/L1i cache-thrashing schemas ([`benchmarks/realworld`](./benchmarks/realworld/README.md)):** beats Envoy's `vtprotobuf` `MarshalVTStrict` by **1.39×** (`80.5 µs` vs `112.2 µs`) while cutting Envoy Unmarshal to **50 allocs**, reaches **120–161 MB/s** on OpenTelemetry Traces/Logs/Metrics, and beats `vtprotobuf` by **1.78× Marshal / 1.23× Unmarshal (38× fewer allocs)** on `DeepGraph` and **2.74× Marshal / 1.50× Unmarshal** on 256-type polymorphic L1i+L1d+L2 thrashing.
- **Accelerates Google's `API_OPAQUE` & `[lazy=true]`** (`LargeBatch` Proxy Pass-Through: **364 µs / 6 allocs** — **14.6× faster than Stock Open**, **4.8× faster than `vtprotobuf`**).
- **Beats `vtprotobuf` Marshal at every working-set size `N = 1..512`** (up to **3.85× faster** under L1i/L2 pressure) and **beats both `vtprotobuf` AND default `hyperpb` Unmarshal at every `N = 1..512`** (up to **2.01× faster than `vtprotobuf`**, with **3 allocs/op** vs 19) on a Raspberry Pi 4 (Cortex-A72, **48 KiB L1i** / **32 KiB L1d** / **1 MiB L2**), keeping hot Marshal (**17.0 KiB**) and Unmarshal (**27.4 KiB**) loops inside L1i vs **5.1 MiB** for 512 generated types.

---

## Why Stock `google.golang.org/protobuf` Was Slow

Profiling `google.golang.org/protobuf` across microbenchmarks and CNCF schemas revealed nine concrete runtime bottlenecks—none of which require codegen to fix:

1. **Reflective map encoding/decoding & Go 1.27 SwissTable overhead (~40–53% of CPU/allocs):**
   Stock `codec_map.go` routed maps through `reflect.Value`, `reflect.MapRange()`, `protoreflect.Value` boxing, and `SetMapIndex()`. Even with typed `for k, v := range m`, Go 1.26–1.27's `maps.Iter.Init` initializes a 160-byte iterator and calls `chacha8rand` twice per map, while `make(map[string]V)` + first `m[k]=v` performs **2 heap allocations + `chacha8rand`** per small map (`maps.Map` header + lazy `growToSmall` group).
2. **Two-pass Marshal (`Size()` + `Marshal()`) & scratch-buffer double writes:**
   Stock `proto.Marshal(m)` walks the entire message tree twice, zeros the output buffer before overwriting it, and runs `checkInitialized(m)` even on proto3 messages without required fields. Naive single-pass scratch pooling still writes every byte twice (scratch + `copy(out, src)`), doubling L1d cache traffic.
3. **Pointer-chasing metadata, GC pointer scanning, & per-`MessageInfo` bound closures:**
   `orderedCoderFields` (`[]*coderFieldInfo`) chases 160-byte structs and indirect function pointers per field. Even a 32-byte struct table with embedded pointers (`mi`, `cf`) across 512 types creates ~28,000 GC-scanned pointers (`runtime.scanObjectsSmall`) and 12 cache lines per type, while `mi.marshal`/`mi.unmarshal` method values allocate heap closures and add indirect dispatch hops.
4. **Real-world schema cliffs (`oneof`, `*T` pointers, `map<string, *Message>`):**
   Production CNCF schemas (`OpenTelemetry` `AnyValue`/metrics, `Envoy` xDS/`structpb.Struct`, `etcd` `TxnRequest`, `Prometheus` Proto2) rely heavily on `oneof` wrappers, Proto2/`optional` `*T` pointers, and `map<string, *Message>`. Falling back to `map[itab]` lookups, `reflect.New(ot)`, or `new(T)` per field creates massive CPU and allocation cliffs.
5. **Unconditional atomic `sizecache` stores & forward `append()` capacity checks:**
   Forward marshaling runs capacity/`growslice` branches on every tag, varint, and string, and unconditionally runs `atomic.StoreInt32` (`STLRW` on ARM64)—causing MESI cache-line invalidation storms in concurrent marshaling.
6. **Per-field `mallocgc` on strings, `[]byte`, packed slices, & submessages:**
   Every decoded string, `[]byte`, packed numeric slice, and submessage triggered separate heap allocations (`1,800–11,800+` allocs per message), and dynamic `reflect.ArrayOf` struct slabs hit `internal/sync.HashTrieMap.Load` inside `reflect.New`.
7. **Sparse wide-message tag misses:**
   Wide enterprise/synthetic messages (128–256 fields, field numbers `>= 16`) skip dozens of unset fields at a time; naive 1-byte `fi`/`fi+1` prediction breaks permanently after skipping ≥2 fields and misses 2-byte tags (`16..2047`).
8. **Element-by-element loops on little-endian packed floats/doubles/fixed slices:**
   Wire-format packed `double`/`float`/`fixed64`/`fixed32` slices are bit-for-bit identical to Go's in-memory slice layout on little-endian CPUs (`arm64`, `amd64`).
9. **Byte-by-byte UTF-8 validation on short ASCII strings:**
   Stdlib `unicode/utf8.ValidString` loops 1 byte at a time on short keys/IDs instead of fusing word-sized SWAR ASCII checks with the copy pass.

---

## Architectural Changes (Zero Codegen)

All changes live inside `internal/impl`, `internal/flags`, and `proto` with seamless fallback for MessageSets, extensions, groups, and custom `protoreflect` messages:

### 1. Compact 8-Byte `noscan` `fastOpWord` VM + Pre-Switch Zero Skip (`codec_fast.go`, `codec_message.go`, `message.go`)
- Packs each field's hot instruction into a single **8-byte `uint64` (`fastOpWord`)**: `[op:8 | wt16:16 | offset:20 | zeroSkip:2 | flags:2 | auxIdx:16]`, paired with a **2-byte `noscan` `denseIdx` (`[]uint16`)** lookup table and cold `fastAux` metadata.
- **Zero GC scan overhead** on VM tables (`[]uint64` and `[]uint16` are 100% `noscan`, 8 fields per 64-byte cache line) and co-locates `coderMessageInfo` immediately after `MessageInfo.initDone`.
- **2-bit pre-switch zero/nil skip** tests `*(*uint64)(fp) == 0`, `*(*uintptr)(fp+8) == 0` (slices/strings/`oneof` interfaces), or `*(*uint32)(fp) == 0` *before* the opcode jump table, skipping empty fields in wide messages in ~2 instructions.
- Replaces per-`MessageInfo` bound method closures with stateless `fastMarshal`, `fastUnmarshal`, `fastSize`, and `fastCheckInitialized` functions, and factors cold/bulky opcodes into `//go:noinline` helpers so hot Marshal (**17.0 KiB**) and Unmarshal (**27.4 KiB**) loops stay resident in Cortex-A72's **48 KiB L1i** cache.

### 2. Full Real-World Opcode Coverage (`oneof`, `*T` Pointers, `map<string, *Message>`, Packed Numeric Slices)
- **Inline `oneof` (`opOneof` / `opOneof*`):** Compresses all variants of a `oneof` into **1 entry** in `fastOps` on Marshal/Size; on Unmarshal, dispatches each variant field number directly via `unmarshalOps`/`denseIdx` and allocates wrapper backing slots (`*uint64`, `*string`, `*[]byte`, `*pointer`) from `decodeArena` slabs with **zero `reflect.New` calls**.
- **Proto2 & `proto3 optional` pointers (`opPtr*`, `opBytesPresence`):** Encodes/decodes `*bool`, `*int32`, `*sint32`, `*uint32`, `*int64`, `*sint64`, `*uint64`, `*float32`, `*float64`, `*string`, and presence-tracked `[]byte` inline using `decodeArena` scalar/string slabs.
- **Direct `map[string]*Message` (`opMapStringMessage*`):** Operates directly on `*(*map[string]unsafe.Pointer)(fp)` (verified at `init()`), bypassing `reflect.Value` completely.
- **Complete packed & unpacked slice opcodes:** Inline support for `[][]byte` (`opBytesSlice`), SWAR packed `int64`/`uint64`/`int32`/`uint32`/enum/zigzag `sint32`/`sint64`/`bool` slices, and bulk-copied `double`/`float`/`fixed64`/`fixed32` slices.

### 3. Self-Verifying Go 1.26–1.27 SwissTable Scanner & Single-Alloc Map Arena (`swiss_map_fast.go`, `codec_map_fast.go`)
- **Direct single-group & multi-table scan (Marshal/Size):** Empirically verifies `maps.Map`, 8-slot `group`, and multi-group `table` offsets against live runtime maps at `init()` (falling back automatically on mismatch or `-tags=purego`/`protoreflect`). Scans occupied slots via SWAR `^ctrls & 0x8080808080808080` without `maps.Iter` or `chacha8rand`, and stack-insertion-sorts `≤ 8`-entry deterministic maps with `0` allocations.
- **Pre-initialized single-group map arena slabs (Unmarshal):** Batch-allocates `[8]swiss*MapBlock` (`maps.Map` header + 8-slot `group` in one struct with identical GC pointer bitmaps and `0x8080...` empty control bytes), turning **16 heap allocations + 8 `chacha8rand` calls into 1 allocation** while remaining 100% compatible with runtime `m[k]=v`, `delete`, `clear`, and `growToTable` (>8 entries).

### 4. Single-Write `wireSizeHint` + `marshalSlabPool` Backward Marshaling (`codec_fast.go`, `encode.go`, `proto/encode.go`)
- **Direct Go size-class output allocation (`≤ 512 B` and `> 2,304 B`):** Records each `MessageInfo`'s rounded-up Go `mallocgc` size class in `wireSizeHint`, allocates `buf := make([]byte, hint)`, marshals backwards **once** directly into `buf`, and returns `buf[pos:hint:hint]`—eliminating scratch buffers, `sync.Pool` pin/unpin, stack zeroing, and the second `memcpy` (with automatic 50%-utilization decay if payloads shrink).
- **Shared 8 KiB `marshalSlabPool` (`513..2,304 B`):** Slices medium outputs (`buf[pos:end:end]`) with 8-byte TSAN-aligned boundaries directly from pooled 8 KiB `noscan` slabs (`0 allocs/op`, keeping `≥ 2,304 B` headroom so pooled slabs never trigger overflow retries).
- Also supports zero-allocation `MarshalAppend(buf[:0], m)` (`marshalOnePassInto`), `UseCachedSize` fast paths, and guarded `sizecache` stores.

### 5. Bounded Stack `decodeArena`, `wireClonePool`, `bytesSlab`, & 1B/2B Tag Prediction (`codec_fast.go`, `decode.go`)
- **`wireClonePool` (`≤ 2 KiB`) & `makeslicecopy` (`≤ 8 KiB`):** Clones multi-string inputs into 8-byte-aligned `noscan` pooled slabs (`cap == len`) so all decoded strings alias private immutable memory with `0` per-string allocations while **never** aliasing `in.Buf`. Larger messages coalesce strings into `≤ 4 KiB` `stringSlab` chunks.
- **8-byte-aligned `bytesSlab` (`≤ 8 KiB` `noscan`):** Coalesces `[]byte` fields and packed numeric slices (`[]int64`, `[]int32`, `[]float64`, `[]float32`, `[]bool`) with `cap == len` (isolated from `stringSlab` and TSAN shadow-word safe).
- **16-slot stack-resident `decodeArena` (`0` heap escapes):** Uses a 1-based MRU index (`lastIdx uint8`, avoiding self-pointers so `var arena decodeArena` stays 100% on the stack) and `reflect.Zero` for `> 1,024 B` `[N]T` struct slabs (bypassing `reflect.New`'s `ptrMap` `HashTrieMap.Load`).
- **1-byte & 2-byte tag prediction + resynchronization:** Predicts `fi` and `fi+1` for both 1-byte (`field 1..15`) and 2-byte (`field 16..2047`) tags, and resynchronizes `fi = idx + 1` on `denseIdx` hits so sparse wide messages immediately regain tag prediction after skipping blocks of unset fields.

### 6. Fused SWAR Copy + ASCII UTF-8 (`utf8_fast.go`) & Opaque/Lazy FastVM (`codec_message_opaque.go`, `lazy.go`, `validate.go`)
- Inline `≤ 32 B` 64-bit SWAR ASCII copy+validation paths split from `//go:noinline` slow loops so callers stay within Go's inliner budget, falling back to `unicode/utf8` on any non-ASCII byte.
- Full `API_OPAQUE` & `[lazy=true]` support via `opOpaqueMessageSlice`, cached presence bitmaps (`PresentInCache`), backward raw lazy wire passthrough (`FindFieldInProto`), and field-order-predicted `validateFast`.

---

## Benchmarks

**Hardware & Toolchain:**
- Raspberry Pi 4 Model B Rev 1.4 — 4× ARM Cortex-A72 (`aarch64`)
- **L1i:** 48 KiB / core | **L1d:** 32 KiB / core | **L2:** 1 MiB shared
- Go `go1.27.4 linux/arm64`

### Part 1: Single-Message Suite (`tillknuesting/golang-protobuf-json`, refreshed Dec 2026)

| Scenario | Operation | Stock `v1.36.12` | `vtprotobuf` (Codegen, No UTF-8) | **This Fork (Drop-in VM, UTF-8)** | `hyperpb` *(Read-Only Default)* | `hyperpb-arena` *(Reused Arena + Alias)* | Fork vs `vtprotobuf` | Fork vs `v1.36.12` |
|---|---|---:|---:|---:|---:|---:|---|---|
| **SmallEvent** | Marshal | 4,671 ns (14) | 1,328 ns (2) | **974 ns** (2) | *6,421 ns (fallback)* | *n/a (read-only)* | **36.3% faster** | **4.80×** |
| **MediumOrder** | Marshal | 11,222 ns (26) | 3,206 ns (2) | **2,808 ns** (2) | *22,542 ns (fallback)* | *n/a (read-only)* | **14.2% faster** | **4.00×** |
| **LargeBatch** | Marshal | 2,168,777 ns (6002) | 521,721 ns (2) | **290,696 ns** (2) | *4,252,183 ns (fallback)* | *n/a (read-only)* | **79.5% faster** | **7.46×** |
| **Telemetry** | Marshal | 97,606 ns (2) | 101,678 ns (2) | **96,890 ns** (2) | *773,105 ns (fallback)* | *n/a (read-only)* | **4.9% faster** *(24.4% at `-cpu=1`)* | **1.01×** |
| **LogEntry** | Marshal | 24,310 ns (82) | 7,328 ns (2) | **5,721 ns** (**1**) | *24,402 ns (fallback)* | *n/a (read-only)* | **28.1% faster** | **4.25×** |
| **SmallEvent** | Unmarshal | 6,644 ns (24) | 2,572 ns (12) | **2,363 ns** (**2**) | 5,613 ns (5) | **1,203 ns** (0) | **8.8% faster, 6× fewer allocs** *(2.38× vs hyperpb)* | **2.81×** |
| **MediumOrder** | Unmarshal | 20,141 ns (75) | 9,536 ns (51) | **9,458 ns** (**8**) | 9,875 ns (6) | **3,352 ns** (0) | **1%–12% faster, 6.4× fewer allocs** *(beats hyperpb)* | **2.13×** |
| **LargeBatch** | Unmarshal | 3,270,336 ns (11873) | 1,293,449 ns (5873) | **904,380 ns** (**89**) | 909,677 ns (15) | **587,730 ns** (1) | **43.0% faster, 66× fewer allocs** *(beats hyperpb)* | **3.62×** |
| **Telemetry** | Unmarshal | 112,581 ns (5) | 136,333 ns (5) | **70,586 ns** (5) | 102,660 ns (5) | 94,428 ns (1) | **93.1% faster** *(1.34× faster than hyperpb-arena!)* | **1.59×** |
| **LogEntry** | Unmarshal | 38,034 ns (140) | 22,301 ns (60) | **14,994 ns** (**6**) | 18,527 ns (7) | **10,793 ns** (1) | **48.7% faster, 10× fewer allocs** *(1.24× vs hyperpb)* | **2.54×** |

*(Parentheses show heap `allocs/op`. At `-cpu=1`, this fork likewise beats `vtprotobuf` on all 10 of 10 workloads—including `LargeBatch` Marshal `325.8 µs` vs `662.5 µs` = **2.03× faster** and `SmallEvent` Unmarshal `2,696 ns` vs `3,018 ns`.)*

---

### Part 2: Real-World CNCF & Synthetic L1-Thrashing Suite (`benchmarks/realworld`, `-cpu=1`)

#### A. Real-World CNCF Production Schemas

| Schema (Wire Size) | Marshal (`ns/op`, Throughput, Allocs) | Unmarshal (`ns/op`, Throughput, Allocs) | Notes |
|---|---|---|---|
| **Envoy `ClusterLoadAssignment`** (7.5 KB) | **80,493 ns** (`93.1 MB/s`, 1 alloc) | **352,311 ns** (`21.3 MB/s`, **50 allocs**) | **1.39× faster** than Envoy's `MarshalVTStrict` (`112,239 ns`) |
| **OTel `ExportMetricsServiceRequest`** (6.7 KB) | **41,607 ns** (`161.3 MB/s`, 1 alloc) | **196,230 ns** (`34.2 MB/s`, **57 allocs**) | Sum + Histogram `oneof`s, `optional` flags/bounds, `AnyValue` |
| **OTel `ExportLogsServiceRequest`** (7.2 KB) | **58,173 ns** (`123.6 MB/s`, 1 alloc) | **245,000 ns** (`29.3 MB/s`, **66 allocs**) | Nested `KeyValue`/`AnyValue` structured log bodies |
| **OTel `ExportTraceServiceRequest`** (9.4 KB) | **78,738 ns** (`119.8 MB/s`, 1 alloc) | **322,899 ns** (`29.2 MB/s`, **72 allocs**) | Multi-span traces, `bytes` IDs, events, `AnyValue` attributes |
| **Prometheus `MetricFamily` (Proto2)** (8.9 KB) | **79,525 ns** (`112.2 MB/s`, 1 alloc) | **322,683 ns** (`27.7 MB/s`, **101 allocs**) | Proto2 `*string`, `*float64`, `*uint64` pointer fields |
| **etcd `RangeResponse`** (15.6 KB, 100 KVs) | **50,267 ns** (`310.0 MB/s`, 1 alloc) | **83,473 ns** (`186.7 MB/s`, **8 allocs**) | 200 `[]byte` KV slices coalesced into `bytesSlab` |
| **etcd `TxnRequest`** (2.0 KB) | **12,259 ns** (`163.1 MB/s`, **0 allocs**) | **47,074 ns** (`42.5 MB/s`, **14 allocs**) | `Compare` + `RequestOp` `oneof` branches |

#### B. Synthetic L1i + L1d Cache-Thrashing Workloads (`-cpu=1`)

| Workload | Op | **This Fork (No Codegen)** | `vtprotobuf` (Codegen) | This Fork vs `vtprotobuf` |
|---|---|---:|---:|---|
| **`DeepGraph`** (17.9 KB, 4-level tree + maps + oneofs) | Marshal | **104,331 ns** (`172.0 MB/s`, 1 alloc) | 186,182 ns (`96.4 MB/s`, 1 alloc) | **Fork 1.78× faster** |
| **`DeepGraph`** | Unmarshal | **466,387 ns** (**52 allocs**) | 575,318 ns (1,992 allocs) | **Fork 1.23× faster · 38.3× fewer allocs** |
| **`MegaWide256`** (256 fields, >2 KB struct > L1d lines) | Marshal | **17,684 ns** (**0 allocs**) | 26,220 ns (1 alloc) | **Fork 1.48× faster (`0 allocs/op`)** |
| **`MegaWide256`** | Unmarshal | **60,613 ns** (**13 allocs**) | 64,553 ns (193 allocs) | **Fork 1.06× faster · 14.8× fewer allocs** |
| **`Poly256Types_2048Set`** (>2 MB live set, L1i+L1d+L2 thrash) | Marshal | **3,844 ns** (1 alloc) | 10,544 ns (1 alloc) | **Fork 2.74× faster** |
| **`Poly256Types_2048Set`** | Unmarshal | **11,240 ns** (**11 allocs**) | 16,887 ns (33 allocs) | **Fork 1.50× faster · 3.0× fewer allocs** |
| **`Proto2Wide128`** (128 `*T` pointer fields) | Marshal | **4,957 ns** (**0 allocs**) | **3,694 ns** (1 alloc) | `vt` 1.34× faster · **Fork `0 allocs/op`** |
| **`Proto2Wide128`** | Unmarshal | 20,089 ns (**26 allocs**) | **18,307 ns** (79 allocs) | ~9% within codegen · **3.0× fewer allocs** |

---

### Part 3: L1i Cache-Thrashing Scaling (`benchmarks/icache`, `N = 1..512`, `-cpu=1`)

#### Compiled `.text` Footprint (`go tool nm -size` on `aarch64`)

| Implementation | Hot `.text` Size (512 types) | Scaling with `N` | Fits in 48 KiB L1i? |
|---|---:|---|---|
| **`vtprotobuf` Marshal + Size** | **2,184.0 KiB** (~4.3 KiB / type) | `O(N)` linear | Exceeds L1i at **N ≈ 12**, exceeds 1 MiB L2 at **N ≈ 240** |
| **`vtprotobuf` Unmarshal** | **3,064.0 KiB** (~6.0 KiB / type) | `O(N)` linear | Exceeds L1i at **N ≈ 8**, exceeds 1 MiB L2 at **N ≈ 170** |
| **`vtprotobuf` Combined** | **5,248.0 KiB (5.1 MiB)** | `O(N)` linear | 7.0 MB generated `.go` source |
| **`hyperpb` TDP VM + thunks** | **208.4 KiB** | **`O(1)` constant** | Fits in 1 MiB L2 regardless of `N` (Unmarshal-only) |
| **This Fork Hot Marshal (`marshalBackward`+`OnePass`)** | **17.0 KiB** | **`O(1)` constant** | **Always (~35% of 48 KiB L1i, 128× smaller than `vt` Marshal)** |
| **This Fork Hot Unmarshal (`unmarshalPointerFast`)** | **27.4 KiB** *(105.5 KiB w/ cold helpers)* | **`O(1)` constant** | **Always (~57% of 48 KiB L1i, 112× smaller than `vt` Unmarshal)** |

#### Marshal Latency Across Working Set Size (`ns/op`, `-cpu=1`)

| Working Set (`N` types) | `vtprotobuf` `.text` | Stock `v1.36.12` | **This Fork (208 B, 1 alloc)** | `vtprotobuf` (208 B, 1 alloc) | This Fork vs `vtprotobuf` |
|---:|---:|---:|---:|---:|---|
| **1** | 4.3 KiB | 6,112 ns | **1,230 ns** | 1,663 ns | **Fork 1.35× faster** |
| **8** | 34.1 KiB | — | **1,282 ns** | 1,849 ns | **Fork 1.44× faster** |
| **16** | 68.3 KiB *(> L1i)* | — | **1,317 ns** | 2,135 ns | **Fork 1.62× faster** |
| **32** | 136.5 KiB | 6,515 ns | **1,402 ns** | 2,220 ns | **Fork 1.58× faster** |
| **64** | 273.0 KiB | — | **1,449 ns** | 2,509 ns | **Fork 1.73× faster** |
| **128** | 546.0 KiB | 7,341 ns | **1,535 ns** | 3,564 ns | **Fork 2.32× faster** |
| **256** | 1,092 KiB *(> L2)* | — | **1,666 ns** | 6,416 ns | **Fork 3.85× faster** |
| **512** | 2,184 KiB | 8,976 ns | **3,098 ns** | 7,133 ns | **Fork 2.30× faster** |

#### Unmarshal Latency Across Working Set Size (`ns/op`, `-cpu=1`)

| Working Set (`N` types) | `vtprotobuf` `.text` | Stock `v1.36.12` | **This Fork (3 allocs, 764 B)** | `vtprotobuf` (19 allocs, 816 B) | `hyperpb` Default (5 allocs, Read-Only) | `hyperpb-arena` (0 allocs, Read-Only) | This Fork vs `vtprotobuf` |
|---:|---:|---:|---:|---:|---:|---:|---|
| **1** | 6.0 KiB | 9,540 ns | **3,750 ns** | 4,579 ns | 6,270 ns | **1,397 ns** | **Fork 1.22× faster** *(1.67× vs hyperpb)* |
| **8** | 47.9 KiB | — | **3,871 ns** | 4,858 ns | 6,308 ns | **1,393 ns** | **Fork 1.25× faster** |
| **16** | 95.8 KiB *(> L1i)* | — | **3,841 ns** | 6,641 ns | 6,499 ns | **1,398 ns** | **Fork 1.73× faster** |
| **32** | 191.5 KiB | 9,917 ns | **3,941 ns** | 5,599 ns | 6,476 ns | **1,486 ns** | **Fork 1.42× faster** |
| **64** | 383.0 KiB | — | **4,100 ns** | 6,394 ns | 6,432 ns | **1,460 ns** | **Fork 1.56× faster** |
| **128** | 766.0 KiB | 11,427 ns | **4,715 ns** | 8,210 ns | 6,773 ns | **1,527 ns** | **Fork 1.74× faster** |
| **256** | 1,532 KiB *(> L2)* | — | **4,680 ns** | 9,610 ns | 7,076 ns | **1,591 ns** | **Fork 2.05× faster** |
| **512** | 3,064 KiB | 12,702 ns | **5,177 ns** | 10,393 ns | 7,311 ns | **1,990 ns** | **Fork 2.01× faster** *(1.41× vs hyperpb)* |

---

## Reproducing

### Run the full `protobuf-go` test & safety suite
```bash
go test ./proto/... ./internal/... ./encoding/... ./reflect/... ./types/... ./testing/...
go test -race ./proto ./internal/impl ./internal/race_test/...
go test -gcflags=all=-d=checkptr ./proto ./internal/impl
```

### Run the real-world CNCF & L1 cache-thrashing benchmark suite
```bash
cd benchmarks/realworld
go run ./cmd/genl1thrash
go test -tags=vtprotobuf -bench=. -benchmem -benchtime=300ms -cpu=1 -run=^$
```

### Run the 512-type `icache` scaling benchmark
```bash
cd benchmarks/icache
go run ./cmd/genproto
go test -bench=. -benchmem -benchtime=300ms -cpu=1 -run=^$
```
*(Requires `protoc`, `protoc-gen-go`, and `protoc-gen-go-vtproto` on `PATH` or in `$(go env GOPATH)/bin`.)*
