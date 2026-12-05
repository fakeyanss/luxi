package local

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
)

const (
	maxSegmentBytes = 255
	maxRelPathBytes = 4096
	hashPrefix      = "_hash"
)

// Mapper converts S3 keys to relative filesystem paths. Data and metadata
// trees share this single mapper so they cannot drift apart.
type Mapper struct{}

// MapKey returns the relative path for a key and whether a hash fallback was
// used. A trailing slash denotes a directory-marker object and maps to the
// directory itself.
func (m Mapper) MapKey(key string) (string, bool, error) {
	if err := contracts.ValidateKey(key); err != nil {
		return "", false, err
	}
	trimmed := strings.TrimSuffix(key, "/")
	parts := strings.Split(trimmed, "/")
	escaped := make([]string, 0, len(parts))
	for _, part := range parts {
		e := escapeSegment(part)
		if len(e) > maxSegmentBytes {
			return hashPath(key), true, nil
		}
		escaped = append(escaped, e)
	}
	rel := strings.Join(escaped, "/")
	if len(rel) > maxRelPathBytes {
		return hashPath(key), true, nil
	}
	return rel, false, nil
}

// KeyFromRel is the inverse of MapKey. For hash-fallback paths the original
// key is read from metadata; without it the listing cannot recover the key.
func (m Mapper) KeyFromRel(rel string, meta *Meta) (string, error) {
	if strings.HasPrefix(rel, hashPrefix+"/") {
		if meta == nil || meta.Key == "" || !meta.Hashed {
			return "", fmt.Errorf("hash fallback path %q has no original key in metadata", rel)
		}
		return meta.Key, nil
	}
	parts := strings.Split(rel, "/")
	decoded := make([]string, 0, len(parts))
	for _, part := range parts {
		v, err := url.PathUnescape(part)
		if err != nil {
			return "", fmt.Errorf("decode path segment %q: %w", part, err)
		}
		if v == "" || v == "." || v == ".." {
			return "", fmt.Errorf("invalid path segment %q", part)
		}
		decoded = append(decoded, v)
	}
	key := strings.Join(decoded, "/")
	if meta != nil && meta.Dir {
		key += "/"
	}
	if err := contracts.ValidateKey(key); err != nil {
		return "", err
	}
	return key, nil
}

// MetaRel returns the relative path of the metadata entry for a data path.
func (m Mapper) MetaRel(rel string) string {
	return contracts.MetaDir + "/" + rel
}

func hashPath(key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return hashPrefix + "/" + h[:2] + "/" + h
}

func escapeSegment(segment string) string {
	var b strings.Builder
	for i := 0; i < len(segment); i++ {
		c := segment[i]
		if isSafeByte(c) {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

func isSafeByte(c byte) bool {
	return c >= 'a' && c <= 'z' ||
		c >= 'A' && c <= 'Z' ||
		c >= '0' && c <= '9' ||
		c == '-' || c == '_' || c == '.' || c == '~'
}
