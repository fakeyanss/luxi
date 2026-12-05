package local

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/google/uuid"
)

var uploadIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

type uploadConfig struct {
	Bucket       string            `json:"bucket"`
	Key          string            `json:"key"`
	ContentType  string            `json:"content_type"`
	ContentMD5   string            `json:"content_md5"`
	UserMeta     map[string]string `json:"user_meta"`
	StorageClass string            `json:"storage_class"`
	Initiated    time.Time         `json:"initiated"`
}

func (b *Backend) CreateMultipartUpload(_ context.Context, bucket, key string, opts contracts.PutObjectOptions) (contracts.MultipartUpload, error) {
	if _, serr := b.bucketPath(bucket, false); serr != nil {
		return contracts.MultipartUpload{}, serr
	}
	uploadID := uuid.NewString()
	dir, serr := b.uploadDir(bucket, uploadID, true)
	if serr != nil {
		return contracts.MultipartUpload{}, serr
	}
	cfg := uploadConfig{
		Bucket:       bucket,
		Key:          key,
		ContentType:  opts.ContentType,
		ContentMD5:   opts.ContentMD5,
		UserMeta:     cloneMeta(opts.UserMeta),
		StorageClass: opts.StorageClass,
		Initiated:    time.Now().UTC(),
	}
	if err := writeJSON(filepath.Join(dir, "upload.json"), cfg); err != nil {
		return contracts.MultipartUpload{}, contracts.MapError(err)
	}
	return contracts.MultipartUpload{UploadID: uploadID, Key: key, Initiated: cfg.Initiated}, nil
}

func (b *Backend) UploadPart(_ context.Context, bucket, key, uploadID string, partNumber int, body io.Reader) (contracts.Part, error) {
	if err := validatePartNumber(partNumber); err != nil {
		return contracts.Part{}, err
	}
	_, dir, serr := b.loadUpload(bucket, key, uploadID)
	if serr != nil {
		return contracts.Part{}, serr
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return contracts.Part{}, contracts.MapError(err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	hash := md5.New()
	size, err := io.Copy(io.MultiWriter(tmp, hash), body)
	if err != nil {
		_ = tmp.Close()
		return contracts.Part{}, contracts.MapError(err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return contracts.Part{}, contracts.MapError(err)
	}
	if err := tmp.Close(); err != nil {
		return contracts.Part{}, contracts.MapError(err)
	}
	partPath := filepath.Join(dir, partDataName(partNumber))
	if err := os.Rename(tmpName, partPath); err != nil {
		return contracts.Part{}, contracts.MapError(err)
	}
	sum := hash.Sum(nil)
	pm := PartMeta{
		Number:   partNumber,
		ETag:     quotedETag(sum),
		Size:     size,
		MD5:      hex.EncodeToString(sum),
		Modified: time.Now().UTC(),
	}
	if err := writeJSON(filepath.Join(dir, partMetaName(partNumber)), pm); err != nil {
		return contracts.Part{}, contracts.MapError(err)
	}
	return contracts.Part{
		PartNumber:   partNumber,
		Size:         size,
		ETag:         pm.ETag,
		LastModified: pm.Modified,
	}, nil
}

func (b *Backend) CompleteMultipartUpload(_ context.Context, bucket, key, uploadID string, parts []contracts.CompletePart) (contracts.ObjectInfo, error) {
	cfg, dir, serr := b.loadUpload(bucket, key, uploadID)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if len(parts) == 0 {
		return contracts.ObjectInfo{}, contracts.InvalidArgument("multipart completion requires at least one part")
	}
	metas := make([]PartMeta, 0, len(parts))
	last := 0
	for _, p := range parts {
		if err := validatePartNumber(p.PartNumber); err != nil {
			return contracts.ObjectInfo{}, err
		}
		if p.PartNumber <= last {
			return contracts.ObjectInfo{}, contracts.InvalidArgument("multipart parts must be in ascending order")
		}
		last = p.PartNumber
		pm, err := loadPartMeta(dir, p.PartNumber)
		if err != nil {
			return contracts.ObjectInfo{}, contracts.InvalidArgument(fmt.Sprintf("part %d was not uploaded", p.PartNumber))
		}
		if p.ETag != "" && !etagMatches(p.ETag, pm.ETag) {
			return contracts.ObjectInfo{}, contracts.InvalidArgument(fmt.Sprintf("part %d ETag mismatch", p.PartNumber))
		}
		metas = append(metas, pm)
	}

	rel, hashed, err := b.mapKey(bucket, key)
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	full, metaRoot, serr := b.safePath(bucket, rel, true)
	if serr != nil {
		return contracts.ObjectInfo{}, serr
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), ".luxi-tmp-*")
	if err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	etagHash := md5.New()
	var total int64
	for _, pm := range metas {
		partPath := filepath.Join(dir, partDataName(pm.Number))
		f, err := os.Open(partPath)
		if err != nil {
			_ = tmp.Close()
			return contracts.ObjectInfo{}, contracts.MapError(err)
		}
		n, err := io.Copy(tmp, f)
		_ = f.Close()
		if err != nil {
			_ = tmp.Close()
			return contracts.ObjectInfo{}, contracts.MapError(err)
		}
		if n != pm.Size {
			_ = tmp.Close()
			return contracts.ObjectInfo{}, contracts.InvalidArgument(fmt.Sprintf("part %d changed after upload", pm.Number))
		}
		raw, err := hex.DecodeString(pm.MD5)
		if err != nil {
			_ = tmp.Close()
			return contracts.ObjectInfo{}, contracts.MapError(err)
		}
		_, _ = etagHash.Write(raw)
		total += n
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	if err := tmp.Close(); err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}
	if err := os.Rename(tmpName, full); err != nil {
		return contracts.ObjectInfo{}, contracts.MapError(err)
	}

	meta := newMeta()
	meta.Key = key
	meta.Hashed = hashed
	meta.ETag = `"` + hex.EncodeToString(etagHash.Sum(nil)) + "-" + strconv.Itoa(len(metas)) + `"`
	meta.ContentType = cfg.ContentType
	if meta.ContentType == "" {
		meta.ContentType = guessContentType(key)
	}
	meta.ContentMD5 = cfg.ContentMD5
	meta.UserMeta = cloneMeta(cfg.UserMeta)
	meta.Size = total
	meta.Multipart = &MultipartInfo{Parts: metas}
	if err := writeMeta(metaRoot, rel, meta); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "luxi: write multipart meta for %s/%s: %v\n", bucket, key, err)
	}
	if err := b.abortUpload(bucket, uploadID); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "luxi: cleanup multipart %s: %v\n", uploadID, err)
	}
	return metaToInfo(key, meta, total, time.Now()), nil
}

