# Production Readiness Guide (`tillknuesting/protobuf-go`)

This document describes how to adopt `tillknuesting/protobuf-go` safely in production, what safety and memory invariants it enforces, how it is tested against upstream `google.golang.org/protobuf`, and how to roll back instantaneously.

---

## 1. Drop-In Usage & Instant Rollback

Because this repository preserves the upstream module path (`module google.golang.org/protobuf`), **zero code changes, zero import changes, and zero `.pb.go` regeneration** are required. Every direct and transitive dependency in your binary (`google.golang.org/grpc`, `cel-go`, OpenTelemetry, Envoy xDS, etcd, Prometheus, etc.) uses the fast runtime automatically.

### Enable (1 line in `go.mod`)

```go
replace google.golang.org/protobuf => github.com/tillknuesting/protobuf-go master
```

Then run:

```bash
go mod tidy
```

### Rollback (1 line)

Delete the `replace` line from `go.mod` and run `go mod tidy`. Because wire encodings and generated types are 100% identical to upstream `google.golang.org/protobuf`, rolling forward or back requires no schema, storage, or RPC changes.

### Runtime Escape Hatches

- Building with `-tags=purego` disables `unsafe` pointer/SwissTable optimizations while keeping pure-Go coders.
- Building with `-tags=protoreflect` disables the table-driven fast path completely and routes every `Marshal`/`Unmarshal` call through the pure `protoreflect` reference implementation.

---

## 2. Upstream Base & Diff Surface

| Property | Value |
|---|---|
| Upstream repository | `github.com/protocolbuffers/protobuf-go` |
| Upstream base commit | `f85d9fd5` (`v1.37.0-rc.1.devel`, synced with `protocolbuffers:master`) |
| Minimum Go version | Go `1.26` (matches upstream `go.mod`) |
| Production files modified | 5 new internal files (`codec_fast.go`, `codec_map_fast.go`, `swiss_map_fast.go`, `swiss_map_other.go`, `utf8_fast.go`) + minimal hooks in `internal/impl` & `proto` |
| Public API changes | **None** (all internal flags live under `internal/flags`) |

Standard Proto2, Proto3, and Editions features—including `oneof`s, Proto2/`optional` `*T` pointers, `map<string, *Message>`, scalar maps, packed/unpacked slices, `API_OPAQUE`, and `[lazy=true]`—execute natively in the FastVM. Rare/legacy features (`MessageSet`, extensions, groups, custom `protoreflect` types, `dynamicpb`) automatically fall back to the unmodified upstream coder paths.

---

## 3. Memory, GC, and Buffer-Ownership Guarantees

| Concern | Guarantee |
|---|---|
| **Input wire-buffer aliasing (`Unmarshal`)** | **Never aliases `in.Buf` by default.** Callers may reuse, pool, or mutate the input slice immediately after `proto.Unmarshal` returns (safe with gRPC pooled buffers and `sync.Pool`). Multi-string messages `≤ 2 KiB` copy into 8-byte-aligned `noscan` `wireClonePool` slices (`cap == len`); `2..8 KiB` messages allocate a right-sized unzeroed copy (`makeslicecopy`). Opt-in `UnmarshalAliasStringsAndBytes` uses 3-index slicing (`s[:n:n]`) on `[]byte` fields so caller `append()` cannot overwrite the wire buffer. |
| **Worst-case slab retention (`decodeArena`)** | `decodeArena` is stack-allocated per `Unmarshal` call (**0 heap escapes**) and **never pooled across calls**. Every backing slab is a normal GC-managed object with strict upper bounds: **≤ 8 KiB** for submessage struct slabs and `bytesSlab` (`noscan` `[]byte` & packed numeric slices), **≤ 4 KiB** for `stringSlab`, **≤ 2.5 KiB** for 8-map `swissMapSlab` batches, and **≤ 512 B** for `[]string`/`[]*T`/pointer-slot slabs. Retaining one field out of a multi-MB message can pin at most 8 KiB. |
| **Slice & TSAN `-race` isolation** | All slab-backed slices (`[]byte`, packed numeric slices, `[]string`, `[]*T`, `wireClonePool`, `marshalSlabPool`) are returned with `cap == len` (3-index slicing / `unsafe.Slice`) so `append()` always reallocates, and all shared `noscan` byte slab splits are rounded to **8-byte boundaries** so concurrent mutations on distinct slices never share a ThreadSanitizer (`-race`) 8-byte shadow word. |
| **Go 1.26–1.27 SwissTable self-verification (`swiss_map_fast.go`)** | Gated by `//go:build go1.26 && !go1.28 && !purego && !protoreflect` and empirically verified at package `init()` against live Go runtime maps (testing `used`, `dirPtr`, `dirLen`, `globalDepth`/`globalShift`, `clearSeq`, 1..20-entry `growToTable`, `delete`, and `clear`). If any layout check ever differs under a custom runtime experiment, fast map modes stay `0` and fall back to native Go `make(map)` / `range`. |
| **Lazy/Opaque submessage buffer pinning** | `unmarshalLazyFastMessageSlice` checks `cap(b) <= 4096` (not only `len(b)`) before string aliasing, ensuring a small lazy field inside a large parent wire buffer never pins the parent buffer. |
| **Marshal output sizing (`wireSizeHint` & `marshalSlabPool`)** | Messages `≤ 512 B` and `> 2,304 B` (up to `256 KiB`) allocate a single output slice rounded to Go's exact `mallocgc` size class (`wireSizeHint`) and marshal backwards directly into it; if a payload shrinks below 50% of `hint`, it copies to a right-sized slice and decays `wireSizeHint`. Medium messages (`513..2,304 B`) slice directly (`cap == len`, 8-byte aligned) from bounded **8 KiB** `noscan` `marshalSlabPool` buffers. |

