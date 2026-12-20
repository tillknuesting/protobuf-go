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
// UTF-8 in a single SWAR pass. Kept within Go's 80-node inline budget so <= 16 B
// ASCII strings inline directly into marshalBackward with zero function calls.
func copyAndValidateUTF8String(dst []byte, s string) bool {
	n := len(s)
	if n == 0 {
		return true
	}
	src := unsafe.Slice(unsafe.StringData(s), n)
	if n <= 16 {
		_ = dst[n-1]
		if n >= 8 {
			w0 := binary.LittleEndian.Uint64(src)
			w1 := binary.LittleEndian.Uint64(src[n-8:])
			binary.LittleEndian.PutUint64(dst, w0)
			binary.LittleEndian.PutUint64(dst[n-8:], w1)
			if (w0|w1)&asciiMask64 == 0 {
				return true
			}
			return copyAndValidateUTF8BytesSlow(dst, src)
		}
		if n >= 4 {
			w0 := binary.LittleEndian.Uint32(src)
			w1 := binary.LittleEndian.Uint32(src[n-4:])
			binary.LittleEndian.PutUint32(dst, w0)
			binary.LittleEndian.PutUint32(dst[n-4:], w1)
			if (w0|w1)&asciiMask32 == 0 {
				return true
			}
			return copyAndValidateUTF8BytesSlow(dst, src)
		}
		b0, bm, bl := src[0], src[n>>1], src[n-1]
		dst[0], dst[n>>1], dst[n-1] = b0, bm, bl
		if (b0 | bm | bl) < utf8.RuneSelf {
			return true
		}
	}
	return copyAndValidateUTF8BytesSlow(dst, src)
}

// copyAndValidateUTF8Bytes copies src into dst (len(dst) >= len(src)) while validating
// UTF-8 in a single branchless SWAR pass.
func copyAndValidateUTF8Bytes(dst, src []byte) bool {
	n := len(src)
	if n == 0 {
		return true
	}
	if n <= 16 {
		_ = dst[n-1]
		if n >= 8 {
			w0 := binary.LittleEndian.Uint64(src)
			w1 := binary.LittleEndian.Uint64(src[n-8:])
			binary.LittleEndian.PutUint64(dst, w0)
			binary.LittleEndian.PutUint64(dst[n-8:], w1)
			if (w0|w1)&asciiMask64 == 0 {
				return true
			}
			return copyAndValidateUTF8BytesSlow(dst, src)
		}
		if n >= 4 {
			w0 := binary.LittleEndian.Uint32(src)
			w1 := binary.LittleEndian.Uint32(src[n-4:])
			binary.LittleEndian.PutUint32(dst, w0)
			binary.LittleEndian.PutUint32(dst[n-4:], w1)
			if (w0|w1)&asciiMask32 == 0 {
				return true
			}
			return copyAndValidateUTF8BytesSlow(dst, src)
		}
		b0, bm, bl := src[0], src[n>>1], src[n-1]
		dst[0], dst[n>>1], dst[n-1] = b0, bm, bl
		if (b0 | bm | bl) < utf8.RuneSelf {
			return true
		}
	}
	return copyAndValidateUTF8BytesSlow(dst, src)
}

//go:noinline
func copyAndValidateUTF8BytesSlow(dst, src []byte) bool {
	n := len(src)
	if n <= 16 {
		copy(dst, src)
		return utf8.Valid(src)
	}
	_ = dst[n-1]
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

// validUTF8String validates ASCII strings inline for 0..32 bytes and falls back
// to validUTF8BytesSlow on > 32 bytes or non-ASCII bytes.
func validUTF8String(s string) bool {
	n := len(s)
	if n == 0 {
		return true
	}
	return validUTF8Bytes(unsafe.Slice(unsafe.StringData(s), n))
}

// validUTF8Bytes validates ASCII byte slices inline for 0..32 bytes and falls back
// to validUTF8BytesSlow on > 32 bytes or non-ASCII bytes.
func validUTF8Bytes(b []byte) bool {
	n := len(b)
	if n == 0 {
		return true
	}
	if n <= 32 {
		if n >= 8 {
			if n <= 16 {
				if (binary.LittleEndian.Uint64(b)|binary.LittleEndian.Uint64(b[n-8:]))&asciiMask64 == 0 {
					return true
				}
				return validUTF8BytesSlow(b)
			}
			w := binary.LittleEndian.Uint64(b) |
				binary.LittleEndian.Uint64(b[8:]) |
				binary.LittleEndian.Uint64(b[n-16:]) |
				binary.LittleEndian.Uint64(b[n-8:])
			if w&asciiMask64 == 0 {
				return true
			}
			return validUTF8BytesSlow(b)
		}
		if n >= 4 {
			if (binary.LittleEndian.Uint32(b)|binary.LittleEndian.Uint32(b[n-4:]))&asciiMask32 == 0 {
				return true
			}
			return validUTF8BytesSlow(b)
		}
		if (b[0] | b[n>>1] | b[n-1]) < utf8.RuneSelf {
			return true
		}
	}
	return validUTF8BytesSlow(b)
}

//go:noinline
func validUTF8BytesSlow(b []byte) bool {
	n := len(b)
	if n <= 32 {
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
