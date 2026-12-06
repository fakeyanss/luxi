package auth

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"

	"github.com/fakeyanss/luxi/internal/checksum"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// chunkedKind is one of the three aws-chunked payload modes AWS documents.
type chunkedKind int

const (
	// chunkSigned signs every chunk (the original streaming mode).
	chunkSigned chunkedKind = iota
	// chunkSignedTrailer signs every chunk and the trailing headers, which
	// carry the flexible checksum.
	chunkSignedTrailer
	// chunkUnsignedTrailer signs nothing; the payload is protected by the
	// trailing checksum only. This is what current AWS SDKs send by default
	// for streaming uploads.
	chunkUnsignedTrailer
)

// chunkedReader decodes AWS SigV4 aws-chunked bodies and validates every
// signature and checksum before handing plaintext bytes to the backend.
type chunkedReader struct {
	inner  *bufio.Reader
	source io.Reader
	kind   chunkedKind

	key     []byte
	scope   string
	amzDate string
	prevSig string

	remaining int64
	chunkSig  string
	chunkHash hash.Hash
	finished  bool

	// checksum accumulates the decoded payload. checksumName is the algorithm
	// announced by x-amz-trailer / x-amz-sdk-checksum-algorithm before the body
	// is read, because a hash cannot be started after the bytes have passed.
	checksum     hash.Hash
	checksumName string
}

func newChunkedReader(inner io.Reader, kind chunkedKind, key []byte, seedSig, scope, amzDate, checksumAlgo string) (io.ReadCloser, *contracts.S3Error) {
	hasher, ok := checksum.New(checksumAlgo)
	if !ok {
		return nil, contracts.NewS3Error(
			"InvalidRequest",
			"unsupported x-amz-checksum algorithm: "+checksumAlgo,
			400,
		)
	}
	return &chunkedReader{
		inner:        bufio.NewReader(inner),
		source:       inner,
		kind:         kind,
		key:          key,
		prevSig:      seedSig,
		scope:        scope,
		amzDate:      amzDate,
		checksum:     hasher,
		checksumName: strings.ToLower(strings.TrimSpace(checksumAlgo)),
	}, nil
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.finished {
		return 0, io.EOF
	}
	if c.remaining == 0 {
		size, sig, err := c.readHeader()
		if err != nil {
			return 0, err
		}
		if size == 0 {
			if err := c.finish(sig); err != nil {
				return 0, err
			}
			c.finished = true
			return 0, io.EOF
		}
		c.remaining = size
		c.chunkSig = sig
		c.chunkHash = sha256.New()
	}

	limit := int64(len(p))
	if limit > c.remaining {
		limit = c.remaining
	}
	n, err := c.inner.Read(p[:limit])
	if n > 0 {
		_, _ = c.chunkHash.Write(p[:n])
		if c.checksum != nil {
			_, _ = c.checksum.Write(p[:n])
		}
		c.remaining -= int64(n)
	}
	if err != nil && err != io.EOF {
		return n, err
	}
	if c.remaining == 0 {
		if err := c.consumeCRLF(); err != nil {
			return n, err
		}
		if err := c.verifyChunk(c.chunkSig, c.chunkHash); err != nil {
			return n, err
		}
		c.prevSig = c.chunkSig
	}
	return n, nil
}

func (c *chunkedReader) readHeader() (int64, string, error) {
	line, err := c.inner.ReadString('\n')
	if err != nil {
		return 0, "", fmt.Errorf("read chunk header: %w", err)
	}
	line = strings.TrimRight(line, "\r\n")
	parts := strings.Split(line, ";")
	size, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 16, 64)
	if err != nil || size < 0 {
		return 0, "", fmt.Errorf("invalid chunk size %q", parts[0])
	}
	var sig string
	for _, part := range parts[1:] {
		if name, value, ok := strings.Cut(strings.TrimSpace(part), "="); ok && name == "chunk-signature" {
			sig = value
			break
		}
	}
	if c.kind != chunkUnsignedTrailer && !hashRE.MatchString(sig) {
		return 0, "", fmt.Errorf("missing chunk signature")
	}
	return size, sig, nil
}