---

## 4. Security, Wire-Spec, and Concurrency Invariants

- **Strict Proto3/Editions UTF-8 validation:** Every string field, `oneof` string, optional `*string`, repeated string, and `map<string, *>` key/value enforces UTF-8 on both `Unmarshal` and `Marshal` (deterministic and non-deterministic). The fused SWAR validator falls back to stdlib `unicode/utf8` on the first non-ASCII byte and is fuzzed across all alignment offsets `0..7`.
- **Hostile-input / DoS resilience:**
  - Recursion depth (`opts.depth <= 0`) is enforced uniformly across nested messages, `oneof` messages, `map<string, *Message>`, scalar maps, and `validateFast` (opaque lazy validation).
  - Tag field numbers are validated against `[protowire.MinValidNumber, protowire.MaxValidNumber]` everywhere, including map-entry tags in lazy alias decoders.
  - Partially populated repeated slices (`opMessageSlice`, `opStringSlice`, `opBytesSlice`, packed varint slices) are rolled back cleanly on decode errors.
  - `marshalBackward`'s `default:` branch fails closed (`errFallbackTwoPass`) so an unclassified opcode can never silently drop a field.
- **Concurrency safety:**
  - Concurrent `proto.Marshal`, `proto.Size`, and `proto.Unmarshal`—including concurrent in-place mutation of returned `Marshal` buffers and decoded arena maps/slices/bytes (`ConcurrentSlabAndArenaMutationRaceFree`)—pass `go test -race` cleanly.
  - Opaque lazy fields use atomic pointer loads (`AtomicGetPointer`) and pass all upstream `internal/race_test/lazy` tests under `-race`.
- **Endianness & pointer safety:**
  - Bulk packed `double`/`float`/`fixed32`/`fixed64` copies are gated on `isLittleEndian` with portable `binary.LittleEndian` fallbacks on big-endian architectures (`s390x`, `ppc64`).
  - All `unsafe` pointer conversions (including `swiss_map_fast.go` and `bytesSlab` numeric slices) pass `go test -gcflags=all=-d=checkptr ./...`.

---

## 5. Verification Matrix

All checks below run automatically in [`.github/workflows/ci.yml`](./.github/workflows/ci.yml) on both `x86_64` (`ubuntu-latest`) and `arm64` (`ubuntu-24.04-arm`):

| Verification Check | Result |
|---|---|
| `go vet -composites=false -copylocks=false` (all modified packages) | **PASS** |
| `go test -count=1 ./...` (entire upstream + fork suite) | **PASS** |
| `go test -tags=protoreflect -count=1 ./...` | **PASS** |
| `go test -tags=purego -count=1 ./...` | **PASS** |
| `go test -gcflags=all=-d=checkptr -count=1 ./...` (full repo pointer checker) | **PASS** |
| `go test -race -count=1 ./...` (incl. `internal/race_test/lazy` & concurrent slab/arena mutation) | **PASS** |
| 10-target cross-compile (`linux/{amd64,arm64,386,arm,s390x,ppc64,riscv64}`, `js/wasm`, `darwin/arm64`, `windows/amd64` + 32-bit/BE test builds) | **10 / 10 PASS** |
| Single-message benchmark suite (`golang-protobuf-json`) | **10 / 10 wins vs `vtprotobuf` · 5 / 5 vs default `hyperpb`** |
| Real-world CNCF & L1-thrashing suites ([`benchmarks/realworld`](./benchmarks/realworld/README.md), [`benchmarks/icache`](./benchmarks/icache/README.md)) | **Up to 3.85× Marshal & 2.05× Unmarshal vs `vtprotobuf` (up to 38× fewer allocs)** |
| Differential fuzzing (10 targets across `internal/impl` & `proto` vs upstream eager & `dynamicpb`) | **1,200,000+ execs · 0 failures** |

---

## 6. Operational Notes & Maintenance

- **Upstream security & bug fixes:** This is an independent community performance fork. Monitor [`protocolbuffers/protobuf-go` releases](https://github.com/protocolbuffers/protobuf-go/releases) and sync/rebase when upstream ships security advisories or new edition features.
- **Re-running fuzzers locally:**
  ```bash
  go test -fuzz=^FuzzFastVMVsUpstreamEager$ -fuzztime=60s ./internal/impl
  go test -fuzz=^FuzzFastBackwardAllTypesAndOneofs$ -fuzztime=60s ./internal/impl
  go test -fuzz=^FuzzFastVMProto3Open$ -fuzztime=60s ./proto
  go test -fuzz=^FuzzFastVMProto2Open$ -fuzztime=60s ./proto
  ```
