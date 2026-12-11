//go:build ignore

// gen_keccakx4.go generates keccakx4_amd64.s: Keccak-f[1600] on four independent states at
// once, one state per 64-bit lane of a YMM register. Lane i of message m lives at byte
// offset 32*i + 8*m of the state.
//
// Both kernels take keep, a bit per message: if bit m is clear, message m starts from a zero
// state. Zeroing it here, not with scalar stores in Go, avoids the store-forwarding stall of
// the 32-byte state loads that would follow such stores.
//
// The two kernels:
//   - keccakX4AVX2 keeps the state in memory and ping-pongs with a scratch state in its own
//     stack frame, so it fits in 16 YMM registers. Rotations are a shift pair and an OR.
//   - keccakX4AVX512 (AVX-512F+VL on YMM) keeps the state in Y0-Y24. rho+pi become a
//     renaming of registers done here, theta and chi use VPTERNLOGQ and rotations VPROLQ.
//     The round is a loop: at its end 25 register moves undo the renaming. On Zen 4 this is
//     a little faster than unrolling all 24 rounds, at a tenth of the code size.
//
// Usage: go run gen_keccakx4.go
package main

import (
	"fmt"
	"os"
	"strings"
)

// rot[x][y] is the rho rotation of lane (x, y).
var rot = [5][5]int{
	{0, 36, 3, 41, 18},
	{1, 44, 10, 45, 2},
	{62, 6, 43, 15, 61},
	{28, 55, 25, 21, 56},
	{27, 20, 39, 8, 14},
}

var rc = [24]uint64{
	0x0000000000000001, 0x0000000000008082, 0x800000000000808A, 0x8000000080008000,
	0x000000000000808B, 0x0000000080000001, 0x8000000080008081, 0x8000000000008009,
	0x000000000000008A, 0x0000000000000088, 0x0000000080008009, 0x000000008000000A,
	0x000000008000808B, 0x800000000000008B, 0x8000000000008089, 0x8000000000008003,
	0x8000000000008002, 0x8000000000000080, 0x000000000000800A, 0x800000008000000A,
	0x8000000080008081, 0x8000000000008080, 0x0000000080000001, 0x8000000080008008,
}

var asm strings.Builder

func emit(format string, args ...any) { line("\t"+format, args...) }

func line(format string, args ...any) { fmt.Fprintf(&asm, format+"\n", args...) }

// ternImm returns the VPTERNLOGQ immediate of f(a, b, c), a being the destination operand.
func ternImm(f func(a, b, c int) int) int {
	v := 0
	for i := range 8 {
		if f(i>>2&1, i>>1&1, i&1) == 1 {
			v |= 1 << i
		}
	}
	return v
}

// blockPtr holds the block pointer of each message, as header loads them.
var blockPtr = [4]string{"R8", "R9", "R10", "R11"}

// absorb XORs one 136-byte block of each of the four messages into the state at AX, after
// clearing the lanes that Y15 does not keep. The block pointers are in R8-R11; Y0-Y8 and
// X0-X3 are clobbered.
func absorb() {
	xorState := func(off, y int) {
		emit("VPAND %d(AX), Y15, Y8", off)
		emit("VPXOR Y8, Y%d, Y%d", y, y)
		emit("VMOVDQU Y%d, %d(AX)", y, off)
	}
	for k := 0; k < 16; k += 4 {
		for m := range 4 {
			emit("VMOVDQU %d(%s), Y%d", 8*k, blockPtr[m], m)
		}
		// Y4=[a0 b0 a2 b2] Y5=[a1 b1 a3 b3] Y6=[c0 d0 c2 d2] Y7=[c1 d1 c3 d3]
		emit("VPUNPCKLQDQ Y1, Y0, Y4")
		emit("VPUNPCKHQDQ Y1, Y0, Y5")
		emit("VPUNPCKLQDQ Y3, Y2, Y6")
		emit("VPUNPCKHQDQ Y3, Y2, Y7")
		emit("VPERM2I128 $0x20, Y6, Y4, Y0")
		emit("VPERM2I128 $0x20, Y7, Y5, Y1")
		emit("VPERM2I128 $0x31, Y6, Y4, Y2")
		emit("VPERM2I128 $0x31, Y7, Y5, Y3")
		for j := range 4 {
			xorState(32*(k+j), j)
		}
	}
	word16()
	xorState(512, 0)
	for i := 17; i < 25; i++ {
		emit("VPAND %d(AX), Y15, Y8", 32*i)
		emit("VMOVDQU Y8, %d(AX)", 32*i)
	}
}

// word16 gathers word 16, the last of the 17-word rate, of the four blocks into Y0.
func word16() {
	emit("VMOVQ 128(%s), X0", blockPtr[0])
	emit("VPINSRQ $1, 128(%s), X0, X0", blockPtr[1])
	emit("VMOVQ 128(%s), X1", blockPtr[2])
	emit("VPINSRQ $1, 128(%s), X1, X1", blockPtr[3])
	emit("VINSERTI128 $1, X1, Y0, Y0")
}

