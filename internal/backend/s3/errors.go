package s3

import (
	"errors"
	"net/http"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// opKind disambiguates errors that carry only an HTTP status (for example a
// HEAD response, which has no XML body to supply an S3 error code).
type opKind uint8

const (
	opOther opKind = iota
	opBucket
	opCreateBucket
	opDeleteBucket
	opObject
)

const internalMessage = "we encountered an internal error, please try again"

// mapError converts an upstream SDK error into a normalized domain error.
// Upstream messages, request IDs and endpoints are deliberately discarded:
// only a fixed whitelist of codes and messages crosses the layer boundary.
func mapError(err error, op opKind) *contracts.S3Error {
	if err == nil {
		return nil
	}

	var s3err *contracts.S3Error
	if errors.As(err, &s3err) {
		return s3err
	}

	var apiErr smithy.APIError
	code := ""
	if errors.As(err, &apiErr) {
		code = apiErr.ErrorCode()
	}

	status := 0
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		status = respErr.HTTPStatusCode()
	}

	switch code {
	case "NoSuchBucket":
		return fixedError("NoSuchBucket", "The specified bucket does not exist", http.StatusNotFound)
	case "NoSuchKey":
		return fixedError("NoSuchKey", "The specified key does not exist", http.StatusNotFound)
	case "NoSuchUpload":
		return fixedError("NoSuchUpload", "The specified multipart upload does not exist", http.StatusNotFound)
	case "NotFound":
		return notFound(op)
	case "BucketAlreadyExists", "BucketAlreadyOwnedByYou":
		return fixedError("BucketAlreadyExists", "The requested bucket name is not available", http.StatusConflict)
	case "BucketNotEmpty":
		return fixedError("BucketNotEmpty", "The bucket you tried to delete is not empty", http.StatusConflict)
	case "AccessDenied", "AllAccessDisabled":
		return fixedError("AccessDenied", "Access to the requested resource is denied", http.StatusForbidden)
	case "InvalidRange":
		return contracts.InvalidRange("The requested range is not satisfiable")
	case "PreconditionFailed":
		return contracts.PreconditionFailed("At least one of the pre-conditions you specified did not hold")
	case "NotModified":
		return fixedError("NotModified", "The resource was not modified", http.StatusNotModified)
	case "NotImplemented", "MethodNotAllowed":
		return contracts.NotImplemented("The requested operation is not supported by the upstream service")
	case "InvalidArgument", "InvalidRequest", "InvalidPart", "InvalidPartOrder",
		"InvalidCopySource", "MalformedXML", "EntityTooSmall", "EntityTooLarge":
		return contracts.InvalidArgument("The request was invalid")
	case "InternalError", "ServiceUnavailable", "SlowDown", "RequestTimeout", "OperationAborted":
		return contracts.InternalError(internalMessage)
	}

	switch status {
	case http.StatusBadRequest:
		return contracts.InvalidArgument("The request was invalid")
	case http.StatusUnauthorized, http.StatusForbidden:
		return fixedError("AccessDenied", "Access to the requested resource is denied", http.StatusForbidden)
	case http.StatusNotFound:
		return notFound(op)
	case http.StatusNotModified:
		return fixedError("NotModified", "The resource was not modified", http.StatusNotModified)
	case http.StatusPreconditionFailed:
		return contracts.PreconditionFailed("At least one of the pre-conditions you specified did not hold")
	case http.StatusRequestedRangeNotSatisfiable:
		return contracts.InvalidRange("The requested range is not satisfiable")
	case http.StatusConflict:
		return conflict(op)
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return contracts.NotImplemented("The requested operation is not supported by the upstream service")
	}
	return contracts.InternalError(internalMessage)
}

func notFound(op opKind) *contracts.S3Error {
	switch op {
	case opOther, opBucket, opCreateBucket, opDeleteBucket:
		return fixedError("NoSuchBucket", "The specified bucket does not exist", http.StatusNotFound)
	default:
		return fixedError("NoSuchKey", "The specified key does not exist", http.StatusNotFound)
	}
}

func conflict(op opKind) *contracts.S3Error {
	switch op {
	case opCreateBucket:
		return fixedError("BucketAlreadyExists", "The requested bucket name is not available", http.StatusConflict)
	case opDeleteBucket:
		return fixedError("BucketNotEmpty", "The bucket you tried to delete is not empty", http.StatusConflict)
	default:
		return fixedError("InvalidRequest", "The request conflicts with the current state of the resource", http.StatusConflict)
	}
}

func fixedError(code, message string, status int) *contracts.S3Error {
	return contracts.NewS3Error(code, message, status)
}
