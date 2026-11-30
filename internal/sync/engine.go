// Package sync implements the core synchronization engine for helium-sync.
package sync

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/stonespren/helium-sync/internal/config"
	"github.com/stonespren/helium-sync/internal/profile"
	"github.com/stonespren/helium-sync/internal/snapshot"
)

const (
	// Minimum seconds between sync runs to debounce rapid changes.
	debounceSeconds = 30
)

// Delta describes what changed for a file using three-way comparison.
type Delta struct {
	RelPath       string
	LocalOnly     bool // exists locally but not in baseline or remote (new local)
	RemoteOnly    bool // exists in remote but not in baseline or local (new remote)
	LocalChanged  bool // local differs from baseline, remote matches baseline
	RemoteChanged bool // remote differs from baseline, local matches baseline
	BothChanged   bool // both local and remote differ from baseline
	LocalDeleted  bool // was in baseline, gone locally, still in remote
	RemoteDeleted bool // was in baseline, gone remotely, still locally
}

// SyncResult contains the result of a sync operation.
type SyncResult struct {
	ProfileName string
	Uploaded    int
	Downloaded  int
	Deleted     int
	Skipped     int
	Errors      []string
}

// ConflictChoice represents a user's conflict resolution choice.
type ConflictChoice int

const (
	ChoiceKeepLocal  ConflictChoice = 1
	ChoiceKeepRemote ConflictChoice = 2
)

// Engine performs sync operations.
type Engine struct {
	cfg      *config.Config
	remote   *Remote
	filter   profile.Filter
	logger   *Logger
	progress *ProgressBar
}

// NewEngine creates a new sync engine.
func NewEngine(cfg *config.Config) (*Engine, error) {
	store, err := newStore(context.Background(), cfg)
	if err != nil {
		return nil, fmt.Errorf("opening %s backend: %w", cfg.Backend, err)
	}
	if cfg.EncryptionRequired() && !store.Encrypted() {
		return nil, fmt.Errorf("the %s backend does not encrypt on this machine: use an rclone crypt remote, or set require_encryption to false", cfg.Backend)
	}
	return &Engine{
		cfg:    cfg,
		remote: &Remote{store: store},
		filter: profile.NewFilter(cfg.IncludePaths, cfg.ExcludeNames),
		logger: WithComponent("sync"),
	}, nil
}

// SetProgress attaches a progress bar to the engine for interactive display.
func (e *Engine) SetProgress(p *ProgressBar) {
	e.progress = p
	SetActiveProgress(p)
}

func (e *Engine) startProgress(label string, total int) {
	if e.progress != nil {
		e.progress.Start(label, total)
	}
}

func (e *Engine) incrementProgress() {
	if e.progress != nil {
		e.progress.Increment()
	}
}

func (e *Engine) finishProgress() {
	if e.progress != nil {
		e.progress.Finish()
	}
}

// readRoot returns the directory to read prof from and a release function.
// With a ZFS snapshot the profile is read at one point in time, so SQLite and
// LevelDB files are consistent with each other even while Helium writes.
func (e *Engine) readRoot(ctx context.Context, prof profile.Profile, running bool) (string, func(), error) {
	noop := func() {}
	if e.cfg.Snapshot != "none" {
		snap, err := snapshot.Take(ctx, prof.Path)
		if err == nil {
			e.logger.Debugf("reading %s from snapshot %s@%s", prof.Name, snap.Dataset, snap.Name)
			return snap.Path, func() {
				if err := snap.Release(context.Background()); err != nil {
					e.logger.Error("releasing snapshot", err)
				}
			}, nil
		}
		if e.cfg.Snapshot == "zfs" {
			return "", noop, fmt.Errorf("taking snapshot: %w", err)
		}
		if err != snapshot.ErrUnsupported {
			e.logger.Warnf("snapshot failed, falling back to the live profile: %v", err)
		}
	}
	if running {
		return "", noop, fmt.Errorf("Helium is running and no snapshot is available; skipping %s to avoid copying databases mid-write", prof.Name)
	}
	return prof.Path, noop, nil
}

// writesLocal reports whether applying d changes files in the local profile.
func writesLocal(d Delta, choice ConflictChoice) bool {
	return d.RemoteOnly || d.RemoteChanged || d.RemoteDeleted || (d.BothChanged && choice == ChoiceKeepRemote)
}