func header(name string, frame int) {
	line("// func %s(a *[100]uint64, blocks *[4]*byte, keep uint8)", name)
	line("TEXT ·%s(SB), $%d-17", name, frame)
	emit("MOVQ a+0(FP), AX")
	emit("MOVQ blocks+8(FP), CX")
	for m, r := range blockPtr {
		emit("MOVQ %d(CX), %s", 8*m, r)
	}
	emit("MOVBQZX keep+16(FP), BX")
}

// A frame of at least 128 bytes (abi.StackSmall) keeps the stack-growth check: the assembler
// marks a smaller leaf NOSPLIT on its own. The AVX2 frame also holds the 800-byte scratch state.
const (
	frameAVX2   = 832
	frameAVX512 = 128
)

func genAVX2() {
	header("keccakX4AVX2", frameAVX2)
	// Y15 = all ones in the lanes whose bit in keep is set.
	emit("VMOVQ BX, X15")
	emit("VPBROADCASTQ X15, Y15")
	emit("VPAND lanebit<>(SB), Y15, Y15")
	emit("VPCMPEQQ lanebit<>(SB), Y15, Y15")
	absorb()
	emit("LEAQ 31(SP), BX")
	emit("ANDQ $~31, BX")
	emit("LEAQ rc<>(SB), DX")
	emit("MOVQ $11, CX")
	B := [5]string{"Y0", "Y1", "Y2", "Y3", "Y4"}
	D := [5]string{"Y5", "Y6", "Y7", "Y8", "Y9"}
	T := "Y10"
	C := [5]string{"Y11", "Y12", "Y13", "Y14", "Y15"}
	for x := range 5 {
		emit("VMOVDQU %d(AX), %s", 32*x, C[x])
		for y := 1; y < 5; y++ {
			emit("VPXOR %d(AX), %s, %s", 32*(x+5*y), C[x], C[x])
		}
	}
	round := func(src, dst string, rcOff int, last bool) {
		for x := range 5 {
			c1 := C[(x+1)%5]
			emit("VPSLLQ $1, %s, %s", c1, B[0])
			emit("VPSRLQ $63, %s, %s", c1, B[1])
			emit("VPOR %s, %s, %s", B[0], B[1], B[0])
			emit("VPXOR %s, %s, %s", B[0], C[(x+4)%5], D[x])
		}
		for Y := range 5 {
			for X := range 5 {
				xs, ys := (3*(Y-3*X)%5+5)%5, X
				r := rot[xs][ys]
				emit("VPXOR %d(%s), %s, %s", 32*(xs+5*ys), src, D[xs], B[X])
				if r != 0 {
					emit("VPSLLQ $%d, %s, %s", r, B[X], T)
					emit("VPSRLQ $%d, %s, %s", 64-r, B[X], B[X])
					emit("VPOR %s, %s, %s", T, B[X], B[X])
				}
			}
			for X := range 5 {
				emit("VPANDN %s, %s, %s", B[(X+2)%5], B[(X+1)%5], T)
				emit("VPXOR %s, %s, %s", B[X], T, T)
				if X == 0 && Y == 0 {
					// C[0] is free here: it was used for D and is rebuilt below.
					emit("VPBROADCASTQ %d(DX), %s", rcOff, C[0])
					emit("VPXOR %s, %s, %s", C[0], T, T)
				}
				emit("VMOVDQU %s, %d(%s)", T, 32*(X+5*Y), dst)
				if !last {
					if Y == 0 {
						emit("VMOVDQA %s, %s", T, C[X])
					} else {
						emit("VPXOR %s, %s, %s", T, C[X], C[X])
					}
				}
			}
		}
	}
	line("avx2loop:")
	round("AX", "BX", 0, false)
	round("BX", "AX", 8, false)
	emit("ADDQ $16, DX")
	emit("DECQ CX")
	emit("JNZ avx2loop")
	round("AX", "BX", 0, false)
	round("BX", "AX", 8, true)
	emit("VZEROUPPER")
	emit("RET")
	line("")
}

