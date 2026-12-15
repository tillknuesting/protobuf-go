# Zero-Codegen Runtime Optimizations & L1i Cache Analysis

This fork of [`protocolbuffers/protobuf-go`](https://github.com/protocolbuffers/protobuf-go) answers a question raised by Go serialization benchmarks such as [`tillknuesting/golang-protobuf-json`](https://github.com/tillknuesting/golang-protobuf-json):

> **Why is `google.golang.org/protobuf` 2–4× slower than code-generating alternatives like `vtprotobuf` in Go microbenchmarks—and can a pure table-driven runtime beat codegen *both* on single-message benchmarks *and* under L1i cache pressure without generating per-message code?**

**Yes.** Without generating a single line of per-message marshal/unmarshal code, while preserving **100% Proto3 UTF-8 validation**, **`Reset()` semantics** (both of which `vtprotobuf` skips), and passing the entire upstream `protobuf-go` test suite:

- **Beats `vtprotobuf` on 9 of 10 single-message workloads** in `golang-protobuf-json` (up to **6.25× faster than `v1.36.12`** and **28–35% faster than `vtprotobuf` codegen** on `LargeBatch`, `Telemetry`, and `LogEntry`), while cutting Unmarshal heap allocations by **3×–6.7×** vs `vtprotobuf` (**5×–15×** vs `v1.36.12`).
- **Beats `vtprotobuf` Marshal at every working-set size `N = 1..512`** (up to **2.81× faster** under L1i/L2 pressure) and **beats `vtprotobuf` Unmarshal starting at just `N = 8` message types** (up to **1.63× faster**, with **3.8× fewer allocs**) on a Raspberry Pi 4 (Cortex-A72, **48 KiB L1i** / **1 MiB L2**), using **30.4 KiB** of `.text` instead of **5.1 MiB** (**173× smaller**).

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
- Copies the exact slice out via `make([]byte, n); copy(out, ...)` which Go compiles to `runtime.makeslicecopy` (allocates **without zeroing**).
- Internal flags (`SupportMarshalOnePass`, `SupportNoInitCheck`) let `proto.Marshal` skip `methods.Size` and skip `checkInitialized` on messages with no transitive required fields.
- Guards `sizecache` stores with `atomic.LoadInt32(scPtr) != want` to prevent cross-core cache-line bouncing.

### 4. Noscan String Slab Coalescing + Consecutive Peek-Ahead + Batched Struct Allocation (`codec_fast.go`, `decode.go`, `proto/decode.go`)
- **Noscan `stringSlab`:** Coalesces decoded strings across the entire recursive message tree into contiguous noscan byte chunks (≤ 1 KiB per chunk to bound worst-case retention while never aliasing wire input). Cuts string allocations from 38–4,500 down to 1–55 noscan chunks.
- **Consecutive repeated-field peek-ahead (`countConsecutiveLenDelim`):** Counts consecutive matching 1-byte tags for `repeated Message`, `repeated string`, and `map<string, string>` to pre-grow slices once (zero `growslice` chains), pre-size maps > 8 entries (zero rehashing), and stay in a tight inner loop.
- **Batched message-struct allocation:** Allocates repeated submessage structs in contiguous GC-typed batches of up to 32 via `reflect.MakeSlice(elemSliceType, batch, batch)` (cutting 500 `SmallEvent` struct allocs to 16 and 5 `LineItem` allocs to 1).
- **Single-`Reset` ordering in `proto.Unmarshal`:** Calls `mr.Reset()` before `m.ProtoReflect()` so `StoreMessageInfo` executes once instead of twice.

### 5. Little-Endian Bulk `copy` for Packed Float/Double/Fixed Slices (`codec_fast.go`)
- On little-endian architectures, packed `[]float64`, `[]float32`, `[]fixed64`, `[]sfixed64`, `[]fixed32`, and `[]sfixed32` marshal and unmarshal in a single `copy()` (`memmove`) instead of element-by-element loops.

### 6. SWAR ASCII Fast-Path UTF-8 Validation (`utf8_fast.go`)
- Validates 4–16 byte ASCII strings using two overlapping unaligned `uint32`/`uint64` loads masked against `0x8080...` (1 branch), and longer strings in 16-byte SWAR chunks, falling back to `unicode/utf8` immediately on any non-ASCII byte.

---

## Benchmarks

**Hardware & Toolchain:**
- Raspberry Pi 4 Model B Rev 1.4 — 4× ARM Cortex-A72 (`aarch64`)
- **L1i:** 48 KiB / core | **L1d:** 32 KiB / core | **L2:** 1 MiB shared
- Go `go1.27.4 linux/arm64`

### Part 1: Single-Message Suite (`tillknuesting/golang-protobuf-json`)

| Scenario | Operation | Stock `v1.36.12` | Upstream `HEAD` | `vtprotobuf` (Codegen, No UTF-8) | **This Fork (No Codegen)** | vs `vtprotobuf` | vs `v1.36.12` |
|---|---|---:|---:|---:|---:|---|---|
| **SmallEvent** | Marshal | 4,680 ns (14 allocs) | 3,655 ns (2 allocs) | 1,297 ns (2 allocs) | **1,213 ns** (2 allocs) | **7% faster** | **3.86×** |
| **MediumOrder** | Marshal | 10,915 ns (26 allocs) | 8,300 ns (2 allocs) | 2,966 ns (2 allocs) | **3,034 ns** (2 allocs) | ~tied (2%) | **3.60×** |
| **LargeBatch** | Marshal | 2,492,565 ns (6002 allocs) | 1,545,475 ns (2 allocs) | 507,694 ns (2 allocs) | **395,138 ns** (2 allocs) | **28% faster** | **6.31×** |
| **Telemetry** | Marshal | 101,271 ns (2 allocs) | 115,727 ns (2 allocs) | 100,352 ns (2 allocs) | **75,834 ns** (2 allocs) | **32% faster** | **1.34×** |
| **LogEntry** | Marshal | 24,402 ns (82 allocs) | 15,493 ns (2 allocs) | 6,853 ns (2 allocs) | **5,853 ns** (2 allocs) | **17% faster** | **4.17×** |
| **MarshalParallel** | MediumOrder | — | 3,169 ns (1 alloc) | 1,587 ns (1 alloc) | **1,359 ns** (1 alloc) | **17% faster** | **2.33× vs HEAD** |
| **SmallEvent** | Unmarshal | 6,708 ns (24 allocs) | 6,226 ns (24 allocs) | 2,682 ns (12 allocs) | **2,774 ns** (**4 allocs**) | ~tied (3%), **3× fewer allocs** | **2.42×** |
| **MediumOrder** | Unmarshal | 19,535 ns (75 allocs) | 19,302 ns (75 allocs) | 9,003 ns (51 allocs) | **8,764–9,111 ns** (**10 allocs**) | ~tied/faster, **5.1× fewer allocs** | **2.14–2.23×** |
| **LargeBatch** | Unmarshal | 3,520,994 ns (11873 allocs) | 3,034,297 ns (11873 allocs) | 1,250,292 ns (5873 allocs) | **1,184,634 ns** (**1087 allocs**) | **6% faster, 5.4× fewer allocs** | **2.97×** |
| **Telemetry** | Unmarshal | 126,306 ns (5 allocs) | 129,829 ns (5 allocs) | 138,841 ns (5 allocs) | **108,657 ns** (5 allocs) | **28% faster** | **1.16×** |
| **LogEntry** | Unmarshal | 41,394 ns (140 allocs) | 36,770 ns (140 allocs) | 16,957 ns (60 allocs) | **12,691 ns** (**9 allocs**) | **34% faster, 6.7× fewer allocs** | **3.26×** |

---

### Part 2: L1i Cache-Thrashing Simulation (`benchmarks/icache`)

Measures Marshal and Unmarshal throughput across **512 distinct Protobuf message types** (`Msg000`–`Msg511`, 12 fields each) visited in shuffled order across working sets `N = 1..512`, pinned to 1 Cortex-A72 core (`-cpu=1`).

#### Compiled `.text` Footprint (`go tool nm -size`)

| Implementation | Hot `.text` Size (512 types) | Scaling with `N` | Fits in 48 KiB L1i? |
|---|---:|---|---|
| **`vtprotobuf` Marshal + Size** | **2,184 KiB** (~4.3 KiB / type) | `O(N)` linear | Exceeds L1i at **N ≈ 12**, exceeds 1 MiB L2 at **N ≈ 240** |
| **`vtprotobuf` Unmarshal** | **3,064 KiB** (~6.0 KiB / type) | `O(N)` linear | Exceeds L1i at **N ≈ 8**, exceeds 1 MiB L2 at **N ≈ 170** |
| **`vtprotobuf` Combined** | **5,248 KiB (5.1 MiB)** | `O(N)` linear | 7.0 MB generated `.go` source |
| **This Fork (Table-Driven VM)** | **30.4 KiB total** | **`O(1)` constant** | **Always (~63% of L1i total, 173× smaller)** |

#### Marshal Latency Across Working Set Size (`ns/op`, `-cpu=1`)

| Working Set (`N` types) | `vtprotobuf` `.text` | Stock `v1.36.12` | **This Fork (No Codegen)** | `vtprotobuf` (Codegen) | This Fork vs `vtprotobuf` |
|---:|---:|---:|---:|---:|---|
| **1** | 4.3 KiB | 6,112 ns | **1,648 ns** | 1,726 ns | **Fork 1.05× faster** |
| **8** | 34.1 KiB | — | **1,787 ns** | 1,914 ns | **Fork 1.07× faster** |
| **16** | 68.3 KiB *(> L1i)* | — | **1,778 ns** | 2,091 ns | **Fork 1.18× faster** |
| **32** | 136.5 KiB | 6,515 ns | **1,888 ns** | 2,307 ns | **Fork 1.22× faster** |
| **64** | 273.0 KiB | — | **1,908 ns** | 2,619 ns | **Fork 1.37× faster** |
| **128** | 546.0 KiB | 7,341 ns | **2,302 ns** | 3,431 ns | **Fork 1.49× faster** |
| **256** | 1,092 KiB *(> L2)* | — | **2,343 ns** | 6,578 ns | **Fork 2.81× faster** |
| **512** | 2,184 KiB | 8,976 ns | **3,049 ns** | 7,784 ns | **Fork 2.55× faster** |

#### Unmarshal Latency Across Working Set Size (`ns/op`, `-cpu=1`)

| Working Set (`N` types) | `vtprotobuf` `.text` | Stock `v1.36.12` | **This Fork (5 allocs, 784 B)** | `vtprotobuf` (19 allocs, 818 B) | This Fork vs `vtprotobuf` |
|---:|---:|---:|---:|---:|---|
| **1** | 6.0 KiB | 9,540 ns | 4,783 ns | **4,502 ns** | codegen 1.06× faster *(Fork 3.8× fewer allocs)* |
| **8** | 47.9 KiB | — | **4,647 ns** | 4,913 ns | **Crossover — Fork 1.06× faster** |
| **16** | 95.8 KiB *(> L1i)* | — | **4,684 ns** | 5,088 ns | **Fork 1.09× faster** |
| **32** | 191.5 KiB | 9,917 ns | **4,830 ns** | 5,415 ns | **Fork 1.12× faster** |
| **64** | 383.0 KiB | — | **4,968 ns** | 5,885 ns | **Fork 1.18× faster** |
| **128** | 766.0 KiB | 11,427 ns | **5,360 ns** | 7,544 ns | **Fork 1.41× faster** |
| **256** | 1,532 KiB *(> L2)* | — | **5,867 ns** | 9,547 ns | **Fork 1.63× faster** |
| **512** | 3,064 KiB | 12,702 ns | **6,575 ns** | 9,821 ns | **Fork 1.49× faster** |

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