func (b *Backend) AbortMultipartUpload(_ context.Context, bucket, key, uploadID string) error {
	if _, _, serr := b.loadUpload(bucket, key, uploadID); serr != nil {
		return serr
	}
	return b.abortUpload(bucket, uploadID)
}

func (b *Backend) ListParts(_ context.Context, bucket, key, uploadID string) (contracts.ListPartsResult, error) {
	cfg, dir, serr := b.loadUpload(bucket, key, uploadID)
	if serr != nil {
		return contracts.ListPartsResult{}, serr
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return contracts.ListPartsResult{}, contracts.MapError(err)
	}
	parts := make([]contracts.Part, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || entry.Name() == "upload.json" {
			continue
		}
		var pm PartMeta
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		if err := json.Unmarshal(raw, &pm); err != nil || pm.Number < 1 {
			continue
		}
		parts = append(parts, contracts.Part{
			PartNumber:   pm.Number,
			Size:         pm.Size,
			ETag:         pm.ETag,
			LastModified: pm.Modified,
		})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].PartNumber < parts[j].PartNumber })
	return contracts.ListPartsResult{UploadID: uploadID, Key: cfg.Key, Parts: parts}, nil
}

func (b *Backend) ListMultipartUploads(_ context.Context, bucket string) ([]contracts.MultipartUpload, error) {
	root, serr := b.bucketPath(bucket, false)
	if serr != nil {
		return nil, serr
	}
	tmpRoot := filepath.Join(root, contracts.MetaDir, ".tmp")
	entries, err := os.ReadDir(tmpRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, contracts.MapError(err)
	}
	out := make([]contracts.MultipartUpload, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(tmpRoot, entry.Name(), "upload.json"))
		if err != nil {
			continue
		}
		var cfg uploadConfig
		if err := json.Unmarshal(raw, &cfg); err != nil || cfg.Bucket != bucket {
			continue
		}
		out = append(out, contracts.MultipartUpload{UploadID: entry.Name(), Key: cfg.Key, Initiated: cfg.Initiated})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Initiated.Before(out[j].Initiated) })
	return out, nil
}

func (b *Backend) uploadDir(bucket, uploadID string, create bool) (string, *contracts.S3Error) {
	if !uploadIDRE.MatchString(uploadID) {
		return "", contracts.InvalidArgument("invalid upload id")
	}
	rel := contracts.MetaDir + "/.tmp/" + uploadID
	dir, _, serr := b.safePath(bucket, rel, create)
	if serr != nil {
		return "", serr
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", contracts.MapError(err)
	}
	return dir, nil
}

func (b *Backend) loadUpload(bucket, key, uploadID string) (uploadConfig, string, *contracts.S3Error) {
	dir, serr := b.uploadDir(bucket, uploadID, false)
	if serr != nil {
		return uploadConfig{}, "", serr
	}
	raw, err := os.ReadFile(filepath.Join(dir, "upload.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return uploadConfig{}, "", contracts.NewS3Error("NoSuchUpload", "the specified multipart upload does not exist", 404)
	}
	if err != nil {
		return uploadConfig{}, "", contracts.MapError(err)
	}
	var cfg uploadConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return uploadConfig{}, "", contracts.InvalidArgument("corrupt multipart upload state")
	}
	if cfg.Key != key {
		return uploadConfig{}, "", contracts.InvalidArgument("upload id does not match the requested key")
	}
	return cfg, dir, nil
}

func (b *Backend) abortUpload(bucket, uploadID string) error {
	dir, serr := b.uploadDir(bucket, uploadID, false)
	if serr != nil {
		return serr
	}
	root, serr := b.bucketPath(bucket, false)
	if serr != nil {
		return serr
	}
	if !isWithin(root, dir) {
		return contracts.AccessDenied("upload directory escapes bucket root")
	}
	return os.RemoveAll(dir)
}

func loadPartMeta(dir string, number int) (PartMeta, error) {
	raw, err := os.ReadFile(filepath.Join(dir, partMetaName(number)))
	if err != nil {
		return PartMeta{}, err
	}
	var pm PartMeta
	if err := json.Unmarshal(raw, &pm); err != nil || pm.Number != number {
		return PartMeta{}, fmt.Errorf("invalid part metadata")
	}
	return pm, nil
}

func validatePartNumber(n int) *contracts.S3Error {
	if n < 1 || n > 10000 {
		return contracts.InvalidArgument("partNumber must be between 1 and 10000")
	}
	return nil
}

func partDataName(n int) string { return strconv.Itoa(n) + ".part" }
func partMetaName(n int) string { return strconv.Itoa(n) + ".json" }

func writeJSON(path string, value any) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".json-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	enc := json.NewEncoder(tmp)
	if err := enc.Encode(value); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
