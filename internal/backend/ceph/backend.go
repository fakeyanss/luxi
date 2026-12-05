// Package ceph implements the Ceph RADOS Gateway (RGW) backend.
//
// Ceph exposes two different protocols: RADOS is the internal cluster protocol
// and is not an object-storage API, while RGW speaks S3 as its native
// object-facing protocol. There is therefore no separate "S3-compatible
// preset" involved: RGW is driven through the same AWS SDK path that luxi uses
// for generic S3, with path-style addressing forced on because RGW commonly
// sits behind a single endpoint without wildcard DNS.
package ceph

import (
	"errors"

	"github.com/fakeyanss/luxi/internal/backend/native"
	s3backend "github.com/fakeyanss/luxi/internal/backend/s3"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// New builds an RGW backend. It returns the S3-native backend directly rather
// than wrapping it in the native adapter, since multipart, copy and conditional
// semantics are implemented natively by the upstream S3 protocol.
func New(o native.Options) (contracts.StorageBackend, error) {
	if o.Endpoint == "" {
		return nil, errors.New("ceph: endpoint is required")
	}
	if o.AccessKey == "" || o.SecretKey == "" {
		return nil, errors.New("ceph: access_key and secret_key are required")
	}
	return s3backend.New(config.S3Backend{
		Endpoint:       o.Endpoint,
		Region:         o.Region,
		AccessKey:      o.AccessKey,
		SecretKey:      o.SecretKey,
		ForcePathStyle: true,
	})
}
