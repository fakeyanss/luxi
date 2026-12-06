// Package auth verifies the client side of the two trust chains: clients sign
// with luxi credentials, and luxi never forwards that Authorization header.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/fakeyanss/luxi/internal/checksum"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

const (
	authPrefix  = "AWS4-HMAC-SHA256 "
	emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	// The three aws-chunked payload modes. Current AWS SDKs default to a
	// trailing checksum, so the trailer variants are the common case, not an
	// exotic one.
	streamingSHA256          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	streamingSHA256Trailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	streamingUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"

	maxClockSkew = 15 * time.Minute
)

var hashRE = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// Principal is the authenticated identity plus its visible bucket set.
type Principal struct {
	AccessKey      string
	AllowedBuckets []string
	SkipAuth       bool
}

// CanAccessBucket enforces the identity whitelist even when skip_auth is on.
func (p Principal) CanAccessBucket(bucket string) bool {
	for _, allowed := range p.AllowedBuckets {
		if allowed == "*" || allowed == bucket {
			return true
		}
	}
	return false
}

// Result is the outcome of verification. Body is a possibly wrapped reader
// that validates the signed payload while the backend consumes it.
type Result struct {
	Principal Principal
	Body      io.ReadCloser
}

// Verifier validates SigV4 header authentication.
type Verifier struct {
	cfg    *config.Config
	region string
	now    func() time.Time
}

// NewVerifier builds a verifier. region is the service region advertised in
// the credential scope; the default config uses us-east-1.
func NewVerifier(cfg *config.Config, region string) *Verifier {
	if region == "" {
		region = "us-east-1"
	}
	return &Verifier{cfg: cfg, region: region, now: time.Now}
}

// Verify authenticates a request. It never forwards client credentials to a
// backend; only the returned identity is used for the local whitelist.
func (v *Verifier) Verify(r *http.Request) (Result, *contracts.S3Error) {
	if v.cfg.Server.SkipAuth {
		id := config.IdentityConfig{}
		if parts, err := parseAuthorization(r.Header.Get("Authorization")); err == nil {
			if found, ok := v.cfg.IdentityByKey(parts.AccessKey); ok {
				id = found
			}
		}
		if id.AccessKey == "" {
			if parts, err := parsePresignedQuery(r.URL.Query()); err == nil && parts != nil {
				if found, ok := v.cfg.IdentityByKey(parts.AccessKey); ok {
					id = found
				}
			}
		}
		if id.AccessKey == "" {
			id = v.cfg.Identities[0]
		}
		return Result{
			Principal: Principal{AccessKey: id.AccessKey, AllowedBuckets: id.AllowedBuckets, SkipAuth: true},
			Body:      r.Body,
		}, nil
	}

	if presignedAttempt(r.URL.Query()) {
		p, serr := parsePresignedQuery(r.URL.Query())
		if serr != nil {
			return Result{}, serr
		}
		return v.verifyPresigned(r, p)
	}

	parts, err := parseAuthorization(r.Header.Get("Authorization"))
	if err != nil {
		return Result{}, signatureMismatch(err.Error())
	}
	id, ok := v.cfg.IdentityByKey(parts.AccessKey)
	if !ok {
		return Result{}, signatureMismatch("unknown access key")
	}
	if parts.Service != "s3" || parts.Terminator != "aws4_request" {
		return Result{}, signatureMismatch("invalid credential scope")
	}
	if parts.Region != v.region {
		return Result{}, signatureMismatch("credential scope region does not match server region")
	}
	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		return Result{}, contracts.NewS3Error("AccessDenied", "x-amz-date header is required", http.StatusForbidden)
	}
	signTime, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return Result{}, contracts.NewS3Error("AccessDenied", "x-amz-date header is malformed", http.StatusForbidden)
	}
	if parts.Date != signTime.Format("20060102") {
		return Result{}, signatureMismatch("credential date does not match x-amz-date")
	}
	if delta := v.now().Sub(signTime); delta > maxClockSkew || delta < -maxClockSkew {
		return Result{}, contracts.NewS3Error("RequestTimeTooSkewed", "request time differs too much from server time", http.StatusForbidden)
	}

	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		payloadHash = emptySHA256
	}
	expected, err := v.expectedSignature(r, id, parts, payloadHash, signTime)
	if err != nil {
		return Result{}, contracts.NewS3Error("AccessDenied", "unable to calculate signature", http.StatusForbidden)
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(parts.Signature)) != 1 {
		return Result{}, signatureMismatch("signature does not match")
	}

	body, serr := v.wrapBody(r, parts, id, payloadHash)
	if serr != nil {
		return Result{}, serr
	}
	return Result{
		Principal: Principal{AccessKey: id.AccessKey, AllowedBuckets: id.AllowedBuckets},
		Body:      body,
	}, nil
}

