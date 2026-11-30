package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/stonespren/helium-sync/internal/config"
	"github.com/stonespren/helium-sync/internal/profile"
)

const pruneInterval = 24 * time.Hour

// Backup is one restorable point in time.
type Backup struct {
	Stamp string
	Time  time.Time
	Files int
}

// GetRemoteProfiles returns the profiles that have data in the store.
func (e *Engine) GetRemoteProfiles(ctx context.Context) ([]string, error) {
	return e.remote.Profiles(ctx)
}

// Backups lists the restorable points of a profile, newest first.
func (e *Engine) Backups(ctx context.Context, name string) ([]Backup, error) {
	stamps, err := e.remote.History(ctx, name)
	if err != nil {
		return nil, err
	}
	out := make([]Backup, 0, len(stamps))
	for _, s := range stamps {
		t, _ := time.Parse(stampLayout, s)
		b := Backup{Stamp: s, Time: t, Files: -1}
		if m, err := e.remote.getManifest(ctx, historyKey(name, s)); err == nil && m != nil {
			b.Files = len(m.FileChecksums)
		}
		out = append(out, b)
	}
	return out, nil
}

// RestoreProfile replaces the synced files of prof with the backup whose stamp
// starts with at, or with the current remote state when at is empty.
func (e *Engine) RestoreProfile(ctx context.Context, prof profile.Profile, at string) (*SyncResult, error) {
	if profile.HeliumRunning(e.cfg.HeliumDir) {
		return nil, fmt.Errorf("Helium is running; close it before restoring")
	}
	e.logger.Infof("restoring profile: %s (at %q)", prof.Name, at)
	result := &SyncResult{ProfileName: prof.Name}

	manifest, stamp, err := e.remote.At(ctx, prof.Name, at)
	if err != nil {
		return nil, err
	}
	if manifest == nil {
		return nil, fmt.Errorf("no remote data found for profile %s", prof.Name)
	}
	if stamp != "" {
		e.logger.Infof("restoring backup %s", stamp)
	}

	e.startProgress("Restoring", len(manifest.FileChecksums))
	for rel, sum := range manifest.FileChecksums {
		if !e.filter.Allowed(rel) {
			result.Skipped++
			e.incrementProgress()
			continue
		}
		if err := e.remote.FetchObject(ctx, prof.Name, sum, filepath.Join(prof.Path, filepath.FromSlash(rel))); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("restore %s: %v", rel, err))
		} else {
			result.Downloaded++
		}
		e.incrementProgress()
	}
	e.finishProgress()

	if len(result.Errors) > 0 {
		return result, fmt.Errorf("%d files failed to restore; the profile is partly restored, run restore again", len(result.Errors))
	}

	// Files the backup does not have must go, or LevelDB replays a newer log
	// over the restored tables.
	local, err := profile.ScanProfile(prof.Path, e.filter, nil)
	if err != nil {
		return result, fmt.Errorf("scanning restored profile: %w", err)
	}
	for _, f := range local {
		if _, ok := manifest.FileChecksums[f.RelPath]; !ok {
			if err := os.Remove(f.FullPath); err != nil && !os.IsNotExist(err) {
				result.Errors = append(result.Errors, fmt.Sprintf("remove %s: %v", f.RelPath, err))
				continue
			}
			result.Deleted++
		}
	}

	deviceID, _ := config.GetDeviceID()
	now := time.Now().UTC()
	if err := e.remote.Publish(ctx, prof.Name, &Manifest{
		DeviceID:          deviceID,
		LastSyncTimestamp: now,
		FileChecksums:     manifest.FileChecksums,
	}); err != nil {
		return result, fmt.Errorf("publishing restored state: %w", err)
	}
	e.saveLastSyncTime(prof.Name, now)
	e.saveLocalManifest(prof.Name, manifest.FileChecksums)

	e.logger.Infof("restore complete for %s: downloaded=%d removed=%d errors=%d",
		prof.Name, result.Downloaded, result.Deleted, len(result.Errors))
	return result, nil
}

