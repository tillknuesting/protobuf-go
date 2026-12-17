// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package impl

import (
	"encoding/binary"
	"unicode/utf8"
	"unsafe"
)

const asciiMask64 = 0x8080808080808080
const asciiMask32 = 0x80808080

// copyAndValidateUTF8String copies s into dst (len(dst) >= len(s)) while validating
// UTF-8 in a single SWAR pass. Uses binary.LittleEndian (which compiles to single
// unaligned LDR/STR instructions on arm64/amd64) so it is 100% checkptr/-race safe.
func copyAndValidateUTF8String(dst []byte, s string) bool {
	n := len(s)
	if n == 0 {
		return true
	}
	src := unsafe.Slice(unsafe.StringData(s), n)
	return copyAndValidateUTF8Bytes(dst, src)
}

// copyAndValidateUTF8Bytes copies src into dst (len(dst) >= len(src)) while validating
// UTF-8 in a single branchless SWAR pass.
func copyAndValidateUTF8Bytes(dst, src []byte) bool {
	n := len(src)
	if n == 0 {
		return true
	}
	_ = dst[n-1]
	if n >= 8 {
		if n <= 16 {
			w0 := binary.LittleEndian.Uint64(src)
			w1 := binary.LittleEndian.Uint64(src[n-8:])
			binary.LittleEndian.PutUint64(dst, w0)
			binary.LittleEndian.PutUint64(dst[n-8:], w1)
			if (w0|w1)&asciiMask64 == 0 {
				return true
			}
			return utf8.Valid(src)
		}
		if n <= 32 {
			w0 := binary.LittleEndian.Uint64(src)
			w1 := binary.LittleEndian.Uint64(src[8:])
			w2 := binary.LittleEndian.Uint64(src[n-16:])
			w3 := binary.LittleEndian.Uint64(src[n-8:])
			binary.LittleEndian.PutUint64(dst, w0)
			binary.LittleEndian.PutUint64(dst[8:], w1)
			binary.LittleEndian.PutUint64(dst[n-16:], w2)
			binary.LittleEndian.PutUint64(dst[n-8:], w3)
			if (w0|w1|w2|w3)&asciiMask64 == 0 {
				return true
			}
			return utf8.Valid(src)
		}
		var acc uint64
		s := src
		d := dst[:n]
		for len(s) >= 32 {
			_ = d[31]
			w0 := binary.LittleEndian.Uint64(s)
			w1 := binary.LittleEndian.Uint64(s[8:])
			w2 := binary.LittleEndian.Uint64(s[16:])
			w3 := binary.LittleEndian.Uint64(s[24:])
			binary.LittleEndian.PutUint64(d, w0)
			binary.LittleEndian.PutUint64(d[8:], w1)
			binary.LittleEndian.PutUint64(d[16:], w2)
			binary.LittleEndian.PutUint64(d[24:], w3)
			acc |= w0 | w1 | w2 | w3
			s = s[32:]
			d = d[32:]
		}
		if len(s) >= 16 {
			_ = d[15]
			w0 := binary.LittleEndian.Uint64(s)
			w1 := binary.LittleEndian.Uint64(s[8:])
			binary.LittleEndian.PutUint64(d, w0)
			binary.LittleEndian.PutUint64(d[8:], w1)
			acc |= w0 | w1
			s = s[16:]
			d = d[16:]
		}
		if len(s) > 8 {
			w0 := binary.LittleEndian.Uint64(s)
			binary.LittleEndian.PutUint64(d, w0)
			acc |= w0
		}
		if len(s) > 0 {
			wl := binary.LittleEndian.Uint64(src[n-8:])
			binary.LittleEndian.PutUint64(dst[n-8:], wl)
			acc |= wl
		}
		if acc&asciiMask64 == 0 {
			return true
		}
		return utf8.Valid(src)
	}
	if n >= 4 {
		w0 := binary.LittleEndian.Uint32(src)
		w1 := binary.LittleEndian.Uint32(src[n-4:])
		binary.LittleEndian.PutUint32(dst, w0)
		binary.LittleEndian.PutUint32(dst[n-4:], w1)
		if (w0|w1)&asciiMask32 == 0 {
			return true
		}
		return utf8.Valid(src)
	}
	b0 := src[0]
	dst[0] = b0
	acc := b0
	if n >= 2 {
		b1 := src[1]
		dst[1] = b1
		acc |= b1
		if n == 3 {
			b2 := src[2]
			dst[2] = b2
			acc |= b2
		}
	}
	if acc < utf8.RuneSelf {
		return true
	}
	return utf8.Valid(src)
}

// validUTF8String validates ASCII strings using 2-load SWAR checks (1..16 bytes)
// or branchless 32-byte SWAR chunks (>16 bytes), falling back to utf8.ValidString on non-ASCII.
func validUTF8String(s string) bool {
	n := len(s)
	if n == 0 {
		return true
	}
	return validUTF8Bytes(unsafe.Slice(unsafe.StringData(s), n))
}

// validUTF8Bytes validates ASCII byte slices using 2-load SWAR checks (1..16 bytes)
// or branchless 32-byte SWAR chunks (>16 bytes), falling back to utf8.Valid on non-ASCII.
func validUTF8Bytes(b []byte) bool {
	n := len(b)
	if n == 0 {
		return true
	}
	if n >= 8 {
		if n <= 16 {
			if (binary.LittleEndian.Uint64(b)|binary.LittleEndian.Uint64(b[n-8:]))&asciiMask64 == 0 {
				return true
			}
			return utf8.Valid(b)
		}
		if n <= 32 {
			w := binary.LittleEndian.Uint64(b) |
				binary.LittleEndian.Uint64(b[8:]) |
				binary.LittleEndian.Uint64(b[n-16:]) |
				binary.LittleEndian.Uint64(b[n-8:])
			if w&asciiMask64 == 0 {
				return true
			}
			return utf8.Valid(b)
		}
		var acc uint64
		s := b
		for len(s) >= 32 {
			w0 := binary.LittleEndian.Uint64(s)
			w1 := binary.LittleEndian.Uint64(s[8:])
			w2 := binary.LittleEndian.Uint64(s[16:])
			w3 := binary.LittleEndian.Uint64(s[24:])
			acc |= w0 | w1 | w2 | w3
			s = s[32:]
		}
		if len(s) >= 16 {
			acc |= binary.LittleEndian.Uint64(s) | binary.LittleEndian.Uint64(s[8:])
			s = s[16:]
		}
		if len(s) > 8 {
			acc |= binary.LittleEndian.Uint64(s)
		}
		if len(s) > 0 {
			acc |= binary.LittleEndian.Uint64(b[n-8:])
		}
		if acc&asciiMask64 == 0 {
			return true
		}
		return utf8.Valid(b)
	}
	if n >= 4 {
		if (binary.LittleEndian.Uint32(b)|binary.LittleEndian.Uint32(b[n-4:]))&asciiMask32 == 0 {
			return true
		}
		return utf8.Valid(b)
	}
	acc := b[0] | b[n-1]
	if n == 3 {
		acc |= b[1]
	}
	if acc < utf8.RuneSelf {
		return true
	}
	return utf8.Valid(b)
}