// SyncProfile synchronizes a single profile using three-way merge.
func (e *Engine) SyncProfile(ctx context.Context, prof profile.Profile, interactive bool) (*SyncResult, error) {
	e.logger.Infof("starting sync for profile: %s", prof.Name)
	result := &SyncResult{ProfileName: prof.Name}

	if lastSync, err := GetLastSyncTime(prof.Name); err == nil {
		elapsed := time.Since(lastSync).Seconds()
		if elapsed < debounceSeconds {
			e.logger.Infof("debounce: last sync was %.0fs ago, skipping (threshold %ds)", elapsed, debounceSeconds)
			return result, nil
		}
	}

	running := profile.HeliumRunning(e.cfg.HeliumDir)
	root, release, err := e.readRoot(ctx, prof, running)
	if err != nil {
		return nil, err
	}
	defer release()

	e.logger.Debug("scanning profile")
	cache := e.loadChecksumCache(prof.Name)
	localFiles, err := profile.ScanProfile(root, e.filter, cache)
	if err != nil {
		return nil, fmt.Errorf("scanning profile %s: %w", prof.Name, err)
	}
	e.saveChecksumCache(prof.Name, cache)

	localChecksums := make(map[string]string, len(localFiles))
	localFileMap := make(map[string]profile.FileEntry, len(localFiles))
	for _, f := range localFiles {
		localChecksums[f.RelPath] = f.Checksum
		localFileMap[f.RelPath] = f
	}

	deviceID, err := config.GetDeviceID()
	if err != nil {
		return nil, fmt.Errorf("getting device ID: %w", err)
	}

	remoteManifest, err := e.remote.Current(ctx, prof.Name)
	if err != nil {
		return nil, fmt.Errorf("getting remote manifest: %w", err)
	}

	if remoteManifest == nil {
		e.logger.Info("no remote manifest found, performing initial upload")
		res, err := e.initialUpload(ctx, prof, localFiles, localChecksums, deviceID)
		if err != nil {
			return nil, err
		}
		e.saveLocalManifest(prof.Name, localChecksums)
		e.maybePrune(ctx, prof.Name)
		return res, nil
	}

	baseline := e.loadLocalManifest(prof.Name)
	deltas := computeThreeWayDeltas(baseline, localChecksums, remoteManifest.FileChecksums)
	if len(deltas) == 0 {
		e.logger.Info("no changes detected")
		e.saveLastSyncTime(prof.Name, time.Now().UTC())
		e.maybePrune(ctx, prof.Name)
		return result, nil
	}

	var conflicts []Delta
	for _, d := range deltas {
		if d.BothChanged {
			conflicts = append(conflicts, d)
		}
	}

	conflictChoice := ChoiceKeepLocal
	if len(conflicts) > 0 {
		if interactive {
			choice, err := promptConflictResolution(conflicts)
			if err != nil {
				return nil, fmt.Errorf("conflict resolution: %w", err)
			}
			conflictChoice = choice
		} else {
			localLastSync, _ := GetLastSyncTime(prof.Name)
			if remoteManifest.LastSyncTimestamp.After(localLastSync) {
				conflictChoice = ChoiceKeepRemote
			}
			e.logger.Infof("background conflict resolution: keeping %s (last-writer-wins)",
				map[ConflictChoice]string{ChoiceKeepLocal: "local", ChoiceKeepRemote: "remote"}[conflictChoice])
		}
	}

	if running {
		for _, d := range deltas {
			if writesLocal(d, conflictChoice) {
				return nil, fmt.Errorf("another device changed %s; close Helium and sync again to apply those changes", prof.Name)
			}
		}
	}

	// Objects referenced by the current manifest are already stored.
	stored := make(map[string]bool, len(remoteManifest.FileChecksums))
	for _, sum := range remoteManifest.FileChecksums {
		stored[sum] = true
	}

	merged := make(map[string]string, len(localChecksums))
	for k, v := range localChecksums {
		merged[k] = v
	}

	upload := func(rel string) {
		entry, ok := localFileMap[rel]
		if !ok {
			return
		}
		if !stored[entry.Checksum] {
			e.logger.Debugf("uploading: %s", rel)
			if err := e.remote.PutObject(ctx, prof.Name, entry.Checksum, entry.FullPath); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("upload %s: %v", rel, err))
				return
			}
			stored[entry.Checksum] = true
		}
		result.Uploaded++
		merged[rel] = entry.Checksum
	}
	download := func(rel string) {
		sum := remoteManifest.FileChecksums[rel]
		e.logger.Debugf("downloading: %s", rel)
		if err := e.remote.FetchObject(ctx, prof.Name, sum, filepath.Join(prof.Path, rel)); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("download %s: %v", rel, err))
			return
		}
		result.Downloaded++
		merged[rel] = sum
	}

	e.startProgress("Syncing", len(deltas))
	for _, d := range deltas {
		switch {
		case d.LocalOnly, d.LocalChanged:
			upload(d.RelPath)
		case d.RemoteOnly, d.RemoteChanged:
			download(d.RelPath)
		case d.BothChanged:
			if conflictChoice == ChoiceKeepLocal {
				if _, ok := localFileMap[d.RelPath]; ok {
					upload(d.RelPath)
				} else {
					delete(merged, d.RelPath)
					result.Deleted++
				}
			} else if _, ok := remoteManifest.FileChecksums[d.RelPath]; ok {
				download(d.RelPath)
			} else {
				if err := os.Remove(filepath.Join(prof.Path, d.RelPath)); err != nil && !os.IsNotExist(err) {
					result.Errors = append(result.Errors, fmt.Sprintf("local delete %s: %v", d.RelPath, err))
				} else {
					delete(merged, d.RelPath)
					result.Deleted++
				}
			}
		case d.LocalDeleted:
			// Objects stay for older backups; prune removes them when unreferenced.
			delete(merged, d.RelPath)
			result.Deleted++
		case d.RemoteDeleted:
			if err := os.Remove(filepath.Join(prof.Path, d.RelPath)); err != nil && !os.IsNotExist(err) {
				result.Errors = append(result.Errors, fmt.Sprintf("local delete %s: %v", d.RelPath, err))
				continue
			}
			result.Deleted++
			delete(merged, d.RelPath)
		}
		e.incrementProgress()
	}
	e.finishProgress()

	// A manifest that misses a failed file would delete it on the next run.
	if len(result.Errors) > 0 {
		return result, fmt.Errorf("%d transfers failed for %s; nothing published, the next run retries", len(result.Errors), prof.Name)
	}

	now := time.Now().UTC()
	if err := e.remote.Publish(ctx, prof.Name, &Manifest{
		DeviceID:          deviceID,
		LastSyncTimestamp: now,
		FileChecksums:     merged,
	}); err != nil {
		return nil, fmt.Errorf("updating manifest: %w", err)
	}

	e.saveLastSyncTime(prof.Name, now)
	e.saveLocalManifest(prof.Name, merged)
	e.logger.Infof("sync complete for %s: uploaded=%d downloaded=%d deleted=%d errors=%d",
		prof.Name, result.Uploaded, result.Downloaded, result.Deleted, len(result.Errors))

	e.maybePrune(ctx, prof.Name)
	return result, nil
}

