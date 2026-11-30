package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/fakeyanss/luxi/internal/config"
)

func presignedRequest(t *testing.T, method, target string, expires time.Duration) (*http.Request, time.Time) {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	q := req.URL.Query()
	q.Set("X-Amz-Expires", strconv.FormatInt(int64(expires/time.Second), 10))
	req.URL.RawQuery = q.Encode()
	signTime := time.Now().UTC().Truncate(time.Second)
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	creds := aws.Credentials{AccessKeyID: "luxi", SecretAccessKey: "luxi-secret-change-me"}
	signedURI, _, err := signer.PresignHTTP(context.Background(), creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", signTime)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(signedURI)
	if err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRequest(method, parsed.String(), nil)
	out.Host = req.Host
	return out, signTime
}

func TestVerifyAcceptsSDKPresignedRequest(t *testing.T) {
	cfg := config.Default()
	v := NewVerifier(cfg, "us-east-1")
	req, _ := presignedRequest(t, http.MethodGet, "http://luxi.test/my-bucket/a%20b.txt?x=1", 5*time.Minute)

	result, serr := v.Verify(req)
	if serr != nil {
		t.Fatalf("Verify: %v", serr)
	}
	if result.Principal.AccessKey != "luxi" {
		t.Fatalf("unexpected identity %q", result.Principal.AccessKey)
	}
}

func TestVerifyRejectsTamperedPresignedQuery(t *testing.T) {
	cfg := config.Default()
	v := NewVerifier(cfg, "us-east-1")
	req, _ := presignedRequest(t, http.MethodGet, "http://luxi.test/my-bucket/a.txt?x=1", 5*time.Minute)
	q := req.URL.Query()
	q.Set("x", "2")
	req.URL.RawQuery = q.Encode()

	if _, serr := v.Verify(req); serr == nil || serr.Code != "SignatureDoesNotMatch" {
		t.Fatalf("expected SignatureDoesNotMatch, got %v", serr)
	}
}

func TestVerifyRejectsExpiredPresignedRequest(t *testing.T) {
	cfg := config.Default()
	v := NewVerifier(cfg, "us-east-1")
	req, signTime := presignedRequest(t, http.MethodGet, "http://luxi.test/my-bucket/a.txt", time.Minute)
	v.now = func() time.Time { return signTime.Add(2 * time.Minute) }

	if _, serr := v.Verify(req); serr == nil || serr.Code != "AccessDenied" {
		t.Fatalf("expected AccessDenied, got %v", serr)
	}
}
