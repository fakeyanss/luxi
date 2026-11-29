// Package domain contains protocol-neutral value objects and errors. It must
// not import net/http or any backend package.
package domain

import (
	"errors"
	"io/fs"
	"net/http"
)

// S3Error is the single normalized error type crossing layer boundaries.
type S3Error struct {
	Code      string
	Message   string
	Status    int
	Resource  string
	RequestID string
}

func (e *S3Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// NewS3Error builds an S3 error with an explicit HTTP status.
func NewS3Error(code, message string, status int) *S3Error {
	return &S3Error{Code: code, Message: message, Status: status}
}

// Common constructors. Backends return these instead of backend-specific
// errors so that the API layer never needs to know about the storage system.
func NoSuchBucket(bucket string) *S3Error {
	return NewS3Error("NoSuchBucket", "The specified bucket does not exist: "+bucket, http.StatusNotFound)
}

func NoSuchKey(key string) *S3Error {
	return NewS3Error("NoSuchKey", "The specified key does not exist: "+key, http.StatusNotFound)
}

func BucketAlreadyExists(bucket string) *S3Error {
	return NewS3Error("BucketAlreadyExists", "The requested bucket name is not available: "+bucket, http.StatusConflict)
}

func BucketNotEmpty(bucket string) *S3Error {
	return NewS3Error("BucketNotEmpty", "The bucket you tried to delete is not empty: "+bucket, http.StatusConflict)
}

func InvalidBucketName(bucket string) *S3Error {
	return NewS3Error("InvalidBucketName", "The specified bucket is not valid: "+bucket, http.StatusBadRequest)
}

func InvalidArgument(message string) *S3Error {
	return NewS3Error("InvalidArgument", message, http.StatusBadRequest)
}

func AccessDenied(message string) *S3Error {
	return NewS3Error("AccessDenied", message, http.StatusForbidden)
}

func NotImplemented(message string) *S3Error {
	return NewS3Error("NotImplemented", message, http.StatusNotImplemented)
}

func InvalidRange(message string) *S3Error {
	return NewS3Error("InvalidRange", message, http.StatusRequestedRangeNotSatisfiable)
}

func PreconditionFailed(message string) *S3Error {
	return NewS3Error("PreconditionFailed", message, http.StatusPreconditionFailed)
}

func InternalError(message string) *S3Error {
	// Do not expose backend details: callers should pass a generic message.
	return NewS3Error("InternalError", message, http.StatusInternalServerError)
}

// MapError converts arbitrary errors into S3Error. No backend detail is
// leaked to clients.
func MapError(err error) *S3Error {
	if err == nil {
		return nil
	}
	var s3err *S3Error
	if errors.As(err, &s3err) {
		return s3err
	}
	if errors.Is(err, fs.ErrNotExist) {
		return NoSuchKey("")
	}
	if errors.Is(err, fs.ErrPermission) {
		return AccessDenied("access to the requested resource is denied")
	}
	return InternalError("we encountered an internal error, please try again")
}
