package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ErrNoMeta means a data object exists without a metadata mirror entry.
var ErrNoMeta = errors.New("no metadata")

// Meta is the centralized mirror entry at .luxi_meta/<rel>/meta.json. It only
// stores what the filesystem cannot express; size and mtime come from stat.
type Meta struct {
	V           int               `json:"v"`
	Key         string            `json:"key,omitempty"`
	Hashed      bool              `json:"hashed,omitempty"`
	Dir         bool              `json:"dir,omitempty"`
	ETag        string            `json:"etag,omitempty"`
	ContentType string            `json:"content_type,omitempty"`
	ContentMD5  string            `json:"content_md5,omitempty"`
	UserMeta    map[string]string `json:"user_meta,omitempty"`
	Multipart   *MultipartInfo    `json:"multipart,omitempty"`
	Size        int64             `json:"size,omitempty"`
	Created     time.Time         `json:"created,omitempty"`
}

// MultipartInfo records how a completed object was assembled.
type MultipartInfo struct {
	Parts []PartMeta `json:"parts"`
}

// PartMeta describes one persisted multipart part.
type PartMeta struct {
	Number   int       `json:"number"`
	ETag     string    `json:"etag"`
	Size     int64     `json:"size"`
	MD5      string    `json:"md5"`
	Modified time.Time `json:"modified"`
}

func newMeta() *Meta {
	return &Meta{V: 1, Created: time.Now().UTC()}
}

func metaPath(metaRoot, rel string) string {
	return filepath.Join(metaRoot, filepath.FromSlash(rel), "meta.json")
}

func writeMeta(metaRoot, rel string, meta *Meta) error {
	if meta.V == 0 {
		meta.V = 1
	}
	path := metaPath(metaRoot, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create metadata directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".meta-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)

	enc := json.NewEncoder(tmp)
	if err := enc.Encode(meta); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func loadMeta(metaRoot, rel string) (*Meta, error) {
	path := metaPath(metaRoot, rel)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoMeta
	}
	if err != nil {
		return nil, err
	}
	var meta Meta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("decode metadata %q: %w", path, err)
	}
	return &meta, nil
}

// deleteMeta removes the metadata entry and prunes empty parent directories.
func deleteMeta(metaRoot, rel string) error {
	path := metaPath(metaRoot, rel)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return cleanupMetaDirs(metaRoot, filepath.Dir(path))
}

func cleanupMetaDirs(metaRoot, dir string) error {
	rootAbs, err := filepath.Abs(metaRoot)
	if err != nil {
		return err
	}
	for {
		dirAbs, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if dirAbs == rootAbs || !isWithin(rootAbs, dirAbs) {
			return nil
		}
		entries, err := os.ReadDir(dirAbs)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return nil
		}
		if err := os.Remove(dirAbs); err != nil {
			return err
		}
		dir = filepath.Dir(dirAbs)
	}
}

func isWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != ".." && !hasDotDotPrefix(rel)
}

func hasDotDotPrefix(rel string) bool {
	return len(rel) >= 3 && rel[:3] == ".."+string(filepath.Separator)
}
