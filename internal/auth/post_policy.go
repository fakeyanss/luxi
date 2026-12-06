package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// PostPolicy is the result of validating a presigned POST form (the S3
// "POST Object" upload path). Only the fields needed downstream are kept.
type PostPolicy struct {
	Principal Principal
	Expires   time.Time
	MinSize   int64
	MaxSize   int64
	// Key is the form's key with ${filename} already substituted.
	Key string
}

// Fields exempt from the "every form field must be mentioned in the policy"
// rule. See the S3 POST policy documentation.
func postFieldExempt(lower string) bool {
	switch lower {
	case "policy", "x-amz-signature", "file", "awsaccesskeyid",
		// The SigV4 envelope fields are generated with the signature and are
		// never listed in boto3/SDK policies.
		"x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-security-token":
		return true
	}
	return strings.HasPrefix(lower, "x-ignore-")
}

type postCondition struct {
	Name  string
	Op    string
	Value string
	Min   int64
	Max   int64
}

type rawPostPolicy struct {
	Expiration string            `json:"expiration"`
	Conditions []json.RawMessage `json:"conditions"`
}

// VerifyPost validates a POST Object form: signature, expiration, policy
// conditions and field coverage. fields maps lower-cased form field names to
// values; filename is the browser-supplied name used for ${filename}.
func (v *Verifier) VerifyPost(fields map[string]string, bucket, filename string) (*PostPolicy, *contracts.S3Error) {
	if v.cfg.Server.SkipAuth && fields["policy"] == "" {
		if len(v.cfg.Identities) == 0 {
			return nil, signatureMismatch("POST Object requires a policy")
		}
		id := v.cfg.Identities[0]
		key := strings.ReplaceAll(fields["key"], "${filename}", filename)
		if key == "" {
			return nil, contracts.InvalidArgument("POST Object form is missing the key field")
		}
		return &PostPolicy{
			Principal: Principal{AccessKey: id.AccessKey, AllowedBuckets: id.AllowedBuckets, SkipAuth: true},
			Key:       key, MinSize: 0, MaxSize: -1,
		}, nil
	}

	if got := fields["x-amz-algorithm"]; got != "AWS4-HMAC-SHA256" {
		return nil, signatureMismatch("POST policy must use AWS4-HMAC-SHA256")
	}
	credential := fields["x-amz-credential"]
	scope := strings.Split(credential, "/")
	if len(scope) != 5 || scope[0] == "" {
		return nil, signatureMismatch("malformed x-amz-credential in POST form")
	}
	if scope[2] != v.region || scope[3] != "s3" || scope[4] != "aws4_request" {
		return nil, signatureMismatch("POST policy credential scope does not match this gateway")
	}
	id, ok := v.cfg.IdentityByKey(scope[0])
	if !ok {
		return nil, signatureMismatch("unknown access key in POST form")
	}

	policyB64 := fields["policy"]
	if policyB64 == "" {
		return nil, contracts.InvalidArgument("POST Object form is missing the policy field")
	}
	key := signingKey(id.SecretKey, scope[1], v.region)
	mac := hmac.New(sha256.New, key)
	if _, err := mac.Write([]byte(policyB64)); err != nil {
		return nil, signatureMismatch("unable to compute POST policy signature")
	}
	expected := hex.EncodeToString(mac.Sum(nil))
	provided := strings.ToLower(strings.TrimSpace(fields["x-amz-signature"]))
	if subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) != 1 {
		return nil, signatureMismatch("POST policy signature does not match")
	}

	raw, err := base64.StdEncoding.DecodeString(policyB64)
	if err != nil {
		return nil, contracts.InvalidArgument("POST policy is not valid base64")
	}
	var doc rawPostPolicy
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, contracts.InvalidArgument("POST policy is not valid JSON")
	}
	expires, err := time.Parse(time.RFC3339, doc.Expiration)
	if err != nil {
		return nil, contracts.InvalidArgument("POST policy expiration is not valid RFC3339")
	}
	if v.now().After(expires) {
		return nil, contracts.NewS3Error("AccessDenied", "POST policy has expired", http.StatusForbidden)
	}

	substituted := strings.ReplaceAll(fields["key"], "${filename}", filename)
	conds, serr := parsePostConditions(doc.Conditions, bucket, substituted)
	if serr != nil {
		return nil, serr
	}

	out := &PostPolicy{Principal: Principal{AccessKey: id.AccessKey, AllowedBuckets: id.AllowedBuckets},
		Expires: expires, Key: substituted, MaxSize: -1}

	covered := make(map[string]bool)
	sawBucket, sawKey := false, false
	for _, c := range conds {
		switch c.Op {
		case "content-length-range":
			out.MinSize, out.MaxSize = c.Min, c.Max
			continue
		}
		covered[c.Name] = true
		if c.Name == "bucket" {
			sawBucket = true
			if bucket != c.Value {
				return nil, contracts.NewS3Error("AccessDenied", "POST policy is bound to another bucket", http.StatusForbidden)
			}
			continue
		}
		if c.Name == "key" {
			sawKey = true
		}
		value := fields[c.Name]
		if c.Name == "key" {
			value = substituted
		}
		if !conditionMatches(c, value) {
			return nil, contracts.NewS3Error("AccessDenied",
				"POST form field "+c.Name+" does not satisfy the policy", http.StatusForbidden)
		}
	}
	if !sawBucket || !sawKey {
		return nil, contracts.NewS3Error("AccessDenied",
			"POST policy must bind both bucket and key", http.StatusForbidden)
	}
	for name := range fields {
		if postFieldExempt(name) || covered[name] {
			continue
		}
		return nil, contracts.NewS3Error("AccessDenied",
			"POST form field "+name+" is not covered by the policy", http.StatusForbidden)
	}
	if out.MaxSize >= 0 && out.MinSize > out.MaxSize {
		return nil, contracts.InvalidArgument("POST policy content-length-range is inverted")
	}
	return out, nil
}

