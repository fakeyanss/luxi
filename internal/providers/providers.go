// Package providers is the registry that turns a named native object-store
// provider configuration into a contracts.StorageBackend.
//
// The external protocol of luxi stays S3. Internally every provider speaks its
// own native wire protocol through its official Go SDK: Aliyun OSS, Tencent
// COS, Volcengine TOS, Baidu BOS, Google Cloud Storage JSON API, Azure Blob
// REST, and MinIO. Ceph RGW is S3-native at the object layer and is served by
// the S3 backend with path-style addressing.
package providers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fakeyanss/luxi/internal/backend/azure"
	"github.com/fakeyanss/luxi/internal/backend/bos"
	"github.com/fakeyanss/luxi/internal/backend/cos"
	"github.com/fakeyanss/luxi/internal/backend/gcs"
	"github.com/fakeyanss/luxi/internal/backend/minio"
	"github.com/fakeyanss/luxi/internal/backend/oss"
	s3backend "github.com/fakeyanss/luxi/internal/backend/s3"
	"github.com/fakeyanss/luxi/internal/backend/tos"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// New constructs the backend for one named provider spec.
func New(ctx context.Context, spec config.ProviderSpec) (contracts.StorageBackend, error) {
	spec.Endpoint = strings.TrimSpace(spec.Endpoint)
	spec.Region = strings.TrimSpace(spec.Region)
	switch strings.ToLower(spec.Type) {
	case "oss":
		return oss.New(spec)
	case "cos":
		return cos.New(spec)
	case "tos":
		return tos.New(spec)
	case "bos":
		return bos.New(spec)
	case "gcs":
		return gcs.New(ctx, spec)
	case "azure":
		return azure.New(spec)
	case "minio":
		return minio.New(spec)
	case "ceph":
		// Ceph RGW speaks S3 natively at the object layer; no adapter is needed.
		if spec.Endpoint == "" || spec.AccessKey == "" || spec.SecretKey == "" {
			return nil, errors.New("providers: ceph requires endpoint, access_key and secret_key")
		}
		return s3backend.New(config.S3Backend{
			Endpoint:       spec.Endpoint,
			Region:         spec.Region,
			AccessKey:      spec.AccessKey,
			SecretKey:      spec.SecretKey,
			ForcePathStyle: true,
		})
	default:
		return nil, fmt.Errorf("providers: unsupported type %q", spec.Type)
	}
}