const maxPresignExpires = 7 * 24 * time.Hour

var presignedQueryKeys = []string{
	"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date",
	"X-Amz-SignedHeaders", "X-Amz-Expires", "X-Amz-Signature",
}

// The SDK sets these while rebuilding a presigned URL. X-Amz-Expires is not
// among them: it must stay in the canonical query because the caller supplied
// it before signing.
var presignedGeneratedQueryKeys = []string{
	"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date",
	"X-Amz-SignedHeaders", "X-Amz-Signature",
}

type presignedParts struct {
	AccessKey    string
	Date         string
	Region       string
	Service      string
	Terminator   string
	SignedHeader string
	Signature    string
	Expires      time.Duration
	PayloadHash  string
	SignTime     time.Time
}

func presignedAttempt(q url.Values) bool {
	for _, key := range presignedQueryKeys {
		if q.Has(key) {
			return true
		}
	}
	return false
}

func parsePresignedQuery(q url.Values) (*presignedParts, *contracts.S3Error) {
	if !presignedAttempt(q) {
		return nil, nil
	}
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		return nil, signatureMismatch("unsupported presigned algorithm")
	}
	scope := strings.Split(q.Get("X-Amz-Credential"), "/")
	if len(scope) != 5 || scope[0] == "" {
		return nil, signatureMismatch("malformed presigned credential scope")
	}
	signTime, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if err != nil {
		return nil, contracts.NewS3Error("AccessDenied", "x-amz-date query parameter is malformed", http.StatusForbidden)
	}
	expiresSeconds, err := strconv.ParseInt(q.Get("X-Amz-Expires"), 10, 64)
	if err != nil || expiresSeconds <= 0 || time.Duration(expiresSeconds)*time.Second > maxPresignExpires {
		return nil, contracts.InvalidArgument("x-amz-expires must be between 1 and 604800 seconds")
	}
	signature := strings.ToLower(q.Get("X-Amz-Signature"))
	if !hashRE.MatchString(signature) || q.Get("X-Amz-SignedHeaders") == "" {
		return nil, signatureMismatch("missing presigned signature or signed headers")
	}
	payloadHash := q.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		payloadHash = "UNSIGNED-PAYLOAD"
	}
	return &presignedParts{
		AccessKey:    scope[0],
		Date:         scope[1],
		Region:       scope[2],
		Service:      scope[3],
		Terminator:   scope[4],
		SignedHeader: q.Get("X-Amz-SignedHeaders"),
		Signature:    signature,
		Expires:      time.Duration(expiresSeconds) * time.Second,
		PayloadHash:  payloadHash,
		SignTime:     signTime,
	}, nil
}

