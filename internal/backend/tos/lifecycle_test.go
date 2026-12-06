package tos

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

const s3LifecycleXML = `<?xml version="1.0" encoding="UTF-8"?>
<LifecycleConfiguration>
  <Rule>
    <ID>expire-logs</ID>
    <Filter><Prefix>logs/</Prefix></Filter>
    <Status>Enabled</Status>
    <Expiration><Days>30</Days></Expiration>
    <Transition><Days>7</Days><StorageClass>GLACIER</StorageClass></Transition>
    <AbortIncompleteMultipartUpload><DaysAfterInitiation>3</DaysAfterInitiation></AbortIncompleteMultipartUpload>
  </Rule>
</LifecycleConfiguration>`

const tosLifecycleJSON = `{"Rules":[
 {"ID":"expire-logs","Prefix":"logs/","Status":"Enabled",
  "Expiration":{"Days":30},
  "Transitions":[{"Days":7,"StorageClass":"ARCHIVE"}]}
]}`

func newTestBackend(t *testing.T, handler http.HandlerFunc) contracts.StorageBackend {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	backend, err := New(config.ProviderSpec{
		Endpoint:   srv.URL,
		Region:     "cn-beijing",
		AccessKey:  "ak",
		SecretKey:  "sk",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func TestLifecycleConversion(t *testing.T) {
	var forwarded string
	backend := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("lifecycle") == false {
			t.Errorf("upstream request misses the lifecycle query: %s", r.URL.RawQuery)
		}
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, tosLifecycleJSON)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			forwarded = string(body)
		}
	})

	sub, ok := backend.(contracts.BucketLifecycleBackend)
	if !ok {
		t.Fatal("tos backend does not expose the bucket lifecycle")
	}
	ctx := context.Background()

	result, err := sub.GetBucketLifecycle(ctx, "test-bucket")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(result.Body), "<Days>30</Days>") {
		t.Fatalf("lifecycle days were not rendered as S3 XML: %s", result.Body)
	}

	if err := sub.PutBucketLifecycle(ctx, "test-bucket", strings.NewReader(s3LifecycleXML)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"Prefix":"logs/"`,
		`"Expiration":{"Days":30}`,
		`"StorageClass":"ARCHIVE"`,
		`"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":3}`,
	} {
		if !strings.Contains(forwarded, want) {
			t.Fatalf("forwarded document misses %s:\n%s", want, forwarded)
		}
	}
}

func TestLifecycleUnsupportedRuleIsRejected(t *testing.T) {
	backend := newTestBackend(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("an unsupported rule must not reach the upstream service")
	})
	sub := backend.(contracts.BucketLifecycleBackend)
	doc := `<LifecycleConfiguration><Rule><ID>small</ID><Status>Enabled</Status>
  <Filter><ObjectSizeGreaterThan>1024</ObjectSizeGreaterThan></Filter>
  <Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`
	err := sub.PutBucketLifecycle(context.Background(), "test-bucket", strings.NewReader(doc))
	var s3err *contracts.S3Error
	if !errors.As(err, &s3err) || s3err.Status != http.StatusNotImplemented {
		t.Fatalf("want 501 unsupported, got %v", err)
	}
}
