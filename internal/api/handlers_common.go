package api

import (
	"encoding/xml"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
)

type conditions struct {
	ifMatch           string
	ifNoneMatch       string
	ifModifiedSince   *time.Time
	ifUnmodifiedSince *time.Time
}

func parseConditions(r *http.Request) (conditions, *contracts.S3Error) {
	var c conditions
	c.ifMatch = r.Header.Get("If-Match")
	c.ifNoneMatch = r.Header.Get("If-None-Match")
	for _, item := range []struct {
		name string
		dst  **time.Time
	}{
		{"If-Modified-Since", &c.ifModifiedSince},
		{"If-Unmodified-Since", &c.ifUnmodifiedSince},
	} {
		raw := r.Header.Get(item.name)
		if raw == "" {
			continue
		}
		t, err := http.ParseTime(raw)
		if err != nil {
			return c, contracts.InvalidArgument(item.name + " is not a valid HTTP date")
		}
		*item.dst = &t
	}
	return c, nil
}

func parseCopySourceConditions(header http.Header) (conditions, *contracts.S3Error) {
	var c conditions
	c.ifMatch = header.Get("x-amz-copy-source-if-match")
	c.ifNoneMatch = header.Get("x-amz-copy-source-if-none-match")
	for _, item := range []struct {
		name string
		dst  **time.Time
	}{
		{"x-amz-copy-source-if-modified-since", &c.ifModifiedSince},
		{"x-amz-copy-source-if-unmodified-since", &c.ifUnmodifiedSince},
	} {
		raw := header.Get(item.name)
		if raw == "" {
			continue
		}
		t, err := http.ParseTime(raw)
		if err != nil {
			return c, contracts.InvalidArgument(item.name + " is not a valid HTTP date")
		}
		*item.dst = &t
	}
	return c, nil
}

// applyCopyConditions applies copy-source conditions with copy semantics: a
// matching If-None-Match is a precondition failure, not a 304.
func applyCopyConditions(info contracts.ObjectInfo, c conditions) *contracts.S3Error {
	matched := func(value string) bool {
		return value == "*" || strings.Trim(value, `"`) == strings.Trim(info.ETag, `"`)
	}
	if c.ifMatch != "" && !matched(c.ifMatch) {
		return contracts.PreconditionFailed("x-amz-copy-source-if-match condition failed")
	}
	if c.ifNoneMatch != "" && matched(c.ifNoneMatch) {
		return contracts.PreconditionFailed("x-amz-copy-source-if-none-match condition failed")
	}
	if c.ifModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(c.ifModifiedSince.Truncate(time.Second)) {
		return contracts.PreconditionFailed("x-amz-copy-source-if-modified-since condition failed")
	}
	if c.ifUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(c.ifUnmodifiedSince.Truncate(time.Second)) {
		return contracts.PreconditionFailed("x-amz-copy-source-if-unmodified-since condition failed")
	}
	return nil
}

func applyConditions(info contracts.ObjectInfo, c conditions, cap contracts.Capability) *contracts.S3Error {
	matched := func(value string) bool {
		return value == "*" || strings.Trim(value, `"`) == strings.Trim(info.ETag, `"`)
	}
	if c.ifMatch != "" && !matched(c.ifMatch) {
		return contracts.PreconditionFailed("If-Match condition failed")
	}
	if c.ifNoneMatch != "" && matched(c.ifNoneMatch) {
		return contracts.NewS3Error("NotModified", "If-None-Match condition matched", http.StatusNotModified)
	}
	if c.ifModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(c.ifModifiedSince.Truncate(time.Second)) {
		return contracts.NewS3Error("NotModified", "resource has not been modified", http.StatusNotModified)
	}
	if c.ifUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(c.ifUnmodifiedSince.Truncate(time.Second)) {
		return contracts.PreconditionFailed("If-Unmodified-Since condition failed")
	}
	if (c.ifMatch != "" || c.ifNoneMatch != "" || c.ifModifiedSince != nil || c.ifUnmodifiedSince != nil) && !cap.Conditional {
		return contracts.NotImplemented("conditional requests are not supported by this backend")
	}
	return nil
}

func parseRangeHeader(raw string) (*contracts.RangeSpec, *contracts.S3Error) {
	if !strings.HasPrefix(raw, "bytes=") {
		return nil, contracts.InvalidRange("range must use the bytes unit")
	}
	value := strings.TrimPrefix(raw, "bytes=")
	if strings.Contains(value, ",") {
		return nil, contracts.InvalidArgument("multiple byte ranges are not supported")
	}
	if strings.HasPrefix(value, "-") {
		n, err := strconv.ParseInt(value[1:], 10, 64)
		if err != nil || n <= 0 {
			return nil, contracts.InvalidRange("invalid suffix range")
		}
		return &contracts.RangeSpec{End: n, Suffix: true}, nil
	}
	parts := strings.SplitN(value, "-", 2)
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 {
		return nil, contracts.InvalidRange("invalid range start")
	}
	end := int64(-1)
	if len(parts) == 2 && parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || end < start {
			return nil, contracts.InvalidRange("invalid range end")
		}
	}
	return &contracts.RangeSpec{Start: start, End: end}, nil
}

func writeObjectHeaders(w http.ResponseWriter, info contracts.ObjectInfo, status int, length int64) {
	if info.ETag != "" {
		w.Header().Set("ETag", info.ETag)
	}
	if info.ContentType != "" {
		w.Header().Set("Content-Type", info.ContentType)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if info.ContentMD5 != "" {
		w.Header().Set("Content-MD5", info.ContentMD5)
	}
	w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("x-amz-storage-class", info.StorageClass)
	for k, v := range info.UserMeta {
		if strings.HasPrefix(strings.ToLower(k), "luxi-sse-c-") {
			continue
		}
		w.Header().Set(http.CanonicalHeaderKey("x-amz-meta-"+k), v)
	}
	_ = status
}

func rangeLength(contentRange string) int64 {
	// Format: bytes start-end/total
	fields := strings.Fields(contentRange)
	if len(fields) < 2 {
		return 0
	}
	bounds := strings.SplitN(fields[1], "-", 2)
	if len(bounds) != 2 {
		return 0
	}
	end := strings.SplitN(bounds[1], "/", 2)[0]
	start, _ := strconv.ParseInt(bounds[0], 10, 64)
	last, _ := strconv.ParseInt(end, 10, 64)
	return last - start + 1
}

func decodeXML(body io.Reader, target any) error {
	dec := xml.NewDecoder(body)
	return dec.Decode(target)
}

// requestContentLength returns the decoded payload length. AWS SDK clients
// using aws-chunked set x-amz-decoded-content-length because the HTTP
// Content-Length describes the signed chunk envelope, not the object data.
func requestContentLength(r *http.Request) int64 {
	if strings.Contains(strings.ToLower(r.Header.Get("Content-Encoding")), "aws-chunked") {
		raw := r.Header.Get("X-Amz-Decoded-Content-Length")
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			return n
		}
		return -1
	}
	return r.ContentLength
}

func putOptionsFromHeaders(header http.Header) contracts.PutObjectOptions {
	meta := make(map[string]string)
	const prefix = "X-Amz-Meta-"
	for name := range header {
		if strings.HasPrefix(name, prefix) {
			key := strings.ToLower(strings.TrimPrefix(name, prefix))
			meta[key] = header.Get(name)
		}
	}
	return contracts.PutObjectOptions{
		ContentType:  header.Get("Content-Type"),
		ContentMD5:   header.Get("Content-MD5"),
		UserMeta:     meta,
		StorageClass: header.Get("x-amz-storage-class"),
	}
}
