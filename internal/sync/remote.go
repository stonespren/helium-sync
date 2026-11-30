package sync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/stonespren/helium-sync/internal/config"
	"github.com/stonespren/helium-sync/internal/storage"
)

const (
	profilesPrefix  = "helium-profiles"
	manifestVersion = 2
	stampLayout     = "20060102T150405Z"
)

// Manifest is the state of one profile at one point in time. Files are stored
// by content under objects/, so every kept manifest can be restored.
type Manifest struct {
	Version           int               `json:"version"`
	DeviceID          string            `json:"device_id"`
	LastSyncTimestamp time.Time         `json:"last_sync_timestamp"`
	FileChecksums     map[string]string `json:"file_checksums"`
}

// Remote is the layout of one store:
//
//	helium-profiles/<profile>/manifest.json            current state
//	helium-profiles/<profile>/manifests/<stamp>.json   history
//	helium-profiles/<profile>/objects/<aa>/<sha256>    file contents
type Remote struct {
	store storage.Store
}

func newStore(ctx context.Context, cfg *config.Config) (storage.Store, error) {
	switch cfg.Backend {
	case "rclone":
		if cfg.RcloneRemote == "" {
			return nil, fmt.Errorf("backend rclone needs rclone_remote in the config")
		}
		return storage.NewRclone(ctx, cfg.RcloneRemote)
	default:
		return storage.NewS3(ctx, storage.S3Options{
			Bucket:    cfg.S3Bucket,
			Region:    cfg.S3Region,
			Profile:   cfg.AWSProfile,
			Endpoint:  cfg.S3Endpoint,
			PathStyle: cfg.S3PathStyle,
			SSE:       cfg.SSE,
		})
	}
}

func profileDir(name string) string        { return profilesPrefix + "/" + name }
func currentKey(name string) string        { return profileDir(name) + "/manifest.json" }
func historyDir(name string) string        { return profileDir(name) + "/manifests" }
func objectsDir(name string) string        { return profileDir(name) + "/objects" }
func historyKey(name, stamp string) string { return historyDir(name) + "/" + stamp + ".json" }

func objectKey(name, sum string) string {
	return objectsDir(name) + "/" + sum[:2] + "/" + sum
}

func (r *Remote) getManifest(ctx context.Context, key string) (*Manifest, error) {
	rc, err := r.store.Get(ctx, key)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting %s: %w", key, err)
	}
	defer rc.Close()
	var m Manifest
	if err := json.NewDecoder(rc).Decode(&m); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", key, err)
	}
	if m.Version != manifestVersion {
		return nil, fmt.Errorf("%s has layout version %d, this build reads version %d", key, m.Version, manifestVersion)
	}
	return &m, nil
}

// Current returns the profile's current manifest, or nil if there is none.
func (r *Remote) Current(ctx context.Context, name string) (*Manifest, error) {
	return r.getManifest(ctx, currentKey(name))
}

// Publish writes m as a history entry and then as the current manifest.
func (r *Remote) Publish(ctx context.Context, name string, m *Manifest) error {
	m.Version = manifestVersion
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	stamp := m.LastSyncTimestamp.UTC().Format(stampLayout)
	if err := r.store.Put(ctx, historyKey(name, stamp), bytes.NewReader(data), int64(len(data))); err != nil {
		return fmt.Errorf("writing history manifest: %w", err)
	}
	if err := r.store.Put(ctx, currentKey(name), bytes.NewReader(data), int64(len(data))); err != nil {
		return fmt.Errorf("writing manifest: %w", err)
	}
	return nil
}

// History returns the stamps of the profile's history manifests, newest first.
func (r *Remote) History(ctx context.Context, name string) ([]string, error) {
	keys, err := r.store.List(ctx, historyDir(name))
	if err != nil {
		return nil, err
	}
	var stamps []string
	for _, k := range keys {
		base := path.Base(k)
		if !strings.HasSuffix(base, ".json") {
			continue
		}
		stamp := strings.TrimSuffix(base, ".json")
		if _, err := time.Parse(stampLayout, stamp); err == nil {
			stamps = append(stamps, stamp)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(stamps)))
	return stamps, nil
}

// At returns the history manifest whose stamp starts with prefix. An empty
// prefix returns the current manifest.
func (r *Remote) At(ctx context.Context, name, prefix string) (*Manifest, string, error) {
	if prefix == "" {
		m, err := r.Current(ctx, name)
		return m, "", err
	}
	stamps, err := r.History(ctx, name)
	if err != nil {
		return nil, "", err
	}
	var match []string
	for _, s := range stamps {
		if strings.HasPrefix(s, prefix) {
			match = append(match, s)
		}
	}
	switch len(match) {
	case 0:
		return nil, "", fmt.Errorf("no backup of %s matches %q", name, prefix)
	case 1:
	default:
		return nil, "", fmt.Errorf("%q matches %d backups of %s, be more specific", prefix, len(match), name)
	}
	m, err := r.getManifest(ctx, historyKey(name, match[0]))
	if err != nil {
		return nil, "", err
	}
	if m == nil {
		return nil, "", fmt.Errorf("backup %s disappeared", match[0])
	}
	return m, match[0], nil
}

// PutObject uploads the file at localPath as the object for sum.
func (r *Remote) PutObject(ctx context.Context, name, sum, localPath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return r.store.Put(ctx, objectKey(name, sum), f, info.Size())
}

// FetchObject downloads the object for sum to dest, replacing dest atomically.
func (r *Remote) FetchObject(ctx context.Context, name, sum, dest string) error {
	rc, err := r.store.Get(ctx, objectKey(name, sum))
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".helium-sync-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(tmp, io.TeeReader(rc, h)); err != nil {
		tmp.Close()
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		tmp.Close()
		return fmt.Errorf("object %s is damaged: content hashes to %s", sum, got)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}

// Profiles lists the profile names that have data in the store.
func (r *Remote) Profiles(ctx context.Context) ([]string, error) {
	return r.store.ListDirs(ctx, profilesPrefix)
}
