package native

import (
	"errors"
	"net/http"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// OpKind classifies a failed operation so a provider error can be mapped onto
// the right S3 error without leaking backend details to clients.
type OpKind int

const (
	OpOther OpKind = iota
	OpBucket
	OpCreateBucket
	OpDeleteBucket
	OpObject
)

// MapStatus converts a provider error into a normalized S3 error. code is the
// provider's own error code, status the HTTP status. Provider detail is never
// included in the client-facing message.
func MapStatus(err error, status int, code string, op OpKind) *contracts.S3Error {
	if err == nil {
		return nil
	}
	var serr *contracts.S3Error
	if errors.As(err, &serr) {
		return serr
	}

	c := strings.ToLower(strings.ReplaceAll(code, "-", ""))
	switch c {
	case "nosuchbucket", "bucketnotfound", "containernotfound", "notfound":
		serr = contracts.NoSuchBucket("")
	case "nosuchkey", "blobnotfound", "keynotfound", "nosuchupload", "objectnotfound":
		serr = contracts.NoSuchKey("")
	case "bucketalreadyexists", "bucketalreadyownedbyyou", "containeralreadyexists":
		serr = contracts.BucketAlreadyExists("")
	case "bucketnotempty", "containernotempty":
		serr = contracts.BucketNotEmpty("")
	case "accessdenied", "forbidden", "authenticationfailed", "signaturedoesnotmatch", "invalidaccesskeyid":
		serr = contracts.AccessDenied("access to the requested resource is denied")
	case "invalidrange", "requestedrangenotsatisfiable":
		serr = contracts.InvalidRange("the requested range is not satisfiable")
	case "preconditionfailed", "conditionnotmet":
		serr = contracts.PreconditionFailed("at least one of the preconditions you specified did not hold")
	}
	if serr == nil {
		switch {
		case status == http.StatusNotFound:
			if op == OpObject {
				serr = contracts.NoSuchKey("")
			} else {
				serr = contracts.NoSuchBucket("")
			}
		case status == http.StatusConflict && op == OpCreateBucket:
			serr = contracts.BucketAlreadyExists("")
		case status == http.StatusConflict && op == OpDeleteBucket:
			serr = contracts.BucketNotEmpty("")
		case status == http.StatusForbidden || status == http.StatusUnauthorized:
			serr = contracts.AccessDenied("access to the requested resource is denied")
		case status == http.StatusPreconditionFailed:
			serr = contracts.PreconditionFailed("at least one of the preconditions you specified did not hold")
		case status == http.StatusRequestedRangeNotSatisfiable:
			serr = contracts.InvalidRange("the requested range is not satisfiable")
		default:
			serr = contracts.InternalError("we encountered an internal error, please try again")
		}
	}
	serr.Cause = err
	return serr
}
