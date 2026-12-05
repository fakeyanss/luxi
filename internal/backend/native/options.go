// Package native adapts per-provider SDK wrappers to luxi's single public
// backend contract, contracts.StorageBackend.
//
// There is deliberately no second backend interface here: primitives is a
// private, in-package contract listing only the raw operations an SDK wrapper
// must expose. Adapt wraps such a wrapper and supplies the S3 semantics shared
// by every provider: capability negotiation, error normalization, and the
// stateless multipart/copy emulation built on plain object operations.
// Callers outside this package only ever see contracts.StorageBackend.
package native

import "net/http"

// Options is the normalized configuration shared by all native drivers. It
// carries only primitives so provider packages never import the config layer.
type Options struct {
	Endpoint         string
	Region           string
	AccessKey        string
	SecretKey        string
	SecurityToken    string
	AccountName      string
	AccountKey       string
	ConnectionString string
	ProjectID        string
	CredentialsFile  string
	CredentialsJSON  string
	ForcePathStyle   bool
	DisableSSL       bool
	Anonymous        bool // use unsigned requests (local/httptest endpoints)
	HTTPClient       *http.Client
}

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
