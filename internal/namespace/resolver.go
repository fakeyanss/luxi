// Package namespace translates a protocol bucket name into a concrete backend
// target. Static mounts win; the dynamic area is the fallback.
package namespace

import (
	"context"
	"sort"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/domain"
)

// Mount is a resolved static mount. Bucket is the backend-side bucket name,
// which for local backends is the directory name under the backend root.
type Mount struct {
	Name        string
	Backend     contracts.StorageBackend
	BackendName string
	Bucket      string
	Mode        string // ro or rw
}

// Dynamic is the single backend owning client-created buckets.
type Dynamic struct {
	Backend           contracts.StorageBackend
	BackendName       string
	AllowDeleteBucket bool
}

// Target is the result of namespace resolution.
type Target struct {
	Backend           contracts.StorageBackend
	BackendName       string
	Bucket            string
	ReadOnly          bool
	Dynamic           bool
	AllowDeleteBucket bool
}

// Resolver owns the mount table and dynamic area.
type Resolver struct {
	mounts  map[string]Mount
	dynamic *Dynamic
}

// New builds a resolver. Static mounts take precedence over dynamic buckets.
func New(mounts []Mount, dynamic *Dynamic) *Resolver {
	r := &Resolver{mounts: make(map[string]Mount, len(mounts)), dynamic: dynamic}
	for _, m := range mounts {
		r.mounts[m.Name] = m
	}
	return r
}

// Resolve maps a bucket name to a backend target.
func (r *Resolver) Resolve(bucket string) (Target, *domain.S3Error) {
	if err := domain.ValidateBucketName(bucket); err != nil {
		return Target{}, domain.InvalidBucketName(bucket)
	}
	if m, ok := r.mounts[bucket]; ok {
		return Target{
			Backend:     m.Backend,
			BackendName: m.BackendName,
			Bucket:      m.Bucket,
			ReadOnly:    m.Mode == "ro",
		}, nil
	}
	if r.dynamic != nil {
		return Target{
			Backend:           r.dynamic.Backend,
			BackendName:       r.dynamic.BackendName,
			Bucket:            bucket,
			Dynamic:           true,
			AllowDeleteBucket: r.dynamic.AllowDeleteBucket,
		}, nil
	}
	return Target{}, domain.NoSuchBucket(bucket)
}

// ResolveForWrite additionally enforces read-only mounts as AccessDenied
// (permission, not a missing capability, so 403 rather than 501).
func (r *Resolver) ResolveForWrite(bucket string) (Target, *domain.S3Error) {
	target, serr := r.Resolve(bucket)
	if serr != nil {
		return target, serr
	}
	if target.ReadOnly {
		return target, domain.AccessDenied("the target bucket is mounted read-only")
	}
	return target, nil
}

// ResolveForBucketOperation handles CreateBucket/DeleteBucket, which must not
// shadow a static mount.
func (r *Resolver) ResolveForBucketOperation(bucket string, creating bool) (Target, *domain.S3Error) {
	if err := domain.ValidateBucketName(bucket); err != nil {
		return Target{}, domain.InvalidBucketName(bucket)
	}
	if _, ok := r.mounts[bucket]; ok {
		return Target{}, domain.BucketAlreadyExists(bucket)
	}
	if r.dynamic == nil {
		return Target{}, domain.NoSuchBucket(bucket)
	}
	if !creating && !r.dynamic.AllowDeleteBucket {
		return Target{}, domain.AccessDenied("dynamic bucket deletion is disabled")
	}
	return Target{
		Backend:           r.dynamic.Backend,
		BackendName:       r.dynamic.BackendName,
		Bucket:            bucket,
		Dynamic:           true,
		AllowDeleteBucket: r.dynamic.AllowDeleteBucket,
	}, nil
}

// BucketNames returns mount names plus buckets enumerated from the dynamic
// backend. Callers must apply the identity whitelist before responding.
func (r *Resolver) BucketNames(ctx context.Context) ([]string, error) {
	set := make(map[string]struct{}, len(r.mounts))
	for name := range r.mounts {
		set[name] = struct{}{}
	}
	if r.dynamic != nil {
		buckets, err := r.dynamic.Backend.ListBuckets(ctx)
		if err != nil {
			return nil, err
		}
		for _, b := range buckets {
			if domain.ValidateBucketName(b.Name) == nil {
				set[b.Name] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}
