// Package local implements the filesystem backend. Data stays in native
// directories; metadata lives in a separate .luxi_meta mirror tree and can be
// deleted without making the data unreadable.
package local

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// Backend is a stateless local/nfs backend instance rooted at one directory.
// A mount uses the parent of its target as root and the target base name as
// the bucket; the dynamic area uses its configured root.
type Backend struct {
	root   string
	mapper Mapper
	cap    contracts.Capability
}

// New opens (and creates if needed) a backend root.
func New(root string) (*Backend, error) {
	if root == "" {
		return nil, errors.New("local backend root is empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("create backend root %q: %w", abs, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return &Backend{
		root: abs,
		cap: contracts.Capability{
			CreateBucket:     true,
			DeleteBucket:     true,
			Range:            true,
			Conditional:      true,
			Copy:             true,
			DeleteMulti:      true,
			Multipart:        true,
			ListDelimiter:    true,
			PresignProxy:     false,
			ConditionalWrite: true,
		},
	}, nil
}

// Root returns the resolved absolute root directory.
func (b *Backend) Root() string { return b.root }

func (b *Backend) Capability() contracts.Capability { return b.cap }
