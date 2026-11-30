package webdav

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/domain"
)

var testModTime = time.Date(2024, 3, 5, 10, 30, 0, 0, time.UTC)

type davFile struct {
	data   []byte
	header http.Header
}

// fakeDAV is a small in-memory WebDAV server. It deliberately uses a lowercase
// custom namespace prefix in PROPFIND responses to verify that the backend
// matches XML elements by local name rather than by a fixed prefix.
type fakeDAV struct {
	mu          sync.Mutex
	dirs        map[string]bool
	files       map[string]*davFile
	requireAuth bool
}

func newFakeDAV(requireAuth bool) *fakeDAV {
	return &fakeDAV{
		dirs:        map[string]bool{"/dav": true},
		files:       make(map[string]*davFile),
		requireAuth: requireAuth,
	}
}

func (f *fakeDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.requireAuth {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "davuser" || pass != "davpass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="dav"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	p := r.URL.Path
	f.mu.Lock()
	defer f.mu.Unlock()

	switch r.Method {
	case "MKCOL":
		if f.dirs[p] || f.files[p] != nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		f.dirs[p] = true
		w.WriteHeader(http.StatusCreated)

	case "HEAD":
		if file := f.files[p]; file != nil {
			applyFileHeaders(w.Header(), file)
			w.WriteHeader(http.StatusOK)
			return
		}
		if f.dirs[p] {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)

	case "GET":
		file := f.files[p]
		if file == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		applyFileHeaders(w.Header(), file)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(file.data)

	case "PUT":
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		h := r.Header.Clone()
		h.Set("ETag", fmt.Sprintf(`"etag-%d"`, len(f.files)+1))
		h.Set("Last-Modified", testModTime.Format(http.TimeFormat))
		f.files[p] = &davFile{data: data, header: h}
		applyFileHeaders(w.Header(), f.files[p])
		w.WriteHeader(http.StatusCreated)

	case "DELETE":
		if f.files[p] != nil {
			delete(f.files, p)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if f.dirs[p] {
			for q := range f.files {
				if isChild(q, p) {
					w.WriteHeader(http.StatusConflict)
					return
				}
			}
			for q := range f.dirs {
				if q != p && isChild(q, p) {
					w.WriteHeader(http.StatusConflict)
					return
				}
			}
			delete(f.dirs, p)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)

	case "PROPFIND":
		if !f.dirs[p] && f.files[p] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		paths := []string{p}
		if r.Header.Get("Depth") == "1" && f.dirs[p] {
			var children []string
			for q := range f.dirs {
				if q != p && isChild(q, p) {
					children = append(children, q)
				}
			}
			for q := range f.files {
				if isChild(q, p) {
					children = append(children, q)
				}
			}
			sort.Strings(children)
			paths = append(paths, children...)
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, f.multistatus(paths))

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeDAV) multistatus(paths []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`)
	for _, p := range paths {
		isDir := f.dirs[p]
		b.WriteString(`<d:response><d:href>`)
		b.WriteString(xmlEscape((&url.URL{Path: p}).EscapedPath()))
		b.WriteString(`</d:href><d:propstat><d:prop>`)
		if isDir {
			b.WriteString(`<d:resourcetype><d:collection/></d:resourcetype><d:getcontentlength>0</d:getcontentlength><d:getetag>"dir-etag"</d:getetag>`)
		} else {
			b.WriteString(`<d:resourcetype/><d:getcontentlength>`)
			b.WriteString(strconv.Itoa(len(f.files[p].data)))
			b.WriteString(`</d:getcontentlength><d:getetag>`)
			b.WriteString(xmlEscape(f.files[p].header.Get("ETag")))
			b.WriteString(`</d:getetag>`)
		}
		b.WriteString(`<d:getlastmodified>`)
		b.WriteString(testModTime.Format(http.TimeFormat))
		b.WriteString(`</d:getlastmodified></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	}
	b.WriteString(`</d:multistatus>`)
	return b.String()
}

func applyFileHeaders(h http.Header, f *davFile) {
	h.Set("Content-Type", f.header.Get("Content-Type"))
	h.Set("ETag", f.header.Get("ETag"))
	h.Set("Last-Modified", f.header.Get("Last-Modified"))
	h.Set("Content-Length", strconv.Itoa(len(f.data)))
}

func isChild(path, parent string) bool {
	if parent == "/" {
		return strings.HasPrefix(path, "/") && path != "/"
	}
	return strings.HasPrefix(path, parent+"/")
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func newServer(t *testing.T, requireAuth bool) (*fakeDAV, *httptest.Server) {
	t.Helper()
	f := newFakeDAV(requireAuth)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func newBackend(t *testing.T, srv *httptest.Server, user, pass string) *Backend {
	t.Helper()
	b, err := New(srv.URL+"/dav", user, pass)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	return b
}

func assertS3Code(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected S3 error %q, got nil", code)
	}
	var serr *domain.S3Error
	if !errors.As(err, &serr) {
		t.Fatalf("expected *domain.S3Error, got %T: %v", err, err)
	}
	if serr.Code != code {
		t.Fatalf("expected error code %q, got %q (%v)", code, serr.Code, serr)
	}
}

func TestNew(t *testing.T) {
	if _, err := New("", "", ""); err == nil {
		t.Fatal("expected error for empty endpoint")
	}
	if _, err := New("ftp://example.com/dav", "", ""); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
	if _, err := New("http://example.com/dav?x=1", "", ""); err == nil {
		t.Fatal("expected error for endpoint with query")
	}
	b, err := New("http://example.com/dav/", "u", "p")
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	if b.origin != "http://example.com" || b.basePath != "dav" {
		t.Fatalf("unexpected endpoint split: origin=%q basePath=%q", b.origin, b.basePath)
	}
}

func TestCapability(t *testing.T) {
	b, err := New("http://example.com", "", "")
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	want := contracts.Capability{
		CreateBucket:  true,
		DeleteBucket:  true,
		Range:         false,
		Conditional:   false,
		Copy:          false,
		DeleteMulti:   false,
		Multipart:     false,
		ListDelimiter: false,
		PresignProxy:  false,
	}
	if got := b.Capability(); got != want {
		t.Fatalf("Capability() = %+v, want %+v", got, want)
	}
}

func TestBucketLifecycle(t *testing.T) {
	_, srv := newServer(t, false)
	b := newBackend(t, srv, "", "")
	ctx := context.Background()

	if err := b.CreateBucket(ctx, "bucket-one"); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if err := b.HeadBucket(ctx, "bucket-one"); err != nil {
		t.Fatalf("HeadBucket: %v", err)
	}
	assertS3Code(t, b.CreateBucket(ctx, "bucket-one"), "BucketAlreadyExists")

	if err := b.CreateBucket(ctx, "bucket-three"); err != nil {
		t.Fatalf("CreateBucket second: %v", err)
	}
	buckets, err := b.ListBuckets(ctx)
	if err != nil {
		t.Fatalf("ListBuckets: %v", err)
	}
	if len(buckets) != 2 || buckets[0].Name != "bucket-one" || buckets[1].Name != "bucket-three" {
		t.Fatalf("ListBuckets = %+v, want two sorted buckets", buckets)
	}
	if !buckets[0].CreationDate.Equal(testModTime) {
		t.Fatalf("CreationDate = %v, want %v", buckets[0].CreationDate, testModTime)
	}

	if _, err := b.PutObject(ctx, "bucket-one", "obj.txt", strings.NewReader("data"), contracts.PutObjectOptions{}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	assertS3Code(t, b.DeleteBucket(ctx, "bucket-one"), "BucketNotEmpty")
	if err := b.DeleteObject(ctx, "bucket-one", "obj.txt"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if err := b.DeleteBucket(ctx, "bucket-one"); err != nil {
		t.Fatalf("DeleteBucket: %v", err)
	}
	assertS3Code(t, b.HeadBucket(ctx, "bucket-one"), "NoSuchBucket")
	assertS3Code(t, b.DeleteBucket(ctx, "bucket-one"), "NoSuchBucket")
	assertS3Code(t, b.CreateBucket(ctx, "ab"), "InvalidBucketName")
}

func TestObjectLifecycle(t *testing.T) {
	_, srv := newServer(t, false)
	b := newBackend(t, srv, "", "")
	ctx := context.Background()
	if err := b.CreateBucket(ctx, "object-bucket"); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}

	info, err := b.PutObject(ctx, "object-bucket", "a.txt", strings.NewReader("hello"), contracts.PutObjectOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if info.Key != "a.txt" || info.Size != 5 || info.ContentType != "text/plain" {
		t.Fatalf("PutObject info = %+v", info)
	}
	if info.ETag == "" || !info.ModTime.Equal(testModTime) {
		t.Fatalf("PutObject metadata = %+v", info)
	}

	head, err := b.HeadObject(ctx, "object-bucket", "a.txt")
	if err != nil {
		t.Fatalf("HeadObject: %v", err)
	}
	if head.Size != 5 || head.ETag != info.ETag || head.ContentType != "text/plain" || !head.ModTime.Equal(testModTime) {
		t.Fatalf("HeadObject info = %+v, put info = %+v", head, info)
	}

	res, err := b.GetObject(ctx, "object-bucket", "a.txt", contracts.GetObjectRequest{})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	data, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil || string(data) != "hello" {
		t.Fatalf("GetObject body = %q, err = %v", data, err)
	}
	if res.Info.Size != 5 {
		t.Fatalf("GetObject info = %+v", res.Info)
	}

	if _, err := b.PutObject(ctx, "object-bucket", "b.txt", strings.NewReader("world!"), contracts.PutObjectOptions{}); err != nil {
		t.Fatalf("PutObject second: %v", err)
	}
	list, err := b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "object-bucket"})
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(list.Objects) != 2 || list.Objects[0].Key != "a.txt" || list.Objects[1].Key != "b.txt" {
		t.Fatalf("ListObjects = %+v", list)
	}
	if list.Objects[0].Size != 5 || list.Objects[1].Size != 6 {
		t.Fatalf("ListObjects sizes = %+v", list.Objects)
	}
	if list.IsTruncated || len(list.CommonPrefixes) != 0 {
		t.Fatalf("unexpected list flags: %+v", list)
	}

	prefixed, err := b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "object-bucket", Prefix: "b"})
	if err != nil {
		t.Fatalf("ListObjects prefix: %v", err)
	}
	if len(prefixed.Objects) != 1 || prefixed.Objects[0].Key != "b.txt" {
		t.Fatalf("prefixed list = %+v", prefixed)
	}

	page, err := b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "object-bucket", MaxKeys: 1})
	if err != nil {
		t.Fatalf("ListObjects max keys: %v", err)
	}
	if len(page.Objects) != 1 || page.Objects[0].Key != "a.txt" || !page.IsTruncated || page.NextContinuationToken == "" {
		t.Fatalf("first page = %+v", page)
	}
	next, err := b.ListObjects(ctx, contracts.ListObjectsRequest{
		Bucket:            "object-bucket",
		MaxKeys:           1,
		ContinuationToken: page.NextContinuationToken,
	})
	if err != nil {
		t.Fatalf("ListObjects next page: %v", err)
	}
	if len(next.Objects) != 1 || next.Objects[0].Key != "b.txt" || next.IsTruncated {
		t.Fatalf("second page = %+v", next)
	}
	if _, err := base64.URLEncoding.DecodeString(page.NextContinuationToken); err != nil {
		t.Fatalf("invalid continuation token: %v", err)
	}

	if err := b.DeleteObject(ctx, "object-bucket", "a.txt"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	_, err = b.GetObject(ctx, "object-bucket", "a.txt", contracts.GetObjectRequest{})
	assertS3Code(t, err, "NoSuchKey")
	_, err = b.HeadObject(ctx, "object-bucket", "a.txt")
	assertS3Code(t, err, "NoSuchKey")
	assertS3Code(t, b.DeleteObject(ctx, "object-bucket", "a.txt"), "NoSuchKey")
}

