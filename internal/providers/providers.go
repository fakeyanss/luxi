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
	"fmt"
	"strings"

	"github.com/fakeyanss/luxi/internal/backend/azure"
	"github.com/fakeyanss/luxi/internal/backend/bos"
	"github.com/fakeyanss/luxi/internal/backend/ceph"
	"github.com/fakeyanss/luxi/internal/backend/cos"
	"github.com/fakeyanss/luxi/internal/backend/gcs"
	"github.com/fakeyanss/luxi/internal/backend/minio"
	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/backend/oss"
	"github.com/fakeyanss/luxi/internal/backend/tos"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// New constructs the backend for one named provider spec.
func New(ctx context.Context, spec config.ProviderSpec) (contracts.StorageBackend, error) {
	o := native.Options{
		Endpoint:        strings.TrimSpace(spec.Endpoint),
		Region:          strings.TrimSpace(spec.Region),
		AccessKey:       spec.AccessKey,
		SecretKey:       spec.SecretKey,
		SecurityToken:   spec.SecurityToken,
		AccountName:     spec.AccountName,
		AccountKey:      spec.AccountKey,
		ProjectID:       spec.ProjectID,
		CredentialsFile: spec.CredentialsFile,
		CredentialsJSON: spec.CredentialsJSON,
		ForcePathStyle:  spec.ForcePathStyle,
		DisableSSL:      spec.Insecure,
		Anonymous:       spec.Anonymous,
		HTTPClient:      spec.HTTPClient,
	}
	switch strings.ToLower(spec.Type) {
	case "oss":
		return oss.New(o)
	case "cos":
		return cos.New(o)
	case "tos":
		return tos.New(o)
	case "bos":
		return bos.New(o)
	case "gcs":
		return gcs.New(ctx, o)
	case "azure":
		return azure.New(o)
	case "minio":
		return minio.New(o)
	case "ceph":
		return ceph.New(o)
	default:
		return nil, fmt.Errorf("providers: unsupported type %q", spec.Type)
	}
}
