package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fakeyanss/luxi/internal/config"
)

const postTestAK = "ak"
const postTestSK = "sk"

func postSigningKey(secret, date, region string) []byte {
	k := hmacSHA([]byte("AWS4"+secret), date)
	k = hmacSHA(k, region)
	k = hmacSHA(k, "s3")
	return hmacSHA(k, "aws4_request")
}

func hmacSHA(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// postForm builds a browser-style multipart body and the matching policy
// fields. Callers can override individual fields before signing.
func postForm(t *testing.T, bucket, key, policyExtra string) (*bytes.Buffer, string, map[string]string) {
	t.Helper()
	policy := fmt.Sprintf(`{"expiration":%q,"conditions":[{"bucket":%q},["starts-with","$key","uploads/"],[`+
		`"content-length-range",1,1024],{"success_action_status":"201"},{"x-amz-meta-owner":"luxi"}%s]}`,
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339), bucket, policyExtra)
	encoded := base64.StdEncoding.EncodeToString([]byte(policy))
	date := time.Now().UTC().Format("20060102")
	credential := postTestAK + "/" + date + "/us-east-1/s3/aws4_request"
	signature := hex.EncodeToString(hmacSHA(postSigningKey(postTestSK, date, "us-east-1"), encoded))

	fields := map[string]string{
		"key":                   key,
		"policy":                encoded,
		"x-amz-algorithm":       "AWS4-HMAC-SHA256",
		"x-amz-credential":      credential,
		"x-amz-date":            time.Now().UTC().Format("20060102T150405Z"),
		"x-amz-signature":       signature,
		"x-amz-meta-owner":      "luxi",
		"success_action_status": "201",
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for name, value := range fields {
		_ = mw.WriteField(name, value)
	}
	part, err := mw.CreateFormFile("file", "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "hello post"); err != nil {
		t.Fatal(err)
	}
	mw.Close()
	return &buf, mw.FormDataContentType(), fields
}

func TestPostObjectUploadsWithSignedPolicy(t *testing.T) {
	srv := newTestServerWith(t, func(c *config.Config) {
		c.Server.SkipAuth = false
		c.Identities = []config.IdentityConfig{{AccessKey: postTestAK, SecretKey: postTestSK, AllowedBuckets: []string{"*"}}}
	})
	defer srv.Close()
	client := srv.Client()

	if status, body := doSigned(t, client, http.MethodPut, srv.URL+"/post-bucket", "", nil); status != http.StatusOK {
		t.Fatalf("CreateBucket = %d %s", status, body)
	}

	body, contentType, _ := postForm(t, "post-bucket", "uploads/${filename}", "")
	resp, err := client.Post(srv.URL+"/post-bucket", contentType, body)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST Object = %d %s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "<Key>uploads/hello.txt</Key>") {
		t.Fatalf("POST Object response = %s", raw)
	}
	if resp.Header.Get("ETag") == "" {
		t.Fatal("POST Object did not return an ETag")
	}

	status, got := doSigned(t, client, http.MethodGet, srv.URL+"/post-bucket/uploads/hello.txt", "", nil)
	if status != http.StatusOK || got != "hello post" {
		t.Fatalf("object after POST = %d %q", status, got)
	}

	// A key outside the policy prefix must be rejected.
	badBody, badType, _ := postForm(t, "post-bucket", "other/file.txt", "")
	resp, err = client.Post(srv.URL+"/post-bucket", badType, badBody)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "AccessDenied") {
		t.Fatalf("out-of-policy key = %d %s", resp.StatusCode, raw)
	}

	// A tampered signature must be rejected.
	body, _, fields := postForm(t, "post-bucket", "uploads/x.txt", "")
	fields["x-amz-signature"] = strings.Repeat("0", 64)
	var tampered bytes.Buffer
	mw := multipart.NewWriter(&tampered)
	for name, value := range fields {
		_ = mw.WriteField(name, value)
	}
	part, _ := mw.CreateFormFile("file", "x.txt")
	if _, err := io.WriteString(part, "hello post"); err != nil {
		t.Fatal(err)
	}
	mw.Close()
	resp, err = client.Post(srv.URL+"/post-bucket", mw.FormDataContentType(), &tampered)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "signature") {
		t.Fatalf("tampered signature = %d %s", resp.StatusCode, raw)
	}
}