func genAVX512() {
	xor3 := ternImm(func(a, b, c int) int { return a ^ b ^ c })
	chi := ternImm(func(a, b, c int) int { return a ^ (1-b)&c })
	// Go operand order is imm, src3, src2, dst; dst is also the first input.
	tern := func(imm, c, b, a int) { emit("VPTERNLOGQ $0x%02x, Y%d, Y%d, Y%d", imm, c, b, a) }

	header("keccakX4AVX512", frameAVX512)
	absorbAVX512()
	emit("LEAQ rc<>(SB), DX")
	var m [25]int // logical lane -> register
	for i := range m {
		m[i] = i
	}
	C := [5]int{25, 26, 27, 28, 29}
	const T = 30
	emit("MOVQ $24, CX")
	line("avx512loop:")
	// theta: A[x,y] ^= C[x-1] ^ rol(C[x+1], 1)
	for x := range 5 {
		emit("VMOVDQA64 Y%d, Y%d", m[x], C[x])
		tern(xor3, m[x+10], m[x+5], C[x])
		tern(xor3, m[x+20], m[x+15], C[x])
	}
	for x := range 5 {
		emit("VPROLQ $1, Y%d, Y%d", C[(x+1)%5], T)
		for y := range 5 {
			tern(xor3, T, C[(x+4)%5], m[x+5*y])
		}
	}
	// rho rotates in place; pi only renames: B[y, 2x+3y] = rol(A[x,y]).
	var nm [25]int
	for x := range 5 {
		for y := range 5 {
			p := m[x+5*y]
			if rot[x][y] != 0 {
				emit("VPROLQ $%d, Y%d, Y%d", rot[x][y], p, p)
			}
			nm[y+5*((2*x+3*y)%5)] = p
		}
	}
	m = nm
	// chi in place per row, with copies of the first two lanes in the free C registers.
	for y := range 5 {
		b := [5]int{m[5*y], m[5*y+1], m[5*y+2], m[5*y+3], m[5*y+4]}
		emit("VMOVDQA64 Y%d, Y%d", b[0], C[0])
		emit("VMOVDQA64 Y%d, Y%d", b[1], C[1])
		tern(chi, b[2], b[1], b[0])
		tern(chi, b[3], b[2], b[1])
		tern(chi, b[4], b[3], b[2])
		tern(chi, C[0], b[4], b[3])
		tern(chi, C[1], C[0], b[4])
	}
	emit("VPBROADCASTQ (DX), Y%d", T)
	emit("VPXORQ Y%d, Y%d, Y%d", T, m[0], m[0])
	// Move every lane back to its own register, one cycle of the renaming at a time.
	var done [25]bool
	for l := range m {
		if done[l] || m[l] == l {
			continue
		}
		emit("VMOVDQA64 Y%d, Y%d", l, T)
		for cur := l; ; cur = m[cur] {
			done[cur] = true
			if m[cur] == l {
				emit("VMOVDQA64 Y%d, Y%d", T, cur)
				break
			}
			emit("VMOVDQA64 Y%d, Y%d", m[cur], cur)
		}
	}
	emit("ADDQ $8, DX")
	emit("DECQ CX")
	emit("JNZ avx512loop")
	for i := range m {
		emit("VMOVDQU64 Y%d, %d(AX)", i, 32*i)
	}
	emit("VZEROUPPER")
	emit("RET")
}

// absorbAVX512 loads the state into Y0-Y24, zeroing the lanes whose bit in keep (BX) is clear,
// and XORs one block of each message into Y0-Y16. Y25-Y31 are scratch.
func absorbAVX512() {
	word16()
	emit("VMOVDQA64 Y0, Y31")
	emit("KMOVW BX, K1")
	for i := range 25 {
		emit("VMOVDQU64.Z %d(AX), K1, Y%d", 32*i, i)
	}
	emit("VPXORQ Y31, Y16, Y16")
	for k := 0; k < 16; k += 4 {
		for m := range 4 {
			emit("VMOVDQU64 %d(%s), Y%d", 8*k, blockPtr[m], 25+m)
		}
		// Y29=[a0 b0 a2 b2] Y30=[a1 b1 a3 b3] Y31=[c0 d0 c2 d2] Y25=[c1 d1 c3 d3]
		emit("VPUNPCKLQDQ Y26, Y25, Y29")
		emit("VPUNPCKHQDQ Y26, Y25, Y30")
		emit("VPUNPCKLQDQ Y28, Y27, Y31")
		emit("VPUNPCKHQDQ Y28, Y27, Y25")
		// VPERM2I128 has no EVEX form for Y16-Y31; VSHUFI64X2 picks the same 128-bit halves.
		for j, op := range [4][3]string{{"0x0", "Y31", "Y29"}, {"0x0", "Y25", "Y30"}, {"0x3", "Y31", "Y29"}, {"0x3", "Y25", "Y30"}} {
			emit("VSHUFI64X2 $%s, %s, %s, Y26", op[0], op[1], op[2])
			emit("VPXORQ Y26, Y%d, Y%d", k+j, k+j)
		}
	}
}

func main() {
	line("// Code generated by gen_keccakx4.go. DO NOT EDIT.")
	line("")
	line("//go:build amd64 && !purego")
	line("")
	line(`#include "textflag.h"`)
	line("")
	for i, c := range rc {
		line("DATA rc<>+%d(SB)/8, $0x%016x", 8*i, c)
	}
	line("GLOBL rc<>(SB), RODATA|NOPTR, $192")
	line("")
	for i := range 4 {
		line("DATA lanebit<>+%d(SB)/8, $%d", 8*i, 1<<i)
	}
	line("GLOBL lanebit<>(SB), RODATA|NOPTR, $32")
	line("")
	genAVX2()
	genAVX512()
	if err := os.WriteFile("keccakx4_amd64.s", []byte(asm.String()), 0o644); err != nil {
		panic(err)
	}
}