// SyncAllProfiles syncs all discovered profiles, filtered by config if set.
func (e *Engine) SyncAllProfiles(ctx context.Context, interactive bool) ([]*SyncResult, error) {
	profiles, err := profile.Discover(e.cfg.HeliumDir)
	if err != nil {
		return nil, fmt.Errorf("discovering profiles: %w", err)
	}
	if len(profiles) == 0 {
		return nil, fmt.Errorf("no profiles found in %s", e.cfg.HeliumDir)
	}

	if len(e.cfg.SyncProfiles) > 0 {
		allowed := make(map[string]bool, len(e.cfg.SyncProfiles))
		for _, name := range e.cfg.SyncProfiles {
			allowed[name] = true
		}
		var filtered []profile.Profile
		for _, prof := range profiles {
			if allowed[prof.Name] {
				filtered = append(filtered, prof)
			} else {
				e.logger.Debugf("skipping profile %s (not in sync_profiles)", prof.Name)
			}
		}
		profiles = filtered
		if len(profiles) == 0 {
			return nil, fmt.Errorf("no matching profiles found for sync_profiles config")
		}
	}

	var results []*SyncResult
	for _, prof := range profiles {
		result, err := e.SyncProfile(ctx, prof, interactive)
		if err != nil {
			e.logger.Error(fmt.Sprintf("sync failed for %s", prof.Name), err)
			results = append(results, &SyncResult{ProfileName: prof.Name, Errors: []string{err.Error()}})
			continue
		}
		results = append(results, result)
	}
	return results, nil
}

