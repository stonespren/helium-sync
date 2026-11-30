// Package storage abstracts the remote object store helium-sync writes to.
package storage

import (
	"context"
	"errors"
	"io"
)

// ErrNotFound is returned by Get when the key does not exist.
var ErrNotFound = errors.New("object not found")

// Store is a flat key/value object store. Keys use "/" as separator.
type Store interface {
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	Delete(ctx context.Context, key string) error
	// List returns every key under prefix, recursively, relative to the store root.
	List(ctx context.Context, prefix string) ([]string, error)
	// ListDirs returns the names of the immediate subdirectories of prefix.
	ListDirs(ctx context.Context, prefix string) ([]string, error)
	// Check verifies that the store is reachable.
	Check(ctx context.Context) error
	// Encrypted reports whether the store encrypts data before it leaves this machine.
	Encrypted() bool
}
