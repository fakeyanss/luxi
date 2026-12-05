package native

import (
	"errors"
	"net/http"
	"strings"

	"github.com/fakeyanss/luxi/internal/domain"
)

// MapStatus converts a provider error into a normalized S3 error. code is the
// provider's own error code, status the HTTP status. Provider detail is never
// included in the client-facing message.
func MapStatus(err error, status int, code string, op OpKind) *domain.S3Error {
	if err == nil {
		return nil
	}
	var serr *domain.S3Error
	if errors.As(err, &serr) {
		return serr
	}

	c := strings.ToLower(strings.ReplaceAll(code, "-", ""))
	switch c {
	case "nosuchbucket", "bucketnotfound", "containernotfound", "notfound":
		serr = domain.NoSuchBucket("")
	case "nosuchkey", "blobnotfound", "keynotfound", "nosuchupload", "objectnotfound":
		serr = domain.NoSuchKey("")
	case "bucketalreadyexists", "bucketalreadyownedbyyou", "containeralreadyexists":
		serr = domain.BucketAlreadyExists("")
	case "bucketnotempty", "containernotempty":
		serr = domain.BucketNotEmpty("")
	case "accessdenied", "forbidden", "authenticationfailed", "signaturedoesnotmatch", "invalidaccesskeyid":
		serr = domain.AccessDenied("access to the requested resource is denied")
	case "invalidrange", "requestedrangenotsatisfiable":
		serr = domain.InvalidRange("the requested range is not satisfiable")
	case "preconditionfailed", "conditionnotmet":
		serr = domain.PreconditionFailed("at least one of the preconditions you specified did not hold")
	}
	if serr == nil {
		switch {
		case status == http.StatusNotFound:
			if op == OpObject {
				serr = domain.NoSuchKey("")
			} else {
				serr = domain.NoSuchBucket("")
			}
		case status == http.StatusConflict && op == OpCreateBucket:
			serr = domain.BucketAlreadyExists("")
		case status == http.StatusConflict && op == OpDeleteBucket:
			serr = domain.BucketNotEmpty("")
		case status == http.StatusForbidden || status == http.StatusUnauthorized:
			serr = domain.AccessDenied("access to the requested resource is denied")
		case status == http.StatusPreconditionFailed:
			serr = domain.PreconditionFailed("at least one of the preconditions you specified did not hold")
		case status == http.StatusRequestedRangeNotSatisfiable:
			serr = domain.InvalidRange("the requested range is not satisfiable")
		default:
			serr = domain.InternalError("we encountered an internal error, please try again")
		}
	}
	serr.Cause = err
	return serr
}
