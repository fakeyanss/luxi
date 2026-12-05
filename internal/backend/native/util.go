package native

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/domain"
)

// CloneMeta copies user metadata so callers never mutate SDK-owned maps.
func CloneMeta(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// ValueOr returns fallback when value is empty.
func ValueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// FormatRange renders a normalized range as an HTTP Range header value.
func FormatRange(spec *contracts.RangeSpec) string {
	if spec == nil {
		return ""
	}
	if spec.Suffix {
		return fmt.Sprintf("bytes=-%d", spec.End)
	}
	if spec.End < 0 {
		return fmt.Sprintf("bytes=%d-", spec.Start)
	}
	return fmt.Sprintf("bytes=%d-%d", spec.Start, spec.End)
}

// ReaderSize reports a known payload length when the reader exposes one.
func ReaderSize(r io.Reader) int64 {
	if r == nil {
		return 0
	}
	switch v := r.(type) {
	case interface{ Len() int }:
		if n := int64(v.Len()); n >= 0 {
			return n
		}
	case interface{ Size() int64 }:
		if n := v.Size(); n >= 0 {
			return n
		}
	}
	return 0
}

// MakeObjectInfo builds a normalized DTO with a default storage class.
func MakeObjectInfo(key, etag, contentType, contentMD5 string, meta map[string]string,
	storageClass string, size int64, modTime time.Time) contracts.ObjectInfo {
	if modTime.IsZero() {
		modTime = time.Now()
	}
	return contracts.ObjectInfo{
		Key:          key,
		ETag:         etag,
		ContentType:  contentType,
		ContentMD5:   contentMD5,
		UserMeta:     CloneMeta(meta),
		StorageClass: ValueOr(storageClass, "STANDARD"),
		Size:         size,
		ModTime:      modTime,
	}
}

// CheckConditions enforces S3 copy-source preconditions against object
// metadata. The API layer performs the same check for GET/HEAD responses;
// CopyObject needs it here because the source is read internally.
func CheckConditions(info contracts.ObjectInfo, ifMatch, ifNoneMatch string,
	ifModifiedSince, ifUnmodifiedSince *time.Time) *domain.S3Error {
	matched := func(value string) bool {
		return value == "*" || strings.Trim(value, `"`) == strings.Trim(info.ETag, `"`)
	}
	if ifMatch != "" && !matched(ifMatch) {
		return domain.PreconditionFailed("If-Match condition failed")
	}
	if ifNoneMatch != "" && matched(ifNoneMatch) {
		return domain.NewS3Error("NotModified", "If-None-Match condition matched", http.StatusNotModified)
	}
	if ifModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(ifModifiedSince.Truncate(time.Second)) {
		return domain.NewS3Error("NotModified", "resource has not been modified", http.StatusNotModified)
	}
	if ifUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(ifUnmodifiedSince.Truncate(time.Second)) {
		return domain.PreconditionFailed("If-Unmodified-Since condition failed")
	}
	return nil
}