// initialUpload uploads all files for the first time.
func (e *Engine) initialUpload(ctx context.Context, prof profile.Profile, files []profile.FileEntry, checksums map[string]string, deviceID string) (*SyncResult, error) {
	result := &SyncResult{ProfileName: prof.Name}
	uploaded := make(map[string]bool)
	published := make(map[string]string, len(checksums))

	e.startProgress("Uploading", len(files))
	for _, f := range files {
		if !uploaded[f.Checksum] {
			e.logger.Debugf("uploading (initial): %s", f.RelPath)
			if err := e.remote.PutObject(ctx, prof.Name, f.Checksum, f.FullPath); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("upload %s: %v", f.RelPath, err))
				e.incrementProgress()
				continue
			}
			uploaded[f.Checksum] = true
		}
		published[f.RelPath] = f.Checksum
		result.Uploaded++
		e.incrementProgress()
	}
	e.finishProgress()

	if len(result.Errors) > 0 {
		return nil, fmt.Errorf("%d uploads failed for %s: %s", len(result.Errors), prof.Name, result.Errors[0])
	}

	now := time.Now().UTC()
	if err := e.remote.Publish(ctx, prof.Name, &Manifest{
		DeviceID:          deviceID,
		LastSyncTimestamp: now,
		FileChecksums:     published,
	}); err != nil {
		return nil, fmt.Errorf("initial manifest upload: %w", err)
	}
	e.saveLastSyncTime(prof.Name, now)
	return result, nil
}

// AcquireLock attempts to acquire a file lock for safe concurrent execution.
func AcquireLock() (*os.File, error) {
	lockPath := config.LockFilePath()
	dir := filepath.Dir(lockPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("creating lock dir: %w", err)
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("opening lock file: %w", err)
	}

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("another sync is already running")
	}

	return f, nil
}

// ReleaseLock releases the file lock.
func ReleaseLock(f *os.File) {
	if f != nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		os.Remove(config.LockFilePath())
	}
}

// computeThreeWayDeltas computes deltas using baseline, local, and remote checksums.
// baseline is the state at last successful sync (nil map for first sync on this device).
// This enables correct bidirectional sync: we can tell whether a difference is
// a local change, a remote change, or a conflict.
func computeThreeWayDeltas(baseline, local, remote map[string]string) []Delta {
	var deltas []Delta

	allPaths := make(map[string]bool)
	for p := range baseline {
		allPaths[p] = true
	}
	for p := range local {
		allPaths[p] = true
	}
	for p := range remote {
		allPaths[p] = true
	}

	for path := range allPaths {
		baseSum, inBase := baseline[path]
		localSum, inLocal := local[path]
		remoteSum, inRemote := remote[path]

		localSame := inLocal && inBase && localSum == baseSum
		remoteSame := inRemote && inBase && remoteSum == baseSum
		localNew := inLocal && !inBase
		remoteNew := inRemote && !inBase
		localGone := !inLocal && inBase
		remoteGone := !inRemote && inBase

		switch {
		// Both match baseline or each other — no change
		case inLocal && inRemote && localSum == remoteSum:
			continue

		// New file only on local side (not in baseline, not in remote)
		case localNew && !inRemote:
			deltas = append(deltas, Delta{RelPath: path, LocalOnly: true})

		// New file only on remote side (not in baseline, not in local)
		case remoteNew && !inLocal:
			deltas = append(deltas, Delta{RelPath: path, RemoteOnly: true})

		// Local changed from baseline, remote unchanged
		case inLocal && inRemote && !localSame && remoteSame:
			deltas = append(deltas, Delta{RelPath: path, LocalChanged: true})

		// Remote changed from baseline, local unchanged
		case inLocal && inRemote && localSame && !remoteSame:
			deltas = append(deltas, Delta{RelPath: path, RemoteChanged: true})

		// Both changed from baseline differently
		case inLocal && inRemote && !localSame && !remoteSame && localSum != remoteSum:
			deltas = append(deltas, Delta{RelPath: path, BothChanged: true})

		// File deleted locally (was in baseline, still in remote, gone locally)
		case localGone && inRemote && remoteSame:
			deltas = append(deltas, Delta{RelPath: path, LocalDeleted: true})

		// File deleted remotely (was in baseline, still locally, gone in remote)
		case remoteGone && inLocal && localSame:
			deltas = append(deltas, Delta{RelPath: path, RemoteDeleted: true})

		// File deleted locally but remote also changed — conflict, treat as BothChanged
		case localGone && inRemote && !remoteSame:
			deltas = append(deltas, Delta{RelPath: path, BothChanged: true})

		// File deleted remotely but local also changed — conflict, treat as BothChanged
		case remoteGone && inLocal && !localSame:
			deltas = append(deltas, Delta{RelPath: path, BothChanged: true})

		// Both new but different content
		case localNew && remoteNew && localSum != remoteSum:
			deltas = append(deltas, Delta{RelPath: path, BothChanged: true})

		// Both deleted — nothing to do
		case localGone && remoteGone:
			continue

		// Fallback: if local and remote differ, treat as local changed (last-writer-wins)
		default:
			if inLocal && (!inRemote || localSum != remoteSum) {
				deltas = append(deltas, Delta{RelPath: path, LocalChanged: true})
			} else if inRemote && !inLocal {
				deltas = append(deltas, Delta{RelPath: path, RemoteOnly: true})
			}
		}
	}

	return deltas
}

