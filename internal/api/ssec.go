package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// SSE-C is implemented entirely in this layer: the gateway encrypts on the way
// in and decrypts on the way out, so backends only ever see ciphertext plus a
// few reserved metadata keys. The client key is never persisted; only its MD5
// (which the client also sends) and the per-object IV are stored.
const (
	sseAlgorithmAES256 = "AES256"

	sseMetaAlgorithm = "luxi-sse-c-algorithm"
	sseMetaIV        = "luxi-sse-c-iv"
	sseMetaKeyMD5    = "luxi-sse-c-key-md5"
)

type ssecKey struct {
	key    []byte
	keyMD5 string // base64, as sent by the client
}

// parseSSECKey extracts and validates the SSE-C headers. prefix lets the same
// parser handle the copy-source variants. A nil key with a nil error means the
// request did not ask for SSE-C.
func parseSSECKey(h http.Header, prefix string) (*ssecKey, *contracts.S3Error) {
	algo := h.Get(prefix + "X-Amz-Server-Side-Encryption-Customer-Algorithm")
	rawKey := h.Get(prefix + "X-Amz-Server-Side-Encryption-Customer-Key")
	rawMD5 := h.Get(prefix + "X-Amz-Server-Side-Encryption-Customer-Key-Md5")
	if algo == "" && rawKey == "" && rawMD5 == "" {
		return nil, nil
	}
	if algo != sseAlgorithmAES256 {
		return nil, contracts.InvalidArgument("SSE-C algorithm must be AES256")
	}
	if rawKey == "" || rawMD5 == "" {
		return nil, contracts.InvalidArgument("SSE-C requires both the customer key and its MD5")
	}
	key, err := base64.StdEncoding.DecodeString(rawKey)
	if err != nil || len(key) != 32 {
		return nil, contracts.InvalidArgument("SSE-C customer key must be 32 bytes of base64")
	}
	sum := md5.Sum(key)
	expected := base64.StdEncoding.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(expected), []byte(rawMD5)) != 1 {
		return nil, contracts.InvalidArgument("SSE-C customer key MD5 does not match the key")
	}
	return &ssecKey{key: key, keyMD5: expected}, nil
}

// stripInternalMeta removes reserved metadata so a client cannot forge the
// encryption markers through x-amz-meta-*.
func stripInternalMeta(meta map[string]string) map[string]string {
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		if strings.HasPrefix(strings.ToLower(k), "luxi-sse-c-") {
			continue
		}
		out[k] = v
	}
	return out
}

func ssecFromMeta(meta map[string]string) (iv []byte, keyMD5 string, ok bool, serr *contracts.S3Error) {
	algo := meta[sseMetaAlgorithm]
	if algo == "" {
		return nil, "", false, nil
	}
	if algo != sseAlgorithmAES256 {
		return nil, "", false, contracts.InternalError("object carries an unknown SSE-C algorithm")
	}
	rawIV, err := base64.StdEncoding.DecodeString(meta[sseMetaIV])
	if err != nil || len(rawIV) != aes.BlockSize {
		return nil, "", false, contracts.InternalError("object carries a malformed SSE-C IV")
	}
	return rawIV, meta[sseMetaKeyMD5], true, nil
}

func sseBlock(key []byte) (cipher.Block, *contracts.S3Error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, contracts.InvalidArgument("SSE-C customer key cannot be used with AES-256")
	}
	return block, nil
}

// ctrStreamAt returns the AES-CTR keystream positioned at a byte offset, which
// is what makes ranged reads of an encrypted object possible.
func ctrStreamAt(block cipher.Block, iv []byte, offset int64) cipher.Stream {
	counter := make([]byte, aes.BlockSize)
	copy(counter, iv)
	carry := uint64(offset / aes.BlockSize)
	for i := aes.BlockSize - 1; i >= 0 && carry > 0; i-- {
		sum := uint64(counter[i]) + carry&0xff
		counter[i] = byte(sum)
		carry = carry>>8 + sum>>8
	}
	stream := cipher.NewCTR(block, counter)
	if rem := int(offset % aes.BlockSize); rem > 0 {
		discard := make([]byte, rem)
		stream.XORKeyStream(discard, discard)
	}
	return stream
}

func randomIV() ([]byte, *contracts.S3Error) {
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return nil, contracts.InternalError("unable to generate an SSE-C IV")
	}
	return iv, nil
}

// encryptReader applies the keystream in place; the buffer belongs to the
// caller and is handed to the backend immediately afterwards.
type encryptReader struct {
	inner io.Reader
	s     cipher.Stream
}

func (e *encryptReader) Read(p []byte) (int, error) {
	n, err := e.inner.Read(p)
	if n > 0 {
		e.s.XORKeyStream(p[:n], p[:n])
	}
	return n, err
}

func decryptBody(body io.ReadCloser, block cipher.Block, iv []byte, offset int64) io.ReadCloser {
	return &decryptReadCloser{inner: body, reader: &cipher.StreamReader{S: ctrStreamAt(block, iv, offset), R: body}}
}

type decryptReadCloser struct {
	inner  io.ReadCloser
	reader io.Reader
}

func (d *decryptReadCloser) Read(p []byte) (int, error) { return d.reader.Read(p) }
func (d *decryptReadCloser) Close() error               { return d.inner.Close() }

func rangeStart(contentRange string) int64 {
	// Format: bytes start-end/total
	fields := strings.Fields(contentRange)
	if len(fields) < 2 {
		return 0
	}
	first, _, _ := strings.Cut(fields[1], "-")
	start, _ := strconv.ParseInt(first, 10, 64)
	return start
}

func setSSECResponseHeaders(w http.ResponseWriter, key *ssecKey) {
	if key == nil {
		return
	}
	w.Header().Set("x-amz-server-side-encryption-customer-algorithm", sseAlgorithmAES256)
	w.Header().Set("x-amz-server-side-encryption-customer-key-MD5", key.keyMD5)
}

// requireSSEC checks that an encrypted object is only served when the client
// supplied the key that created it.
func requireSSEC(info contracts.ObjectInfo, key *ssecKey) ([]byte, cipher.Block, *contracts.S3Error) {
	iv, storedMD5, encrypted, serr := ssecFromMeta(info.UserMeta)
	if serr != nil {
		return nil, nil, serr
	}
	if !encrypted {
		if key != nil {
			return nil, nil, contracts.InvalidRequest("the object was not stored with SSE-C")
		}
		return nil, nil, nil
	}
	if key == nil {
		return nil, nil, contracts.InvalidRequest("the object was stored with SSE-C and requires the customer key")
	}
	if storedMD5 != "" && subtle.ConstantTimeCompare([]byte(storedMD5), []byte(key.keyMD5)) != 1 {
		return nil, nil, contracts.InvalidRequest("the SSE-C customer key does not match the object")
	}
	block, serr := sseBlock(key.key)
	if serr != nil {
		return nil, nil, serr
	}
	return iv, block, nil
}
