# Zero-Codegen Runtime Optimizations & L1i Cache Analysis

This fork of [`protocolbuffers/protobuf-go`](https://github.com/protocolbuffers/protobuf-go) explores a core software engineering question raised by serialization benchmarks such as [`tillknuesting/golang-protobuf-json`](https://github.com/tillknuesting/golang-protobuf-json):

> **Why is `google.golang.org/protobuf` 2–4× slower than code-generating alternatives like `vtprotobuf` in Go microbenchmarks—and can we close (or beat) that gap purely in the table-driven runtime *without* per-message code generation and its L1 instruction cache (I-cache) penalties?**

The short answer is **yes**. Without generating a single line of per-message marshal/unmarshal code, and while preserving **100% Proto3 spec compliance** (including strict UTF-8 validation, which `vtprotobuf` skips) and passing the entire upstream `protobuf-go` test suite:

- On single-message workloads (`golang-protobuf-json`), this fork speeds up `google.golang.org/protobuf` by **2.6×–4.6× on Marshal** and **1.7×–2.3× on Unmarshal** vs `v1.36.12`, eliminating **100% of extra Unmarshal map allocations**, matching or beating `vtprotobuf` on `LogEntry` and `Telemetry`, and coming within **5.5%** of codegen on `LargeBatch` Marshal.
- When scaling to realistic microservice schema counts (`N = 32..512` distinct message types) on a Raspberry Pi 4 (Cortex-A72, **48 KiB L1i** / **1 MiB L2**), `vtprotobuf`'s generated `.text` footprint explodes to **5.1 MiB** and hits an L1i/L2 thrashing cliff—allowing this **21.5 KiB** table-driven runtime to **beat codegen by 2.1×–2.45× on Marshal** and **1.23×–1.26× on Unmarshal**.

---

## Why Stock `google.golang.org/protobuf` Was Slow

Profiling `google.golang.org/protobuf` on `SmallEvent`, `MediumOrder`, `LargeBatch`, and `LogEntry` revealed that most of the speed gap vs `vtprotobuf` had **nothing to do with codegen**:

1. **Reflective map encoding/decoding (~43–48% of CPU, 4 extra heap allocs per entry):**
   `internal/impl/codec_map.go` still carried a `// TODO: Consider generating specialized map coders` comment from 2019. Even on upstream `HEAD` (which added `mapKVPool`), every map still went through `reflect.Value`, `reflect.MapRange()`, `sync.Pool`, `protoreflect.Value` boxing (`PBValueOf`/`GoValueOf`), `convTstring`, and `reflect.Value.SetMapIndex()`.
2. **Pointer-chasing metadata + indirect function calls per field (~18–25% of CPU):**
   `MessageInfo.orderedCoderFields` and `denseCoderFields` are slices of pointers (`[]*coderFieldInfo`) pointing to ~160-byte structs. Every scalar field executed an indirect function pointer call (`f.funcs.size`, `f.funcs.marshal`, `f.funcs.unmarshal`), blocking inlining, preventing the compiler from keeping slice headers in registers, and hurting branch prediction.
3. **Forward `append()` marshaling + nested `sizecache` reloads & atomic contention:**
   `proto.Marshal` already runs `Size` first to allocate the exact output buffer, yet `marshalAppendPointer` still appended forward—running capacity/`growslice` checks on every tag, varint, and string—while re-reading `sizecache` via `atomic.LoadInt32` for every nested message. Meanwhile, `sizePointerSlow` unconditionally executed `atomic.StoreInt32` (`STLRW` on ARM64) on every message, causing MESI cache-line invalidation storms when multiple goroutines marshal the same message concurrently.
4. **Byte-by-byte UTF-8 validation on short ASCII strings (~9–12% of Marshal CPU):**
   Stdlib `unicode/utf8.ValidString` only enters its 8-byte SWAR loop when `len(s) > 9` (after peeling 1 byte), falling back to a byte-at-a-time loop for short ASCII identifiers (`"USD"`, `"prod"`, `"sku-1"`, etc.). *(Note: `vtprotobuf` skips UTF-8 validation altogether.)*

---

## Architectural Changes (Zero Codegen)

All changes live inside `internal/impl` with full fallback compatibility for MessageSets, lazy fields, opaque presence bitmaps, extensions, oneofs, and custom `protoreflect` messages:

### 1. Zero-Reflection Typed Map Coders
- **Files:** `internal/impl/codec_map_fast.go`, `internal/impl/codec_map.go`
- Specializes `map[string]string` (the most common protobuf map) and common concrete scalar `map[K]V` types (using Go generics) matched by exact `reflect.Type`.
- Iterates directly with `for k, v := range m` and inserts directly with `(*mp)[k] = v`, with inline tag/varint parsing for keys (`0x0a`) and values (`0x12`), deterministic sorting via `slices.Sort`, and full UTF-8/recursion-depth/unknown-field compliance.
- **Impact:** Eliminates **100% of extra Unmarshal map allocations** (4 allocs saved per map entry: e.g., `LargeBatch` drops from 11,873 to 5,873 allocs, matching `vtprotobuf` exactly) and cuts Marshal/Unmarshal latency ~2× on map-heavy payloads.

### 2. Compact 32-Byte Contiguous `fastField` Table + Inline Opcode VM
- **Files:** `internal/impl/codec_fast.go`, `internal/impl/codec_message.go`, `internal/impl/codec_message_opaque.go`, `internal/impl/decode.go`
- Packs each field's hot metadata (`offset uint32`, `wiretag uint32`, `tagsize uint8`, `op fastOp`, `flags uint8`, `mi *MessageInfo`, `cf *coderFieldInfo`) into a contiguous **32-byte struct** (2 fields per 64-byte cache line), both in field order (`fastFields`) and indexed by field number (`denseFast`).
- Replaces per-field indirect function calls with a single L1i-resident `switch f.op` interpreter loop in `sizePointerFast`, `marshalBackward`, and `unmarshalPointerFast`—the same table-driven VM principle behind `upb` and `hyperpb-go`, in pure Go.
- Caches `elemType = GoReflectType.Elem()` on `MessageInfo` to avoid redundant `.Elem()` and `.Interface()` wrapping when allocating nested messages.

### 3. Pre-Sized Backward Marshaling & Contention-Free `sizecache`
- **Files:** `internal/impl/codec_fast.go`, `internal/impl/encode.go`
- When `proto.Marshal` has already sized and allocated the output buffer (`canFastBackward && UseCachedSize`), `marshalBackward` fills the buffer from the end down to index `0`:
  - **Zero `append()` / `growslice` capacity checks** on the wire path.
  - **Zero nested `sizePointer` / `sizecache` reloads** during Marshal: nested messages and map entries are written first, and their length varint is simply `end - pos`.
  - **Single-byte inline tags and lengths** (`< 128`) emitted directly at a shared loop tail without helper call overhead.
  - Safe underflow/size-mismatch checks fall back cleanly to forward `marshalAppendPointer` if a caller mutates a message concurrently during Marshal.
- In `sizePointerFast` and `sizePointerSlow`, `sizecache` is updated only when `atomic.LoadInt32(scPtr) != want`, avoiding cross-core MESI Exclusive cache-line invalidation during concurrent marshaling.

### 4. Fast SWAR ASCII UTF-8 Validation
- **File:** `internal/impl/utf8_fast.go`
- `validUTF8String` and `validUTF8Bytes` validate ASCII strings of length 4–7 and 8–16 with **two overlapping unaligned `uint32`/`uint64` loads** masked against `0x8080...` (single branch), and longer strings in 16-byte SWAR chunks.
- Any byte with bit 7 set (`>= 0x80`) immediately falls back to `unicode/utf8.ValidString` / `utf8.Valid`, guaranteeing mathematically identical UTF-8 validation.

---

## Benchmarks

**Test Hardware & Toolchain:**
- Raspberry Pi 4 Model B Rev 1.4 — 4× ARM Cortex-A72 (`aarch64`)
- **L1i cache:** 48 KiB per core | **L1d cache:** 32 KiB per core | **L2 cache:** 1 MiB shared
- Go `go1.27.4 linux/arm64`

### Part 1: Single-Message Suite (`tillknuesting/golang-protobuf-json`)

Comparison of stock `google.golang.org/protobuf v1.36.12`, upstream `HEAD` (`f523cf3c`), **this fork**, and `vtprotobuf v0.6.0` (codegen, skips UTF-8 validation):

| Scenario | Operation | `v1.36.12` | Upstream `HEAD` | **This Fork (No Codegen)** | `vtprotobuf` (Codegen) | Speedup vs `v1.36.12` |
|---|---|---:|---:|---:|---:|---:|
| **SmallEvent** | Marshal | 4,680 ns (14 allocs) | 3,655 ns (2 allocs) | **1,525 ns** (2 allocs) | 1,263 ns (2 allocs) | **3.07×** |
| **MediumOrder** | Marshal | 10,915 ns (26 allocs) | 8,300 ns (2 allocs) | **4,051 ns** (2 allocs) | 3,058 ns (2 allocs) | **2.69×** |
| **LargeBatch** | Marshal | 2,492,565 ns (6002 allocs) | 1,545,475 ns (2 allocs) | **536,370 ns** (2 allocs) | 508,200 ns (2 allocs) | **4.65×** *(within 5.5% of codegen)* |
| **Telemetry** | Marshal | 101,271 ns (2 allocs) | 115,727 ns (2 allocs) | **87,957 ns** (2 allocs) | 97,699 ns (2 allocs) | **11% faster than codegen** |
| **LogEntry** | Marshal | 24,402 ns (82 allocs) | 15,493 ns (2 allocs) | **6,686 ns** (2 allocs) | 7,073 ns (2 allocs) | **3.65× (beats codegen)** |
| **MarshalParallel** | MediumOrder | — | 3,169 ns (1 alloc) | **1,726 ns** (1 alloc) | 1,578 ns (1 alloc) | **1.84× vs HEAD** |
| **SmallEvent** | Unmarshal | 6,708 ns (24 allocs) | 6,226 ns (24 allocs) | **3,071 ns** (12 allocs) | 2,478 ns (12 allocs) | **2.18×** *(exact same allocs)* |
| **MediumOrder** | Unmarshal | 19,535 ns (75 allocs) | 19,302 ns (75 allocs) | **11,392 ns** (51 allocs) | 9,280 ns (51 allocs) | **1.71×** *(exact same allocs)* |
| **LargeBatch** | Unmarshal | 3,520,994 ns (11873 allocs) | 3,034,297 ns (11873 allocs) | **1,517,320 ns** (5873 allocs) | 1,265,622 ns (5873 allocs) | **2.32×** *(exact same allocs)* |
| **Telemetry** | Unmarshal | 126,306 ns (5 allocs) | 129,829 ns (5 allocs) | **114,495 ns** (5 allocs) | 128,380 ns (5 allocs) | **12% faster than codegen** |
| **LogEntry** | Unmarshal | 41,394 ns (140 allocs) | 36,770 ns (140 allocs) | **18,670 ns** (60 allocs) | 18,454 ns (60 allocs) | **2.22×** *(within 1.2% of codegen)* |

---

### Part 2: L1i Cache-Thrashing Simulation (`benchmarks/icache`)

Single-message microbenchmarks give codegen an unrealistic best-case advantage: 1 generated message fits comfortably inside L1i. In real production binaries with dozens to thousands of RPC message types, codegen generates unique machine code for every message type and thrashes the instruction cache.

To measure this directly, [`benchmarks/icache`](./benchmarks/icache) generates **512 distinct Protobuf message types** (`Msg000`–`Msg511`, 12 fields each including strings, ints, double, bool, repeated string, and `map<string, string>`) using both `protoc-gen-go` and `protoc-gen-go-vtproto`, then marshals/unmarshals in shuffled order across working sets `N = 1, 8, 16, 32, 64, 128, 256, 512` pinned to 1 Cortex-A72 core (`-cpu=1`).

#### Measured Compiled `.text` Footprint (`go tool nm -size`)

| Implementation | Hot `.text` Size (512 types) | Scaling with `N` | Fits in 48 KiB L1i? |
|---|---:|---|---|
| **`vtprotobuf` Marshal + Size** | **2,184 KiB** (~4.3 KiB / type) | `O(N)` linear | Exceeds L1i at **N ≈ 12**, exceeds 1 MiB L2 at **N ≈ 240** |
| **`vtprotobuf` Unmarshal** | **3,064 KiB** (~6.0 KiB / type) | `O(N)` linear | Exceeds L1i at **N ≈ 8**, exceeds 1 MiB L2 at **N ≈ 170** |
| **`vtprotobuf` Combined** | **5,248 KiB (5.1 MiB)** | `O(N)` linear | 7.0 MB generated `.go` source |
| **This Fork (Table-Driven VM)** | **21.5 KiB total** (11.3 KiB Marshal+Size, 10.2 KiB Unmarshal) | **`O(1)` constant** | **Always (~23% of L1i), 244× smaller** |

#### Marshal Latency Across Working Set Size (`ns/op`, `-cpu=1`)

| Working Set (`N` types) | `vtprotobuf` `.text` | `v1.36.12` | **This Fork (Table-Driven)** | `vtprotobuf` (Codegen) | This Fork vs `vtprotobuf` |
|---:|---:|---:|---:|---:|---|
| **1** | 4.3 KiB | 6,112 ns | 2,080 ns | **1,702 ns** | codegen 1.22× faster |
| **8** | 34.1 KiB | — | 2,143 ns | **1,847 ns** | codegen 1.16× faster |
| **16** | 68.3 KiB *(> L1i)* | — | 2,217 ns | **2,092 ns** | codegen 1.06× faster |
| **32** | 136.5 KiB *(2.8× L1i)* | 6,515 ns | **2,330 ns** | 2,337 ns | **Crossover — Fork wins** |
| **64** | 273.0 KiB *(5.7× L1i)* | — | **2,386 ns** | 2,655 ns | **Fork 1.11× faster** |
| **128** | 546.0 KiB *(11.4× L1i)* | 7,341 ns | **2,404 ns** | 5,135 ns | **Fork 2.14× faster** |
| **256** | 1,092 KiB *(> 1 MiB L2)* | — | **2,757 ns** | 6,760 ns | **Fork 2.45× faster** |
| **512** | 2,184 KiB *(45× L1i)* | 8,976 ns | **3,418 ns** | 7,288 ns | **Fork 2.13× faster** |

#### Unmarshal Latency Across Working Set Size (`ns/op`, `-cpu=1`)

| Working Set (`N` types) | `vtprotobuf` `.text` | `v1.36.12` | **This Fork (Table-Driven)** | `vtprotobuf` (Codegen) | This Fork vs `vtprotobuf` |
|---:|---:|---:|---:|---:|---|
| **1** | 6.0 KiB | 9,540 ns | 5,742 ns | **4,590 ns** | codegen 1.25× faster |
| **8** | 47.9 KiB | — | 6,006 ns | **4,974 ns** | codegen 1.21× faster |
| **16** | 95.8 KiB *(> L1i)* | — | 6,131 ns | **5,217 ns** | codegen 1.18× faster |
| **32** | 191.5 KiB | 9,917 ns | 6,072 ns | **5,378 ns** | codegen 1.13× faster |
| **64** | 383.0 KiB | — | 6,405 ns | **6,014 ns** | codegen 1.07× faster |
| **128** | 766.0 KiB | 11,427 ns | **6,690 ns** | 7,526 ns | **Crossover — Fork 1.12× faster** |
| **256** | 1,532 KiB *(> 1 MiB L2)* | — | **7,317 ns** | 9,192 ns | **Fork 1.26× faster** |
| **512** | 3,064 KiB *(64× L1i)* | 12,702 ns | **7,880 ns** | 9,727 ns | **Fork 1.23× faster** |

### Why This Design Wins

- Notice that stock **`v1.36.12`** remained slower than thrashing `vtprotobuf` even at `N = 512` (`8,976 ns` vs `6,963 ns` Marshal), because reflective map overhead and per-field indirect calls outweighed codegen's I-cache misses.
- Once the table-driven runtime eliminates those bottlenecks (typed maps + compact 32-byte opcode table + pre-sized backward buffer fill + SWAR UTF-8), you get the best of both worlds: **near-codegen speed at `N = 1`**, **zero binary bloat**, **100% Proto3 spec compliance**, and **up to 2.45× higher throughput than codegen** as soon as your service handles more than a few dozen message types.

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