func (c *chunkedReader) consumeCRLF() error {
	var crlf [2]byte
	if _, err := io.ReadFull(c.inner, crlf[:]); err != nil {
		return fmt.Errorf("read chunk trailer: %w", err)
	}
	if crlf != [2]byte{'\r', '\n'} {
		return fmt.Errorf("malformed chunk trailer")
	}
	return nil
}

// finish verifies the terminal chunk, then reads and verifies the trailing
// header block. Plain signed payloads end with an empty line, which the same
// reader consumes as an empty trailer set.
func (c *chunkedReader) finish(sig string) error {
	if c.kind != chunkUnsignedTrailer {
		if err := c.verifyChunk(sig, sha256.New()); err != nil {
			return err
		}
		// The trailer signature chains from the terminal chunk signature.
		c.prevSig = sig
	}
	trailers, err := c.readTrailers()
	if err != nil {
		return err
	}
	return c.verifyTrailers(trailers)
}

func (c *chunkedReader) readTrailers() ([]string, error) {
	var lines []string
	for {
		line, err := c.inner.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("read chunk trailer: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return lines, nil
		}
		lines = append(lines, line)
	}
}

// verifyTrailers checks the trailer signature (signed-trailer mode) and the
// flexible checksum against the payload that was just streamed.
func (c *chunkedReader) verifyTrailers(trailers []string) error {
	if len(trailers) == 0 {
		return nil
	}
	var (
		canonical strings.Builder
		sigValue  string
		sums      = make(map[string]string)
		order     []string
	)
	for _, line := range trailers {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return fmt.Errorf("malformed chunk trailer line")
		}
		name = strings.ToLower(strings.TrimSpace(name))
		value = strings.TrimSpace(value)
		if name == "x-amz-trailer-signature" {
			sigValue = value
			continue
		}
		canonical.WriteString(name)
		canonical.WriteString(":")
		canonical.WriteString(value)
		canonical.WriteString("\n")
		if algo, isChecksum := checksum.FromHeaderName(name); isChecksum {
			sums[algo] = value
			order = append(order, algo)
		}
	}

	if c.kind == chunkSignedTrailer {
		if sigValue == "" {
			return signatureMismatch("signed trailer request is missing x-amz-trailer-signature")
		}
		digest := sha256.Sum256([]byte(canonical.String()))
		toSign := strings.Join([]string{
			"AWS4-HMAC-SHA256-TRAILER",
			c.amzDate,
			c.scope,
			c.prevSig,
			hex.EncodeToString(digest[:]),
		}, "\n")
		mac := hmac.New(sha256.New, c.key)
		_, _ = mac.Write([]byte(toSign))
		got, err := hex.DecodeString(sigValue)
		if err != nil || !hmac.Equal(mac.Sum(nil), got) {
			return signatureMismatch("invalid streaming trailer signature")
		}
	}

	if len(order) == 0 {
		return nil
	}
	if c.checksum == nil {
		return contracts.NewS3Error(
			"InvalidRequest",
			"trailing checksum was not announced by x-amz-trailer",
			400,
		)
	}
	if len(order) > 1 {
		return contracts.InvalidArgument("only one trailing checksum may be sent")
	}
	if order[0] != c.checksumName {
		return contracts.NewS3Error(
			"InvalidRequest",
			"trailing checksum algorithm does not match the announced one",
			400,
		)
	}
	want := sums[order[0]]
	got := base64.StdEncoding.EncodeToString(c.checksum.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(got)) {
		return contracts.NewS3Error("BadDigest", "the checksum you specified did not match what we received", 400)
	}
	return nil
}

func (c *chunkedReader) verifyChunk(sig string, h hash.Hash) error {
	if c.kind == chunkUnsignedTrailer {
		return nil
	}
	toSign := strings.Join([]string{
		"AWS4-HMAC-SHA256-PAYLOAD",
		c.amzDate,
		c.scope,
		c.prevSig,
		emptySHA256,
		hex.EncodeToString(h.Sum(nil)),
	}, "\n")
	mac := hmac.New(sha256.New, c.key)
	_, _ = mac.Write([]byte(toSign))
	got, err := hex.DecodeString(sig)
	if err != nil || !hmac.Equal(mac.Sum(nil), got) {
		return signatureMismatch("invalid streaming chunk signature")
	}
	return nil
}

func (c *chunkedReader) Close() error {
	if closer, ok := c.source.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}
