package api

import (
	"net"
	"net/http"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// requestScope resolves the bucket and object key from either S3 addressing
// form. With a non-empty virtual-host allowlist, a Host such as
// bucket.s3.example.com is treated as virtual-host-style: the bucket comes
// from the leftmost label(s) and the whole path is the key. Any other Host
// keeps the existing path-style interpretation. DNS and TLS wildcard setup
// are deployment concerns and are deliberately not handled here.
func requestScope(r *http.Request, domains []string) (bucket, escapedKey string, virtual bool, serr *contracts.S3Error) {
	path := r.URL.EscapedPath()
	if len(domains) > 0 {
		host := r.Host
		if host == "" {
			host = r.URL.Host
		}
		name := hostnameWithoutPort(host)

		// Longest suffix wins so nested allowlist entries stay predictable.
		var matched string
		for _, domain := range domains {
			if name == domain || strings.HasSuffix(name, "."+domain) {
				if len(domain) > len(matched) {
					matched = domain
				}
			}
		}

		if matched != "" && name != matched {
			prefix := name[:len(name)-len(matched)-1]
			if err := contracts.ValidateBucketName(prefix); err != nil {
				return "", "", true, contracts.InvalidBucketName(prefix)
			}
			return prefix, strings.TrimPrefix(path, "/"), true, nil
		}
	}

	if path == "" || path == "/" {
		return "", "", false, nil
	}
	rest := strings.TrimPrefix(path, "/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 1 || parts[1] == "" {
		return parts[0], "", false, nil
	}
	return parts[0], parts[1], false, nil
}

func hostnameWithoutPort(hostport string) string {
	host := strings.TrimSpace(hostport)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}
