// Package checksum maps AWS flexible-checksum algorithm names to hash
// implementations. Both the auth layer (trailing checksums inside aws-chunked
// bodies) and the API layer (checksums supplied as headers) use it, so a single
// definition decides which algorithms luxi accepts.
package checksum

import (
	"crypto/sha1"
	"crypto/sha256"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"strings"
)

// HeaderPrefix is the response and request header prefix for flexible
// checksums, for example x-amz-checksum-crc32.
const HeaderPrefix = "x-amz-checksum-"

// crc64NVMEPoly is the normal form of the CRC-64/NVME polynomial. Go's crc64
// package implements the reflected variant, so the polynomial must be
// bit-reversed before it can be used as a table.
const crc64NVMEPoly = 0xad93d23594c93659

var crc64NVMETable = crc64.MakeTable(reverse64(crc64NVMEPoly))

func reverse64(v uint64) uint64 {
	var out uint64
	for i := 0; i < 64; i++ {
		out = out<<1 | v&1
		v >>= 1
	}
	return out
}

// New returns a hash for the given algorithm name (case-insensitive). An empty
// name yields (nil, true): the caller did not ask for a checksum. The second
// result is false for algorithms luxi does not implement.
func New(name string) (hash.Hash, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "":
		return nil, true
	case "crc32":
		return crc32.NewIEEE(), true
	case "crc32c":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli)), true
	case "crc64nvme":
		return crc64.New(crc64NVMETable), true
	case "sha1":
		return sha1.New(), true
	case "sha256":
		return sha256.New(), true
	default:
		return nil, false
	}
}

// FromHeaderName extracts the algorithm from an x-amz-checksum-* name, for
// example "x-amz-checksum-crc32c" -> "crc32c". ok is false when the name is
// not a flexible-checksum header.
func FromHeaderName(name string) (string, bool) {
	lower := strings.ToLower(name)
	if !strings.HasPrefix(lower, HeaderPrefix) {
		return "", false
	}
	return strings.TrimPrefix(lower, HeaderPrefix), true
}