// promptConflictResolution shows conflicting files and asks the user to choose.
func promptConflictResolution(conflicts []Delta) (ConflictChoice, error) {
	fmt.Println("\nConflict detected: both local and remote have changed since last sync.")
	fmt.Println("The following files are in conflict:")
	for _, c := range conflicts {
		fmt.Printf("  - %s\n", c.RelPath)
	}
	fmt.Println("\nChoose resolution:")
	fmt.Println("  1) Keep local (upload local versions)")
	fmt.Println("  2) Keep remote (download remote versions)")
	fmt.Print("Choice [1/2]: ")

	reader := bufio.NewReader(os.Stdin)
	input, _ := reader.ReadString('\n')
	input = strings.TrimSpace(input)

	switch input {
	case "1":
		return ChoiceKeepLocal, nil
	case "2":
		return ChoiceKeepRemote, nil
	default:
		return ChoiceKeepLocal, fmt.Errorf("invalid choice: %q, aborting", input)
	}
}

// --- Local manifest persistence ---

// localManifestPath returns the path where we store the baseline checksums.
func localManifestPath(profileName string) string {
	return filepath.Join(config.StateDir(), fmt.Sprintf("manifest_%s.json", profileName))
}

// saveLocalManifest persists the merged checksum state after a successful sync.
func (e *Engine) saveLocalManifest(profileName string, checksums map[string]string) {
	stateDir := config.StateDir()
	os.MkdirAll(stateDir, 0700)
	data, err := json.Marshal(checksums)
	if err != nil {
		e.logger.Error("failed to marshal local manifest", err)
		return
	}
	if err := os.WriteFile(localManifestPath(profileName), data, 0600); err != nil {
		e.logger.Error("failed to save local manifest", err)
	}
}

// loadLocalManifest reads the baseline checksum state from last successful sync.
func (e *Engine) loadLocalManifest(profileName string) map[string]string {
	data, err := os.ReadFile(localManifestPath(profileName))
	if err != nil {
		return make(map[string]string) // empty baseline = first sync on this device
	}
	var checksums map[string]string
	if err := json.Unmarshal(data, &checksums); err != nil {
		e.logger.Warn("corrupt local manifest, treating as first sync")
		return make(map[string]string)
	}
	return checksums
}

// --- Time persistence ---

func (e *Engine) saveLastSyncTime(profileName string, t time.Time) {
	stateDir := config.StateDir()
	os.MkdirAll(stateDir, 0700)
	path := filepath.Join(stateDir, fmt.Sprintf("last_sync_%s", profileName))
	os.WriteFile(path, []byte(t.Format(time.RFC3339)), 0600)
}

// GetLastSyncTime reads the last sync time for a profile.
func GetLastSyncTime(profileName string) (time.Time, error) {
	path := filepath.Join(config.StateDir(), fmt.Sprintf("last_sync_%s", profileName))
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, string(data))
}
