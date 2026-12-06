package local

import (
	"context"
	"encoding/base64"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
)

type listEntry struct {
	name   string
	object *contracts.Object
	prefix string
}

func (b *Backend) ListObjects(_ context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	bucketRoot, serr := b.bucketPath(req.Bucket, false)
	if serr != nil {
		return contracts.ListObjectsResult{}, serr
	}
	metaRoot := filepath.Join(bucketRoot, contracts.MetaDir)
	prefix := req.Prefix
	delimiter := req.Delimiter

	prefixSet := make(map[string]struct{})
	var entries []listEntry
	walkErr := filepath.WalkDir(bucketRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == bucketRoot {
			return nil
		}
		rel, err := filepath.Rel(bucketRoot, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		parts := strings.Split(rel, "/")
		if parts[0] == contracts.MetaDir {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink != 0 {
			// Symlinks are never followed while listing; explicit reads go
			// through safePath and reject escapes.
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".luxi-tmp-") {
			return nil
		}
		meta, _ := loadMeta(metaRoot, rel)
		key, err := b.mapper.KeyFromRel(rel, meta)
		if err != nil || !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if meta == nil || !meta.Dir {
				return nil
			}
			entries = append(entries, listEntry{name: key, object: &contracts.Object{
				Key:          key,
				LastModified: info.ModTime(),
				ETag:         meta.ETag,
				Size:         0,
				StorageClass: "STANDARD",
			}})
			return nil
		}

		if delimiter != "" && !contracts.IsDirectoryMarker(key) {
			after := strings.TrimPrefix(key, prefix)
			if idx := strings.Index(after, delimiter); idx >= 0 {
				cp := prefix + after[:idx+len(delimiter)]
				prefixSet[cp] = struct{}{}
				return nil
			}
		}
		etag := ""
		if meta != nil {
			etag = meta.ETag
		}
		if etag == "" {
			etag = weakETag(info.Size(), info.ModTime())
		}
		entries = append(entries, listEntry{name: key, object: &contracts.Object{
			Key:          key,
			LastModified: info.ModTime(),
			ETag:         etag,
			Size:         info.Size(),
			StorageClass: "STANDARD",
		}})
		return nil
	})
	if walkErr != nil {
		return contracts.ListObjectsResult{}, contracts.MapError(walkErr)
	}
	for cp := range prefixSet {
		entries = append(entries, listEntry{name: cp, prefix: cp})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })

	startAfter := req.StartAfter
	if req.ContinuationToken != "" {
		decoded, err := base64.URLEncoding.DecodeString(req.ContinuationToken)
		if err != nil {
			return contracts.ListObjectsResult{}, contracts.InvalidArgument("invalid continuation token")
		}
		startAfter = string(decoded)
	}
	maxKeys := req.MaxKeys
	if maxKeys < 0 {
		maxKeys = 0
	}
	if maxKeys > 1000 {
		maxKeys = 1000
	}
	if maxKeys == 0 {
		for _, e := range entries {
			if e.name > startAfter {
				return contracts.ListObjectsResult{IsTruncated: true}, nil
			}
		}
		return contracts.ListObjectsResult{}, nil
	}
	result := contracts.ListObjectsResult{}
	for _, e := range entries {
		if e.name <= startAfter {
			continue
		}
		if len(result.Objects)+len(result.CommonPrefixes) >= maxKeys {
			result.IsTruncated = true
			result.NextContinuationToken = base64.URLEncoding.EncodeToString([]byte(lastEntryName(result)))
			break
		}
		if e.object != nil {
			result.Objects = append(result.Objects, *e.object)
		} else {
			result.CommonPrefixes = append(result.CommonPrefixes, e.prefix)
		}
	}
	return result, nil
}

func lastEntryName(result contracts.ListObjectsResult) string {
	if len(result.Objects) > 0 {
		return result.Objects[len(result.Objects)-1].Key
	}
	if len(result.CommonPrefixes) > 0 {
		return result.CommonPrefixes[len(result.CommonPrefixes)-1]
	}
	return ""
}
