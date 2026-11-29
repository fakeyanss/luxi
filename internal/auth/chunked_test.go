package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"testing"
)

const (
	testDate    = "20261129"
	testRegion  = "us-east-1"
	testScope   = testDate + "/" + testRegion + "/s3/aws4_request"
	testAmzDate = testDate + "T120000Z"
	testSeedSig = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func chunkSignature(key []byte, prevSig, payloadHash string) string {
	toSign := strings.Join([]string{
		"AWS4-HMAC-SHA256-PAYLOAD",
		testAmzDate,
		testScope,
		prevSig,
		emptySHA256,
		payloadHash,
	}, "\n")
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(toSign))
	return hex.EncodeToString(mac.Sum(nil))
}

func encodedChunks(key []byte, chunks ...string) string {
	var b strings.Builder
	prev := testSeedSig
	for _, chunk := range chunks {
		sum := sha256.Sum256([]byte(chunk))
		sig := chunkSignature(key, prev, hex.EncodeToString(sum[:]))
		fmt.Fprintf(&b, "%x;chunk-signature=%s\r\n%s\r\n", len(chunk), sig, chunk)
		prev = sig
	}
	final := chunkSignature(key, prev, emptySHA256)
	fmt.Fprintf(&b, "0;chunk-signature=%s\r\n\r\n", final)
	return b.String()
}

func TestChunkedReaderDecodesAndVerifies(t *testing.T) {
	key := signingKey("secret", testDate, testRegion)
	body := encodedChunks(key, "hello ", "world")
	reader := newChunkedReader(strings.NewReader(body), key, testSeedSig, testScope, testAmzDate)
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world" {
		t.Fatalf("decoded body = %q", got)
	}
}

func TestChunkedReaderRejectsTamperedChunk(t *testing.T) {
	key := signingKey("secret", testDate, testRegion)
	body := encodedChunks(key, "hello ", "world")
	body = strings.Replace(body, "hello ", "HELLO!", 1)
	reader := newChunkedReader(strings.NewReader(body), key, testSeedSig, testScope, testAmzDate)
	if _, err := io.ReadAll(reader); err == nil {
		t.Fatal("expected chunk signature mismatch")
	}
}