func conditionMatches(c postCondition, value string) bool {
	switch c.Op {
	case "eq":
		return value == c.Value
	case "starts-with":
		return strings.HasPrefix(value, c.Value)
	default:
		return false
	}
}

func parsePostConditions(raw []json.RawMessage, bucket, key string) ([]postCondition, *contracts.S3Error) {
	out := make([]postCondition, 0, len(raw))
	for _, item := range raw {
		var obj map[string]any
		if err := json.Unmarshal(item, &obj); err == nil {
			for name, val := range obj {
				text, ok := val.(string)
				if !ok {
					return nil, contracts.InvalidArgument("POST policy condition values must be strings")
				}
				out = append(out, postCondition{Name: strings.ToLower(name), Op: "eq", Value: text})
			}
			continue
		}
		var arr []any
		if err := json.Unmarshal(item, &arr); err != nil || len(arr) < 2 {
			return nil, contracts.InvalidArgument("POST policy has a malformed condition")
		}
		op, _ := arr[0].(string)
		op = strings.ToLower(op)
		switch op {
		case "eq", "starts-with":
			if len(arr) != 3 {
				return nil, contracts.InvalidArgument("POST policy " + op + " condition needs a field and a value")
			}
			field, _ := arr[1].(string)
			value, ok := arr[2].(string)
			if !strings.HasPrefix(field, "$") || !ok {
				return nil, contracts.InvalidArgument("POST policy " + op + " condition has a malformed field")
			}
			out = append(out, postCondition{Name: strings.ToLower(strings.TrimPrefix(field, "$")), Op: op, Value: value})
		case "content-length-range":
			if len(arr) != 3 {
				return nil, contracts.InvalidArgument("POST policy content-length-range needs two bounds")
			}
			min, errMin := toInt64(arr[1])
			max, errMax := toInt64(arr[2])
			if errMin != nil || errMax != nil {
				return nil, contracts.InvalidArgument("POST policy content-length-range bounds must be integers")
			}
			out = append(out, postCondition{Op: "content-length-range", Min: min, Max: max})
		default:
			return nil, contracts.InvalidArgument("POST policy uses an unsupported condition " + op)
		}
	}
	return out, nil
}

func toInt64(v any) (int64, error) {
	switch n := v.(type) {
	case float64:
		return int64(n), nil
	case string:
		return strconv.ParseInt(n, 10, 64)
	}
	return 0, strconv.ErrSyntax
}
