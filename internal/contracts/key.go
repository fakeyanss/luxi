package contracts

import (
	"net/url"
	"strings"
	"unicode/utf8"
)

const (
	// MaxKeyBytes is the S3 object key length limit.
	MaxKeyBytes = 1024
	// MetaDir is the reserved first path segment for the metadata mirror tree.
	MetaDir = ".luxi_meta"
)

// ParseKey turns an escaped URL path (without the leading bucket segment)
// into a canonical object key. A single trailing slash is preserved as a
// directory-marker key.
func ParseKey(escaped string) (string, error) {
	if escaped == "" || escaped[0] == '/' {
		return "", InvalidArgument("object key must be a non-empty relative path")
	}
	parts := strings.Split(escaped, "/")
	trailingSlash := len(parts) > 1 && parts[len(parts)-1] == ""
	if trailingSlash {
		parts = parts[:len(parts)-1]
	}
	decoded := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return "", InvalidArgument("object key contains an empty path segment")
		}
		v, err := url.PathUnescape(part)
		if err != nil {
			return "", InvalidArgument("object key is not valid URL escaping")
		}
		decoded = append(decoded, v)
	}
	key := strings.Join(decoded, "/")
	if trailingSlash {
		key += "/"
	}
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	return key, nil
}

// ValidateKey checks the protocol-level constraints that are independent of
// any storage backend.
func ValidateKey(key string) error {
	if key == "" || len(key) > MaxKeyBytes || !utf8.ValidString(key) {
		return InvalidArgument("object key is empty, too long, or not valid UTF-8")
	}
	segments := strings.Split(strings.TrimSuffix(key, "/"), "/")
	for i, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return InvalidArgument("object key contains an empty, dot, or dot-dot path segment")
		}
		if i == 0 && seg == MetaDir {
			return InvalidArgument("object key uses the reserved metadata prefix")
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f {
				return InvalidArgument("object key contains a control character")
			}
		}
	}
	return nil
}

// IsDirectoryMarker reports whether key denotes a zero-byte directory object.
func IsDirectoryMarker(key string) bool {
	return strings.HasSuffix(key, "/")
}
