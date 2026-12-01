package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/fakeyanss/luxi/internal/config"
)

func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func signedRequest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("X-Amz-Content-Sha256", hashHex(body))
	req.Header.Set("Content-Type", "text/plain")
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	creds := aws.Credentials{AccessKeyID: "luxi", SecretAccessKey: "luxi-secret-change-me"}
	err := signer.SignHTTP(context.Background(), creds, req, hashHex(body), "s3", "us-east-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestVerifyAcceptsSDKSignedRequest(t *testing.T) {
	cfg := config.Default()
	v := NewVerifier(cfg, "us-east-1")
	req := signedRequest(t, http.MethodPut, "http://luxi.test/my-bucket/a%20b.txt?x=1", "hello")

	result, serr := v.Verify(req)
	if serr != nil {
		t.Fatalf("Verify: %v", serr)
	}
	if result.Principal.AccessKey != "luxi" {
		t.Fatalf("unexpected identity %q", result.Principal.AccessKey)
	}
	got, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("body = %q", got)
	}
}

// boto3 / aws-cli sign bodies without including content-length in
// SignedHeaders. The Go SDK signer still injects it from Request.ContentLength,
// so the verifier must hide that field unless the client signed it.
func TestVerifyAcceptsUnsignedContentLength(t *testing.T) {
	cfg := config.Default()
	v := NewVerifier(cfg, "us-east-1")
	payload := "hello compat"
	req := httptest.NewRequest(http.MethodPut, "http://luxi.test/my-bucket/a.txt", strings.NewReader(payload))
	req.Header.Set("X-Amz-Content-Sha256", hashHex(payload))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("X-Amz-Checksum-Crc32", "4MPOAw==")
	req.Header.Set("X-Amz-Meta-Source", "compat")
	req.Header.Set("X-Amz-Sdk-Checksum-Algorithm", "CRC32")
	req.ContentLength = 0 // sign as boto3 does: no content-length in SignedHeaders

	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	creds := aws.Credentials{AccessKeyID: "luxi", SecretAccessKey: "luxi-secret-change-me"}
	if err := signer.SignHTTP(context.Background(), creds, req, hashHex(payload), "s3", "us-east-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(req.Header.Get("Authorization"), "content-length;") {
		t.Fatal("test setup: content-length must not be signed")
	}

	// The HTTP server sees the wire length after the client signed the request.
	req.ContentLength = int64(len(payload))
	result, serr := v.Verify(req)
	if serr != nil {
		t.Fatalf("Verify: %v", serr)
	}
	body, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != payload {
		t.Fatalf("body = %q", body)
	}
}

func TestVerifyRejectsTamperedSignature(t *testing.T) {
	cfg := config.Default()
	v := NewVerifier(cfg, "us-east-1")
	req := signedRequest(t, http.MethodGet, "http://luxi.test/my-bucket/a.txt", "")
	auth := req.Header.Get("Authorization")
	last := "0"
	if strings.HasSuffix(auth, "0") {
		last = "1"
	}
	req.Header.Set("Authorization", auth[:len(auth)-1]+last)

	if _, serr := v.Verify(req); serr == nil || serr.Code != "SignatureDoesNotMatch" {
		t.Fatalf("expected SignatureDoesNotMatch, got %v", serr)
	}
}

func TestVerifyRejectsPayloadTampering(t *testing.T) {
	cfg := config.Default()
	v := NewVerifier(cfg, "us-east-1")
	req := signedRequest(t, http.MethodPut, "http://luxi.test/my-bucket/a.txt", "hello")
	// Replace the body after signing while keeping the signed payload hash.
	req.Body = io.NopCloser(strings.NewReader("hello!"))
	result, serr := v.Verify(req)
	if serr != nil {
		t.Fatal(serr)
	}
	if _, err := io.ReadAll(result.Body); err == nil {
		t.Fatal("expected payload hash mismatch")
	}
}