// selectKeep returns the stamps to keep: the keepLast newest, plus the newest
// of each of the keepDaily most recent UTC days. stamps is newest first.
func selectKeep(stamps []string, keepLast, keepDaily int) map[string]bool {
	keep := make(map[string]bool)
	for i, s := range stamps {
		if i < keepLast {
			keep[s] = true
		}
	}
	days := make(map[string]bool)
	for _, s := range stamps {
		day := s[:8]
		if days[day] {
			continue
		}
		if len(days) >= keepDaily {
			break
		}
		days[day] = true
		keep[s] = true
	}
	return keep
}

// PruneResult reports what Prune removed.
type PruneResult struct {
	Manifests int
	Objects   int
}

// Prune removes backups outside the retention policy and the objects that no
// remaining backup references.
func (e *Engine) Prune(ctx context.Context, name string) (*PruneResult, error) {
	res := &PruneResult{}
	current, err := e.remote.Current(ctx, name)
	if err != nil || current == nil {
		return res, err
	}
	stamps, err := e.remote.History(ctx, name)
	if err != nil {
		return res, err
	}
	keep := selectKeep(stamps, e.cfg.KeepLast, e.cfg.KeepDaily)

	referenced := make(map[string]bool)
	for _, sum := range current.FileChecksums {
		referenced[sum] = true
	}
	for s := range keep {
		m, err := e.remote.getManifest(ctx, historyKey(name, s))
		if err != nil || m == nil {
			return res, fmt.Errorf("reading backup %s, nothing pruned: %v", s, err)
		}
		for _, sum := range m.FileChecksums {
			referenced[sum] = true
		}
	}

	for _, s := range stamps {
		if keep[s] {
			continue
		}
		if err := e.remote.store.Delete(ctx, historyKey(name, s)); err != nil {
			return res, fmt.Errorf("deleting backup %s: %w", s, err)
		}
		res.Manifests++
	}

	objects, err := e.remote.store.List(ctx, objectsDir(name))
	if err != nil {
		return res, err
	}
	for _, key := range objects {
		if referenced[path.Base(key)] {
			continue
		}
		if err := e.remote.store.Delete(ctx, key); err != nil {
			return res, fmt.Errorf("deleting %s: %w", key, err)
		}
		res.Objects++
	}

	e.saveTime("last_prune_"+name, time.Now().UTC())
	return res, nil
}

func (e *Engine) maybePrune(ctx context.Context, name string) {
	if t, err := readTime("last_prune_" + name); err == nil && time.Since(t) < pruneInterval {
		return
	}
	res, err := e.Prune(ctx, name)
	if err != nil {
		e.logger.Error("prune failed for "+name, err)
		return
	}
	e.logger.Infof("pruned %s: %d backups, %d objects", name, res.Manifests, res.Objects)
}

// --- Checksum cache ---

func checksumCachePath(name string) string {
	return filepath.Join(config.StateDir(), fmt.Sprintf("checksums_%s.json", name))
}

func (e *Engine) loadChecksumCache(name string) map[string]profile.CacheEntry {
	cache := make(map[string]profile.CacheEntry)
	data, err := os.ReadFile(checksumCachePath(name))
	if err != nil {
		return cache
	}
	if err := json.Unmarshal(data, &cache); err != nil {
		return make(map[string]profile.CacheEntry)
	}
	return cache
}

func (e *Engine) saveChecksumCache(name string, cache map[string]profile.CacheEntry) {
	data, err := json.Marshal(cache)
	if err != nil {
		return
	}
	os.MkdirAll(config.StateDir(), 0o700)
	if err := os.WriteFile(checksumCachePath(name), data, 0o600); err != nil {
		e.logger.Error("saving checksum cache", err)
	}
}

func (e *Engine) saveTime(file string, t time.Time) {
	os.MkdirAll(config.StateDir(), 0o700)
	os.WriteFile(filepath.Join(config.StateDir(), file), []byte(t.Format(time.RFC3339)), 0o600)
}

func readTime(file string) (time.Time, error) {
	data, err := os.ReadFile(filepath.Join(config.StateDir(), file))
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, string(data))
}