func TestListObjectsUnescapesHref(t *testing.T) {
	_, srv := newServer(t, false)
	b := newBackend(t, srv, "", "")
	ctx := context.Background()
	if err := b.CreateBucket(ctx, "url-bucket"); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if _, err := b.PutObject(ctx, "url-bucket", "sp ace.txt", strings.NewReader("x"), contracts.PutObjectOptions{}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	list, err := b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "url-bucket"})
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(list.Objects) != 1 || list.Objects[0].Key != "sp ace.txt" {
		t.Fatalf("ListObjects = %+v, want unescaped key", list)
	}
}

func TestUnsupportedOperations(t *testing.T) {
	b, err := New("http://example.com", "", "")
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	ctx := context.Background()
	checks := map[string]func() error{
		"CopyObject": func() error {
			_, err := b.CopyObject(ctx, "src", "key", "dst", "key", contracts.CopyObjectOptions{})
			return err
		},
		"CreateMultipartUpload": func() error {
			_, err := b.CreateMultipartUpload(ctx, "bucket", "key", contracts.PutObjectOptions{})
			return err
		},
		"UploadPart": func() error {
			_, err := b.UploadPart(ctx, "bucket", "key", "upload", 1, strings.NewReader("x"))
			return err
		},
		"CompleteMultipartUpload": func() error {
			_, err := b.CompleteMultipartUpload(ctx, "bucket", "key", "upload", nil)
			return err
		},
		"AbortMultipartUpload": func() error {
			return b.AbortMultipartUpload(ctx, "bucket", "key", "upload")
		},
		"ListParts": func() error {
			_, err := b.ListParts(ctx, "bucket", "key", "upload")
			return err
		},
		"ListMultipartUploads": func() error {
			_, err := b.ListMultipartUploads(ctx, "bucket")
			return err
		},
	}
	for name, check := range checks {
		t.Run(name, func(t *testing.T) {
			assertS3Code(t, check(), "NotImplemented")
		})
	}
}

