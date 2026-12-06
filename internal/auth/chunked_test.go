package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/checksum"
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
	reader, serr := newChunkedReader(strings.NewReader(body), chunkSigned, key, testSeedSig, testScope, testAmzDate, "")
	if serr != nil {
		t.Fatal(serr)
	}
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
	reader, serr := newChunkedReader(strings.NewReader(body), chunkSigned, key, testSeedSig, testScope, testAmzDate, "")
	if serr != nil {
		t.Fatal(serr)
	}
	if _, err := io.ReadAll(reader); err == nil {
		t.Fatal("expected chunk signature mismatch")
	}
}

// unsignedTrailerBody builds STREAMING-UNSIGNED-PAYLOAD-TRAILER framing.
func unsignedTrailerBody(payload, trailer string) string {
	return fmt.Sprintf("%x\r\n%s\r\n0\r\n%s\r\n\r\n", len(payload), payload, trailer)
}

func TestChunkedReaderUnsignedTrailer(t *testing.T) {
	payload := "hello trailer"
	sum := crc32Checksum(payload)
	body := unsignedTrailerBody(payload, "x-amz-checksum-crc32:"+sum)
	reader, serr := newChunkedReader(strings.NewReader(body), chunkUnsignedTrailer, nil, "", "", "", "crc32")
	if serr != nil {
		t.Fatal(serr)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != payload {
		t.Fatalf("decoded body = %q", got)
	}
}

func TestChunkedReaderUnsignedTrailerChecksumMismatch(t *testing.T) {
	payload := "hello trailer"
	wrong := base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 0})
	body := unsignedTrailerBody(payload, "x-amz-checksum-crc32:"+wrong)
	reader, serr := newChunkedReader(strings.NewReader(body), chunkUnsignedTrailer, nil, "", "", "", "crc32")
	if serr != nil {
		t.Fatal(serr)
	}
	if _, err := io.ReadAll(reader); err == nil {
		t.Fatal("expected checksum mismatch")
	}
}

func TestChunkedReaderSignedTrailer(t *testing.T) {
	key := signingKey("secret", testDate, testRegion)
	payload := "signed trailer"
	body := signedTrailerBody(t, key, payload, crc32Checksum(payload))
	reader, serr := newChunkedReader(strings.NewReader(body), chunkSignedTrailer, key, testSeedSig, testScope, testAmzDate, "crc32")
	if serr != nil {
		t.Fatal(serr)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != payload {
		t.Fatalf("decoded body = %q", got)
	}
}

func TestChunkedReaderSignedTrailerRejectsTamperedTrailer(t *testing.T) {
	key := signingKey("secret", testDate, testRegion)
	payload := "signed trailer"
	body := signedTrailerBody(t, key, payload, crc32Checksum(payload))
	// Change the checksum value without re-signing: the trailer signature must
	// fail before the checksum comparison is even reached.
	body = strings.Replace(body, crc32Checksum(payload), crc32Checksum("other"), 1)
	reader, serr := newChunkedReader(strings.NewReader(body), chunkSignedTrailer, key, testSeedSig, testScope, testAmzDate, "crc32")
	if serr != nil {
		t.Fatal(serr)
	}
	if _, err := io.ReadAll(reader); err == nil {
		t.Fatal("expected trailer signature mismatch")
	}
}

func TestChunkedReaderRejectsUnknownChecksum(t *testing.T) {
	if _, serr := newChunkedReader(strings.NewReader(""), chunkUnsignedTrailer, nil, "", "", "", "md5"); serr == nil {
		t.Fatal("expected unsupported algorithm error")
	}
}

func crc32Checksum(payload string) string {
	hasher, _ := checksum.New("crc32")
	_, _ = hasher.Write([]byte(payload))
	return base64.StdEncoding.EncodeToString(hasher.Sum(nil))
}

// signedTrailerBody builds STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER framing,
// including the trailer signature over the canonicalized trailer block.
func signedTrailerBody(t *testing.T, key []byte, payload, checksumValue string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(payload))
	chunkSig := chunkSignature(key, testSeedSig, hex.EncodeToString(sum[:]))
	finalSig := chunkSignature(key, chunkSig, emptySHA256)
	canonical := "x-amz-checksum-crc32:" + checksumValue + "\n"
	digest := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{
		"AWS4-HMAC-SHA256-TRAILER",
		testAmzDate,
		testScope,
		finalSig,
		hex.EncodeToString(digest[:]),
	}, "\n")
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(toSign))
	trailerSig := hex.EncodeToString(mac.Sum(nil))

	var b strings.Builder
	fmt.Fprintf(&b, "%x;chunk-signature=%s\r\n%s\r\n", len(payload), chunkSig, payload)
	fmt.Fprintf(&b, "0;chunk-signature=%s\r\n", finalSig)
	b.WriteString(canonical)
	fmt.Fprintf(&b, "x-amz-trailer-signature:%s\r\n\r\n", trailerSig)
	return b.String()
}
