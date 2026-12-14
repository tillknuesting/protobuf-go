// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package impl

import (
	"unicode/utf8"
	"unsafe"
)

const asciiMask64 = 0x8080808080808080
const asciiMask32 = 0x80808080

// validUTF8String is a single compact function (small L1i footprint) that validates
// ASCII strings using 2-load SWAR checks (1..16 bytes) or 16-byte SWAR chunks (>16 bytes),
// falling back to utf8.ValidString only when a non-ASCII byte is encountered.
func validUTF8String(s string) bool {
	n := len(s)
	if n == 0 {
		return true
	}
	p := unsafe.Pointer(unsafe.StringData(s))
	if n >= 8 {
		if n <= 16 {
			if (*(*uint64)(p)|*(*uint64)(unsafe.Add(p, n-8)))&asciiMask64 == 0 {
				return true
			}
			return utf8.ValidString(s)
		}
		i := 0
		for ; i+16 <= n; i += 16 {
			if (*(*uint64)(unsafe.Add(p, i))|*(*uint64)(unsafe.Add(p, i+8)))&asciiMask64 != 0 {
				return utf8.ValidString(s[i:])
			}
		}
		if (*(*uint64)(unsafe.Add(p, n-8)))&asciiMask64 == 0 && (i+8 >= n || (*(*uint64)(unsafe.Add(p, i)))&asciiMask64 == 0) {
			return true
		}
		return utf8.ValidString(s[i:])
	}
	if n >= 4 {
		if (*(*uint32)(p)|*(*uint32)(unsafe.Add(p, n-4)))&asciiMask32 == 0 {
			return true
		}
		return utf8.ValidString(s)
	}
	acc := s[0] | s[n-1]
	if n == 3 {
		acc |= s[1]
	}
	if acc < utf8.RuneSelf {
		return true
	}
	return utf8.ValidString(s)
}

// validUTF8Bytes is the []byte counterpart of validUTF8String.
func validUTF8Bytes(b []byte) bool {
	n := len(b)
	if n == 0 {
		return true
	}
	p := unsafe.Pointer(unsafe.SliceData(b))
	if n >= 8 {
		if n <= 16 {
			if (*(*uint64)(p)|*(*uint64)(unsafe.Add(p, n-8)))&asciiMask64 == 0 {
				return true
			}
			return utf8.Valid(b)
		}
		i := 0
		for ; i+16 <= n; i += 16 {
			if (*(*uint64)(unsafe.Add(p, i))|*(*uint64)(unsafe.Add(p, i+8)))&asciiMask64 != 0 {
				return utf8.Valid(b[i:])
			}
		}
		if (*(*uint64)(unsafe.Add(p, n-8)))&asciiMask64 == 0 && (i+8 >= n || (*(*uint64)(unsafe.Add(p, i)))&asciiMask64 == 0) {
			return true
		}
		return utf8.Valid(b[i:])
	}
	if n >= 4 {
		if (*(*uint32)(p)|*(*uint32)(unsafe.Add(p, n-4)))&asciiMask32 == 0 {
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