func TestUnsupportedRequestFeatures(t *testing.T) {
	_, srv := newServer(t, false)
	b := newBackend(t, srv, "", "")
	ctx := context.Background()
	if err := b.CreateBucket(ctx, "feature-bucket"); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if _, err := b.PutObject(ctx, "feature-bucket", "key", strings.NewReader("x"), contracts.PutObjectOptions{}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	_, err := b.GetObject(ctx, "feature-bucket", "key", contracts.GetObjectRequest{
		Range: &contracts.RangeSpec{Start: 0, End: 0},
	})
	assertS3Code(t, err, "NotImplemented")
	_, err = b.ListObjects(ctx, contracts.ListObjectsRequest{Bucket: "feature-bucket", Delimiter: "/"})
	assertS3Code(t, err, "NotImplemented")
}

func TestBasicAuth(t *testing.T) {
	_, srv := newServer(t, true)
	b := newBackend(t, srv, "davuser", "davpass")
	ctx := context.Background()
	if err := b.CreateBucket(ctx, "auth-bucket"); err != nil {
		t.Fatalf("authenticated CreateBucket: %v", err)
	}

	noAuth := newBackend(t, srv, "", "")
	assertS3Code(t, noAuth.HeadBucket(ctx, "auth-bucket"), "AccessDenied")
	wrongAuth := newBackend(t, srv, "davuser", "wrong")
	assertS3Code(t, wrongAuth.HeadBucket(ctx, "auth-bucket"), "AccessDenied")
}

func TestErrorMappingNoBodyLeak(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusNotFound, "NoSuchBucket"},
		{http.StatusUnauthorized, "AccessDenied"},
		{http.StatusForbidden, "AccessDenied"},
		{http.StatusMethodNotAllowed, "NotImplemented"},
		{http.StatusNotImplemented, "NotImplemented"},
		{http.StatusInternalServerError, "InternalError"},
		{http.StatusTeapot, "InternalError"},
	}
	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "UPSTREAM-SECRET-DETAIL")
			}))
			defer srv.Close()
			b, err := New(srv.URL, "", "")
			if err != nil {
				t.Fatalf("New() error: %v", err)
			}
			err = b.HeadBucket(context.Background(), "bucket-one")
			assertS3Code(t, err, tc.want)
			if strings.Contains(err.Error(), "UPSTREAM-SECRET-DETAIL") {
				t.Fatalf("error leaked upstream body: %v", err)
			}
		})
	}
}

func TestMapStatusConflicts(t *testing.T) {
	cases := []struct {
		op     opKind
		status int
		want   string
	}{
		{opCreateBucket, http.StatusConflict, "BucketAlreadyExists"},
		{opCreateBucket, http.StatusMethodNotAllowed, "BucketAlreadyExists"},
		{opDeleteBucket, http.StatusConflict, "BucketNotEmpty"},
		{opObject, http.StatusNotFound, "NoSuchKey"},
		{opObject, http.StatusConflict, "InvalidRequest"},
	}
	for _, tc := range cases {
		err := mapStatus(tc.op, tc.status, "resource")
		assertS3Code(t, err, tc.want)
		if err.Error() == "" {
			t.Fatal("empty error message")
		}
	}
}
