package auth

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"
)

// chunkedReader decodes AWS SigV4 aws-chunked bodies and validates every
// chunk signature before handing plaintext bytes to the backend.
type chunkedReader struct {
	inner     *bufio.Reader
	source    io.Reader
	key       []byte
	prevSig   string
	scope     string
	amzDate   string
	remaining int64
	chunkSig  string
	chunkHash hash.Hash
	finished  bool
}

func newChunkedReader(inner io.Reader, key []byte, seedSig, scope, amzDate string) io.ReadCloser {
	return &chunkedReader{
		inner:   bufio.NewReader(inner),
		source:  inner,
		key:     key,
		prevSig: seedSig,
		scope:   scope,
		amzDate: amzDate,
	}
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
			if err := c.verifyChunk(sig, sha256.New()); err != nil {
				return 0, err
			}
			c.finished = true
			// The final chunk is followed by an empty CRLF line.
			var crlf [2]byte
			if _, err := io.ReadFull(c.inner, crlf[:]); err != nil && err != io.EOF {
				return 0, fmt.Errorf("read final chunk trailer: %w", err)
			}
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
	if !hashRE.MatchString(sig) {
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

func (c *chunkedReader) verifyChunk(sig string, h hash.Hash) error {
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
