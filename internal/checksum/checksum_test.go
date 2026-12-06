package checksum

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"
)

// TestCRC64NVMETable pins the reflected polynomial against the published
// CRC-64/NVME check value for "123456789".
func TestCRC64NVMETable(t *testing.T) {
	hasher, ok := New("crc64nvme")
	if !ok {
		t.Fatal("crc64nvme should be supported")
	}
	_, _ = hasher.Write([]byte("123456789"))
	got := hex.EncodeToString(hasher.Sum(nil))
	const want = "ae8b14860a799888"
	if got != want {
		t.Fatalf("CRC-64/NVME check value = %s, want %s", got, want)
	}
}

func TestNewAlgorithms(t *testing.T) {
	for _, name := range []string{"crc32", "CRC32", "crc32c", "crc64nvme", "sha1", "sha256"} {
		hasher, ok := New(name)
		if !ok || hasher == nil {
			t.Fatalf("%s should be supported", name)
		}
	}
	if hasher, ok := New(""); !ok || hasher != nil {
		t.Fatal("empty algorithm should yield no hasher")
	}
	if _, ok := New("md5"); ok {
		t.Fatal("md5 is not a flexible checksum algorithm")
	}
}

func TestFromHeaderName(t *testing.T) {
	cases := map[string]string{
		"x-amz-checksum-crc32":     "crc32",
		"X-Amz-Checksum-CRC32C":    "crc32c",
		"x-amz-checksum-crc64nvme": "crc64nvme",
	}
	for header, want := range cases {
		got, ok := FromHeaderName(header)
		if !ok || got != want {
			t.Fatalf("%s -> %q, %v; want %q", header, got, ok, want)
		}
	}
	if _, ok := FromHeaderName("x-amz-meta-checksum"); ok {
		t.Fatal("non-checksum header should not match")
	}
}

func TestSHA256MatchesStdlib(t *testing.T) {
	hasher, _ := New("sha256")
	_, _ = hasher.Write([]byte("luxi"))
	want := sha256.Sum256([]byte("luxi"))
	if base64.StdEncoding.EncodeToString(hasher.Sum(nil)) != base64.StdEncoding.EncodeToString(want[:]) {
		t.Fatal("sha256 digest mismatch")
	}
}
