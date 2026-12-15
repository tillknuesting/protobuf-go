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

---

## Benchmarks

**Hardware & Toolchain:**
- Raspberry Pi 4 Model B Rev 1.4 — 4× ARM Cortex-A72 (`aarch64`)
- **L1i:** 48 KiB / core | **L1d:** 32 KiB / core | **L2:** 1 MiB shared
- Go `go1.27.4 linux/arm64`

### Part 1: Single-Message Suite (`tillknuesting/golang-protobuf-json`)

| Scenario | Operation | Stock `v1.36.12` | Upstream `HEAD` | `vtprotobuf` (Codegen, No UTF-8) | **This Fork (No Codegen)** | vs `vtprotobuf` | vs `v1.36.12` |
|---|---|---:|---:|---:|---:|---|---|
| **SmallEvent** | Marshal | 4,680 ns (14 allocs) | 3,655 ns (2 allocs) | 1,275 ns (2 allocs) | **1,016 ns** (2 allocs) | **25.5% faster** | **4.61×** |
| **MediumOrder** | Marshal | 10,915 ns (26 allocs) | 8,300 ns (2 allocs) | 2,890 ns (2 allocs) | **2,659 ns** (2 allocs) | **8.7% faster** | **4.10×** |
| **LargeBatch** | Marshal | 2,492,565 ns (6002 allocs) | 1,545,475 ns (2 allocs) | 513,052 ns (2 allocs) | **372,762 ns** (2 allocs) | **37.6% faster** | **6.69×** |
| **Telemetry** | Marshal | 101,271 ns (2 allocs) | 115,727 ns (2 allocs) | 100,238 ns (2 allocs) | **65,444 ns** (2 allocs) | **53.2% faster** | **1.55×** |
| **LogEntry** | Marshal | 24,402 ns (82 allocs) | 15,493 ns (2 allocs) | 7,064 ns (2 allocs) | **5,521 ns** (2 allocs) | **28.0% faster** | **4.42×** |
| **MarshalParallel** | MediumOrder | — | 3,169 ns (1 alloc) | 1,630 ns (1 alloc) | **1,455 ns** (1 alloc) | **12.0% faster** | **2.18× vs HEAD** |
| **SmallEvent** | Unmarshal | 6,708 ns (24 allocs) | 6,226 ns (24 allocs) | 2,609 ns (12 allocs) | **2,753 ns** (**4 allocs**) | ~tied (5%), **3× fewer allocs** | **2.44×** |
| **MediumOrder** | Unmarshal | 19,535 ns (75 allocs) | 19,302 ns (75 allocs) | 8,899 ns (51 allocs) | **8,407 ns** (**10 allocs**) | **5.9% faster, 5.1× fewer allocs** | **2.32×** |
| **LargeBatch** | Unmarshal | 3,520,994 ns (11873 allocs) | 3,034,297 ns (11873 allocs) | 1,252,808 ns (5873 allocs) | **1,154,984 ns** (**1087 allocs**) | **8.5% faster, 5.4× fewer allocs** | **3.05×** |
| **Telemetry** | Unmarshal | 126,306 ns (5 allocs) | 129,829 ns (5 allocs) | 136,406 ns (5 allocs) | **107,537 ns** (5 allocs) | **26.8% faster** | **1.17×** |
| **LogEntry** | Unmarshal | 41,394 ns (140 allocs) | 36,770 ns (140 allocs) | 17,422 ns (60 allocs) | **11,169 ns** (**7 allocs**) | **56.0% faster, 8.6× fewer allocs** | **3.71×** |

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
