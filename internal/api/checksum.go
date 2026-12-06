package api

import (
	"crypto/hmac"
	"crypto/md5"
	"encoding/base64"
	"hash"
	"io"
	"net/http"
	"strings"

	"github.com/fakeyanss/luxi/internal/checksum"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// expectedDigest is one integrity check the client asked for.
type expectedDigest struct {
	header string
	want   []byte
	hash   hash.Hash
}

// checksumReader validates the digests while the backend consumes the stream,
// so nothing has to be buffered. The error surfaces at EOF and therefore before
// a backend commits the object.
type checksumReader struct {
	inner   io.ReadCloser
	digests []expectedDigest
	err     error
}

func (c *checksumReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	n, err := c.inner.Read(p)
	for i := range c.digests {
		if n > 0 {
			_, _ = c.digests[i].hash.Write(p[:n])
		}
	}
	if err == io.EOF {
		for i := range c.digests {
			if !hmac.Equal(c.digests[i].hash.Sum(nil), c.digests[i].want) {
				c.err = contracts.NewS3Error(
					"BadDigest",
					"the "+c.digests[i].header+" you specified did not match what we received",
					http.StatusBadRequest,
				)
				return n, c.err
			}
		}
	}
	return n, err
}

func (c *checksumReader) Close() error { return c.inner.Close() }

// nonChecksumHeaders are x-amz-checksum-* names that describe the algorithm
// rather than carry a digest value.
var nonChecksumHeaders = map[string]struct{}{
	"x-amz-checksum-algorithm": {},
	"x-amz-checksum-mode":      {},
	"x-amz-checksum-type":      {},
}

// validatedBody wraps an upload body with the integrity checks the request
// asked for: Content-MD5 and any flexible x-amz-checksum-* header. Bodies
// without either are returned unchanged.
func validatedBody(header http.Header, body io.ReadCloser) (io.ReadCloser, *contracts.S3Error) {
	if body == nil {
		return body, nil
	}
	var digests []expectedDigest

	if raw := header.Get("Content-MD5"); raw != "" {
		want, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || len(want) != md5.Size {
			return nil, contracts.InvalidArgument("Content-MD5 must be the base64 encoding of an MD5 digest")
		}
		digests = append(digests, expectedDigest{header: "Content-MD5", want: want, hash: md5.New()})
	}

	for name := range header {
		lower := strings.ToLower(name)
		if _, skip := nonChecksumHeaders[lower]; skip {
			continue
		}
		algo, ok := checksum.FromHeaderName(lower)
		if !ok {
			continue
		}
		raw := strings.TrimSpace(header.Get(name))
		if raw == "" {
			continue
		}
		hasher, supported := checksum.New(algo)
		if !supported {
			return nil, contracts.InvalidArgument("unsupported checksum algorithm: " + algo)
		}
		want, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return nil, contracts.InvalidArgument(lower + " must be base64 encoded")
		}
		digests = append(digests, expectedDigest{header: lower, want: want, hash: hasher})
	}

	if len(digests) == 0 {
		return body, nil
	}
	return &checksumReader{inner: body, digests: digests}, nil
}
