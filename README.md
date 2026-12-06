# fastkeccak

Fast Keccak-256 for Go with platform-specific assembly, and zero allocations on the accelerated paths.

Go's `crypto/sha3` only exposes SHA-3 (domain `0x06`), not Keccak-256 (domain `0x01`).
`x/crypto/sha3.NewLegacyKeccak256()` provides Keccak-256 but uses a pure-Go permutation on all platforms.
This package uses assembly-optimized keccak-f[1600] permutations instead:

- **arm64 (Apple Silicon, and any CPU with the Armv8.2-A SHA3 extensions, FEAT_SHA3):** EOR3/RAX1/XAR/BCAX vector instructions — spelled `VEOR3`/`VRAX1`/`VXAR`/`VBCAX` in the Go assembler — with the block XOR fused into the permutation
- **amd64 (requires BMI1/BMI2, e.g. Intel Haswell or AMD Excavator and newer):** two-round-loop permutation using RORX/ANDN, with the block XOR fused into the permutation
- **Fallback (other platforms, older CPUs, or the `purego` build tag):** delegates to `x/crypto/sha3`, which allocates

On amd64 and non-Darwin arm64 the choice between assembly and fallback is made
at startup from CPU feature detection, so one binary can take different paths
on different hosts. On darwin/arm64 the assembly is assumed rather than probed,
and the `purego` tag or an unsupported GOARCH selects the fallback at build
time.

## Install

```bash
go get github.com/erigontech/fastkeccak
```

## Usage

```go
import keccak "github.com/erigontech/fastkeccak"

// One-shot
digest := keccak.Sum256(data)

// Streaming; the zero value is ready to use
var h keccak.Hasher
h.Write(part1)
h.Write(part2)
sum := h.Sum256()
```

### Many messages at once

```go
// out[i] = Sum256(msgs[i]); out must not overlap any message.
out := make([][32]byte, len(msgs))
keccak.SumMany256(msgs, out)
```

On amd64 with AVX2, BMI1 and BMI2 (plus AVX-512F and AVX-512VL for the AVX-512 kernel),
`SumMany256` hashes four messages per permutation, one per 64-bit lane of a YMM register; a lane
that finishes a message takes the next one, and the last message left alone is finished with the
scalar BMI2 kernel. Without these features, with fewer than three messages, on other platforms,
or with the `purego` tag it is a loop over `Sum256`. `SumManyLanes()` returns 4 when a four-lane
kernel runs and 1 when it is that loop.
`go test -run=^$ -bench=SumMany256` compares the `Sum256` loop with each kernel the CPU has.

## Benchmarks

`Sum256` vs `x/crypto/sha3.NewLegacyKeccak256`, medians via benchstat. The two
kernels are not equally far ahead of x/crypto, so both architectures are listed.

Apple M4 Max (arm64, Armv8.2-A SHA3 extensions), Go 1.26.5, `-count=6`:

| Size | fastkeccak | x/crypto/sha3 | Speedup |
|--------|------------------------|------------------------|---------|
| 32 B | 123.5 ns/op (259 MB/s) | 242.3 ns/op (132 MB/s) | **2.0x** |
| 128 B | 129.9 ns/op (985 MB/s) | 245.9 ns/op (521 MB/s) | **1.9x** |
| 256 B | 250.0 ns/op (1024 MB/s) | 472.1 ns/op (542 MB/s) | **1.9x** |
| 1 KB | 1.015 us/op (1009 MB/s) | 1.835 us/op (558 MB/s) | **1.8x** |
| 4 KB | 3.928 us/op (1043 MB/s) | 7.108 us/op (576 MB/s) | **1.8x** |
| 500 KB | 479.3 us/op (1068 MB/s) | 852.1 us/op (601 MB/s) | **1.8x** |

AMD EPYC 4344P (amd64, Zen 4, BMI1/BMI2), Linux, Go 1.27.1, `-count=10`, pinned
to one core. x/crypto here reuses the digest buffer, so no allocation is charged
to it:

| Size | fastkeccak | x/crypto/sha3 | Speedup |
|--------|------------------------|------------------------|---------|
| 32 B | 216.1 ns/op (148 MB/s) | 256.8 ns/op (125 MB/s) | **1.19x** |
| 128 B | 220.8 ns/op (580 MB/s) | 254.2 ns/op (504 MB/s) | **1.15x** |
| 256 B | 425.7 ns/op (601 MB/s) | 492.8 ns/op (520 MB/s) | **1.16x** |
| 1 KB | 1.657 us/op (618 MB/s) | 1.912 us/op (536 MB/s) | **1.15x** |
| 4 KB | 6.431 us/op (637 MB/s) | 7.330 us/op (559 MB/s) | **1.14x** |
| 500 KB | 777.4 us/op (659 MB/s) | 892.5 us/op (574 MB/s) | **1.15x** |

The BMI2 kernel wins by a much smaller margin than the arm64 one. Treat the
arm64 numbers as the best case rather than as what amd64 delivers.

The arm64 table above still compares `Sum256` against `x/crypto`'s `Sum(nil)`,
which charges x/crypto one 32 B allocation per call, so its speedups are
slightly flattering; it needs regenerating against the reused-buffer shape.

`Sum256` returns an array and so cannot allocate. x/crypto returns a slice, but
only allocates when the caller passes `nil` — `h.Sum(buf[:0])` is allocation
free too, on both architectures. The zero-allocation property is an API
difference, not a permanent x/crypto cost.

`go test -run=^$ -bench='FasterKeccak$|XCrypto$'` reproduces the amd64 table:
`BenchmarkXCrypto` reuses the digest buffer with `h.Sum(out[:0])`.

## Testing

```bash
go test ./...

# The fallback path (x/crypto/sha3) rather than the assembly
go test -tags purego ./...

# Assembly is validated against the Go declarations by vet's asmdecl.
# vet only sees the assembly for the target GOARCH, so run it per arch.
GOARCH=amd64 go vet ./...
GOARCH=arm64 go vet ./...

# Fuzz against the x/crypto reference
go test -run=^$ -fuzz FuzzSum256 -fuzztime 30s

# Fuzz SumMany256 and each four-lane kernel against Sum256
go test -run=^$ -fuzz FuzzSumMany256 -fuzztime 30s
```

CI runs the suite on real amd64 and arm64 hardware — emulation is not a
substitute, since Rosetta 2 does not report BMI2 and would silently exercise
the fallback instead of the assembly.

Authors: Giulio Rebuffo
