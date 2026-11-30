package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"time"

	_ "github.com/rclone/rclone/backend/alias"
	"github.com/rclone/rclone/backend/crypt"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/memory"
	_ "github.com/rclone/rclone/backend/s3"
	_ "github.com/rclone/rclone/backend/sftp"
	_ "github.com/rclone/rclone/backend/webdav"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/walk"
)

// Rclone stores objects on any rclone remote ("name:path"), using the user's rclone.conf.
type Rclone struct {
	f fs.Fs
}

// NewRclone opens remote, for example "cloud-crypt:Backups/Helium".
func NewRclone(ctx context.Context, remote string) (*Rclone, error) {
	configfile.Install()
	f, err := fs.NewFs(ctx, remote)
	if err != nil && !errors.Is(err, fs.ErrorIsFile) {
		return nil, fmt.Errorf("opening rclone remote %q: %w", remote, err)
	}
	if errors.Is(err, fs.ErrorIsFile) {
		return nil, fmt.Errorf("rclone remote %q points to a file, not a directory", remote)
	}
	return &Rclone{f: f}, nil
}

func isNotFound(err error) bool {
	return errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound)
}

func (r *Rclone) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := r.f.NewObject(ctx, key)
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return obj.Open(ctx)
}

func (r *Rclone) Put(ctx context.Context, key string, rd io.Reader, size int64) error {
	_, err := operations.Rcat(ctx, r.f, key, io.NopCloser(rd), time.Now(), nil)
	return err
}

func (r *Rclone) Delete(ctx context.Context, key string) error {
	obj, err := r.f.NewObject(ctx, key)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	return obj.Remove(ctx)
}

func (r *Rclone) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	err := walk.ListR(ctx, r.f, prefix, true, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		for _, e := range entries {
			if o, ok := e.(fs.Object); ok {
				keys = append(keys, o.Remote())
			}
		}
		return nil
	})
	if err != nil && !isNotFound(err) {
		return nil, err
	}
	return keys, nil
}

func (r *Rclone) ListDirs(ctx context.Context, prefix string) ([]string, error) {
	entries, err := r.f.List(ctx, prefix)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if d, ok := e.(fs.Directory); ok {
			dirs = append(dirs, path.Base(d.Remote()))
		}
	}
	return dirs, nil
}

func (r *Rclone) Check(ctx context.Context) error {
	_, err := r.f.List(ctx, "")
	if err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

// Encrypted reports whether the remote is, or wraps, an rclone crypt remote.
func (r *Rclone) Encrypted() bool {
	for f := r.f; f != nil; {
		if _, ok := f.(*crypt.Fs); ok {
			return true
		}
		unwrap := f.Features().UnWrap
		if unwrap == nil {
			return false
		}
		f = unwrap()
	}
	return false
}