func (v *Verifier) verifyPresigned(r *http.Request, p *presignedParts) (Result, *contracts.S3Error) {
	id, ok := v.cfg.IdentityByKey(p.AccessKey)
	if !ok {
		return Result{}, signatureMismatch("unknown access key")
	}
	if p.Service != "s3" || p.Terminator != "aws4_request" || p.Region != v.region {
		return Result{}, signatureMismatch("invalid presigned credential scope")
	}
	if delta := v.now().Sub(p.SignTime); delta > maxClockSkew || delta < -maxClockSkew {
		return Result{}, contracts.NewS3Error("RequestTimeTooSkewed", "presigned request time differs too much from server time", http.StatusForbidden)
	}
	if v.now().After(p.SignTime.Add(p.Expires)) {
		return Result{}, contracts.NewS3Error("AccessDenied", "presigned request has expired", http.StatusForbidden)
	}

	clone := r.Clone(r.Context())
	clone.Header = make(http.Header)
	clone.Host = r.Host
	clone.ContentLength = contentLengthForSigning(r, p.SignedHeader)
	for _, name := range strings.Split(p.SignedHeader, ";") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || name == "host" {
			continue
		}
		values := r.Header.Values(name)
		if len(values) > 0 {
			clone.Header[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
		}
	}
	q := clone.URL.Query()
	for _, key := range presignedGeneratedQueryKeys {
		q.Del(key)
	}
	clone.URL.RawQuery = q.Encode()

	signer := v4.NewSigner(func(o *v4.SignerOptions) {
		o.DisableURIPathEscaping = true
	})
	creds := aws.Credentials{AccessKeyID: id.AccessKey, SecretAccessKey: id.SecretKey}
	signedURI, _, err := signer.PresignHTTP(context.Background(), creds, clone, p.PayloadHash, "s3", p.Region, p.SignTime)
	if err != nil {
		return Result{}, contracts.NewS3Error("AccessDenied", "unable to calculate presigned signature", http.StatusForbidden)
	}
	parsed, err := url.Parse(signedURI)
	if err != nil {
		return Result{}, contracts.NewS3Error("AccessDenied", "unable to parse presigned signature", http.StatusForbidden)
	}
	expected := strings.ToLower(parsed.Query().Get("X-Amz-Signature"))
	if subtle.ConstantTimeCompare([]byte(expected), []byte(p.Signature)) != 1 {
		return Result{}, signatureMismatch("presigned signature does not match")
	}
	return Result{
		Principal: Principal{AccessKey: id.AccessKey, AllowedBuckets: id.AllowedBuckets},
		Body:      r.Body,
	}, nil
}

// contentLengthForSigning exposes Request.ContentLength to the AWS Go signer
// only when the client actually signed that header. The signer always derives
// content-length from the request field and ignores the header map; boto3 and
// the AWS CLI omit content-length from SignedHeaders, while older SDKs include
// it. Missing this distinction makes every signed body upload fail.
func contentLengthForSigning(r *http.Request, signedHeaders string) int64 {
	for _, name := range strings.Split(signedHeaders, ";") {
		if strings.EqualFold(strings.TrimSpace(name), "content-length") {
			return r.ContentLength
		}
	}
	return 0
}

type authParts struct {
	AccessKey        string
	Date             string
	Region           string
	Service          string
	Terminator       string
	SignedHeaderList string
	Signature        string
}

func parseAuthorization(value string) (authParts, error) {
	var p authParts
	if !strings.HasPrefix(value, authPrefix) {
		return p, fmt.Errorf("unsupported authorization scheme")
	}
	fields := make(map[string]string)
	for _, item := range strings.Split(strings.TrimPrefix(value, authPrefix), ",") {
		key, val, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			return p, fmt.Errorf("malformed authorization header")
		}
		fields[key] = val
	}
	credential := fields["Credential"]
	scope := strings.Split(credential, "/")
	if len(scope) != 5 || scope[0] == "" {
		return p, fmt.Errorf("malformed credential scope")
	}
	p.AccessKey, p.Date, p.Region, p.Service, p.Terminator = scope[0], scope[1], scope[2], scope[3], scope[4]
	p.SignedHeaderList = fields["SignedHeaders"]
	p.Signature = strings.ToLower(fields["Signature"])
	if p.SignedHeaderList == "" || !hashRE.MatchString(p.Signature) {
		return p, fmt.Errorf("missing signed headers or signature")
	}
	return p, nil
}

// expectedSignature rebuilds an equivalent request containing only signed
// headers and lets the AWS SDK produce the canonical SigV4 signature. S3 does
// not normalize URI paths, hence DisableURIPathEscaping.
func (v *Verifier) expectedSignature(r *http.Request, id config.IdentityConfig, p authParts, payloadHash string, signTime time.Time) (string, error) {
	clone := r.Clone(r.Context())
	clone.Header = make(http.Header)
	clone.Host = r.Host
	clone.ContentLength = contentLengthForSigning(r, p.SignedHeaderList)
	for _, name := range strings.Split(p.SignedHeaderList, ";") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || name == "host" {
			continue
		}
		values := r.Header.Values(name)
		canonical := http.CanonicalHeaderKey(name)
		if len(values) == 0 {
			clone.Header[canonical] = []string{""}
			continue
		}
		// The SDK signer overwrites canonical keys (notably X-Amz-Date), so
		// copied headers must use canonical keys to avoid duplicate values.
		clone.Header[canonical] = append([]string(nil), values...)
	}
	clone.Header.Del("Authorization")
	clone.URL.RawQuery = r.URL.RawQuery

	signer := v4.NewSigner(func(o *v4.SignerOptions) {
		o.DisableURIPathEscaping = true
	})
	creds := aws.Credentials{AccessKeyID: id.AccessKey, SecretAccessKey: id.SecretKey}
	if err := signer.SignHTTP(context.Background(), creds, clone, payloadHash, "s3", p.Region, signTime); err != nil {
		return "", err
	}
	raw, err := v4.GetSignedRequestSignature(clone)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func (v *Verifier) wrapBody(r *http.Request, p authParts, id config.IdentityConfig, payloadHash string) (io.ReadCloser, *contracts.S3Error) {
	if r.Body == nil {
		return http.NoBody, nil
	}
	switch payloadHash {
	case streamingSHA256:
		key := signingKey(id.SecretKey, p.Date, p.Region)
		return newChunkedReader(r.Body, chunkSigned, key, p.Signature, streamScope(p), r.Header.Get("X-Amz-Date"), "")
	case streamingSHA256Trailer:
		key := signingKey(id.SecretKey, p.Date, p.Region)
		return newChunkedReader(r.Body, chunkSignedTrailer, key, p.Signature, streamScope(p), r.Header.Get("X-Amz-Date"), trailingChecksumAlgorithm(r.Header))
	case streamingUnsignedTrailer:
		return newChunkedReader(r.Body, chunkUnsignedTrailer, nil, "", "", "", trailingChecksumAlgorithm(r.Header))
	case "UNSIGNED-PAYLOAD":
		return r.Body, nil
	default:
		if strings.HasPrefix(payloadHash, "STREAMING-") {
			return nil, contracts.InvalidArgument("unsupported x-amz-content-sha256 streaming mode")
		}
		if !hashRE.MatchString(payloadHash) {
			return r.Body, nil
		}
		want, err := hex.DecodeString(payloadHash)
		if err != nil {
			return r.Body, nil
		}
		return &verifyingReadCloser{inner: r.Body, want: want}, nil
	}
}

func streamScope(p authParts) string {
	return p.Date + "/" + p.Region + "/s3/aws4_request"
}

// trailingChecksumAlgorithm returns the algorithm announced for a trailing
// checksum. x-amz-trailer carries the header name; x-amz-sdk-checksum-algorithm
// carries the bare algorithm. Both are set by the AWS SDKs.
func trailingChecksumAlgorithm(header http.Header) string {
	if name := header.Get("X-Amz-Trailer"); name != "" {
		if algo, ok := checksum.FromHeaderName(name); ok {
			return algo
		}
	}
	return header.Get("X-Amz-Sdk-Checksum-Algorithm")
}

func signatureMismatch(reason string) *contracts.S3Error {
	return contracts.NewS3Error("SignatureDoesNotMatch", "request signature verification failed: "+reason, http.StatusForbidden)
}

// signingKey derives the AWS4 signing key used for streaming chunk signatures.
func signingKey(secret, date, region string) []byte {
	h := hmac.New(sha256.New, []byte("AWS4"+secret))
	_, _ = h.Write([]byte(date))
	kDate := h.Sum(nil)
	h = hmac.New(sha256.New, kDate)
	_, _ = h.Write([]byte(region))
	kRegion := h.Sum(nil)
	h = hmac.New(sha256.New, kRegion)
	_, _ = h.Write([]byte("s3"))
	kService := h.Sum(nil)
	h = hmac.New(sha256.New, kService)
	_, _ = h.Write([]byte("aws4_request"))
	return h.Sum(nil)
}

// verifyingReadCloser checks the body hash at EOF so a signed header cannot
// be replayed with a different payload.
type verifyingReadCloser struct {
	inner io.ReadCloser
	want  []byte
	hash  hash.Hash
}

func (v *verifyingReadCloser) Read(p []byte) (int, error) {
	if v.hash == nil {
		v.hash = sha256.New()
	}
	n, err := v.inner.Read(p)
	if n > 0 {
		_, _ = v.hash.Write(p[:n])
	}
	if err == io.EOF {
		if !hmac.Equal(v.hash.Sum(nil), v.want) {
			return n, fmt.Errorf("payload hash mismatch: %w", io.ErrUnexpectedEOF)
		}
	}
	return n, err
}

func (v *verifyingReadCloser) Close() error { return v.inner.Close() }
