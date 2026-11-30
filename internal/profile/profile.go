package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// DefaultIncludePaths are synced when the config sets no include_paths.
// "." includes the whole profile directory.
var DefaultIncludePaths = []string{
	"Preferences",
	"Bookmarks",
	"History",
	"Extensions",
	"Local Extension Settings",
}

// DefaultExcludeNames are skipped when the config sets no exclude_names.
// A name matches any single path component.
var DefaultExcludeNames = []string{
	"Cookies",
	"Login Data",
	"Web Data",
	"Network",
	"Cache",
	"GPUCache",
	"Code Cache",
	"Service Worker",
	"Sessions",
}

// Filter decides which files inside a profile are synced.
type Filter struct {
	Include []string
	Exclude []string
}

// NewFilter returns a filter, falling back to the defaults for empty lists.
func NewFilter(include, exclude []string) Filter {
	if len(include) == 0 {
		include = DefaultIncludePaths
	}
	if len(exclude) == 0 {
		exclude = DefaultExcludeNames
	}
	return Filter{Include: include, Exclude: exclude}
}

type Profile struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type LocalState struct {
	Profile struct {
		InfoCache map[string]json.RawMessage `json:"info_cache"`
	} `json:"profile"`
}

func Discover(heliumDir string) ([]Profile, error) {
	localStatePath := filepath.Join(heliumDir, "Local State")
	data, err := os.ReadFile(localStatePath)
	if err != nil {
		defaultPath := filepath.Join(heliumDir, "Default")
		if info, serr := os.Stat(defaultPath); serr == nil && info.IsDir() {
			return []Profile{{Name: "Default", Path: defaultPath}}, nil
		}
		return nil, fmt.Errorf("reading Local State: %w", err)
	}

	var state LocalState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parsing Local State: %w", err)
	}

	var profiles []Profile
	for name := range state.Profile.InfoCache {
		profilePath := filepath.Join(heliumDir, name)
		if info, err := os.Stat(profilePath); err == nil && info.IsDir() {
			profiles = append(profiles, Profile{Name: name, Path: profilePath})
		}
	}

	if len(profiles) == 0 {
		for _, name := range []string{"Default", "Profile 1", "Profile 2", "Profile 3"} {
			profilePath := filepath.Join(heliumDir, name)
			if info, err := os.Stat(profilePath); err == nil && info.IsDir() {
				profiles = append(profiles, Profile{Name: name, Path: profilePath})
			}
		}
	}

	return profiles, nil
}

// Allowed reports whether relPath (relative to the profile directory) is synced.
func (f Filter) Allowed(relPath string) bool {
	relPath = filepath.ToSlash(filepath.Clean(relPath))
	if relPath == "." || relPath == ".." || strings.HasPrefix(relPath, "../") || filepath.IsAbs(relPath) {
		return false
	}
	for _, part := range strings.Split(relPath, "/") {
		for _, excl := range f.Exclude {
			if part == excl {
				return false
			}
		}
	}
	for _, inc := range f.Include {
		inc = filepath.ToSlash(filepath.Clean(inc))
		if inc == "." || relPath == inc || strings.HasPrefix(relPath, inc+"/") {
			return true
		}
	}
	return false
}

type FileEntry struct {
	RelPath  string
	FullPath string
	Checksum string
	Size     int64
}

// CacheEntry remembers the checksum of a file at a given size and mtime.
type CacheEntry struct {
	Size    int64  `json:"s"`
	ModTime int64  `json:"m"`
	Sum     string `json:"h"`
}

// ScanProfile walks root, which holds the profile files (the live profile
// directory or the same directory inside a snapshot). cache may be nil; when
// set, files whose size and mtime are unchanged are not read again, and the
// cache is updated in place.
func ScanProfile(root string, filter Filter, cache map[string]CacheEntry) ([]FileEntry, error) {
	var entries []FileEntry
	seen := make(map[string]bool)

	walkFn := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return nil
		}
		if d.IsDir() {
			for _, excl := range filter.Exclude {
				if d.Name() == excl {
					return filepath.SkipDir
				}
			}
			return nil
		}
		rel = filepath.ToSlash(rel)
		if seen[rel] || !d.Type().IsRegular() || !filter.Allowed(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		mtime := info.ModTime().UnixNano()
		sum := ""
		if c, ok := cache[rel]; ok && c.Size == info.Size() && c.ModTime == mtime {
			sum = c.Sum
		} else {
			sum, err = checksumFile(path)
			if err != nil {
				return nil
			}
		}
		if cache != nil {
			cache[rel] = CacheEntry{Size: info.Size(), ModTime: mtime, Sum: sum}
		}
		seen[rel] = true
		entries = append(entries, FileEntry{RelPath: rel, FullPath: path, Checksum: sum, Size: info.Size()})
		return nil
	}

	if _, err := os.Stat(root); err != nil {
		return nil, fmt.Errorf("profile directory: %w", err)
	}
	for _, inc := range filter.Include {
		start := filepath.Join(root, filepath.Clean(inc))
		if _, err := os.Lstat(start); err != nil {
			continue
		}
		if err := filepath.WalkDir(start, walkFn); err != nil {
			return nil, fmt.Errorf("walking %s: %w", start, err)
		}
	}
	for k := range cache {
		if !seen[k] {
			delete(cache, k)
		}
	}
	return entries, nil
}

func checksumFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// HeliumRunning reports whether a Helium process holds heliumDir.
//
// Chromium's SingletonLock is a symlink to "<hostname>-<pid>" whose target does
// not exist, so it must be read with Lstat/Readlink, not Stat.
func HeliumRunning(heliumDir string) bool {
	lock := filepath.Join(heliumDir, "SingletonLock")
	target, err := os.Readlink(lock)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) && errors.Is(pe.Err, fs.ErrNotExist) {
			return false
		}
		// Exists but is not a symlink, or cannot be read: assume running.
		return true
	}
	i := strings.LastIndex(target, "-")
	if i < 0 {
		return true
	}
	host, pidStr := target[:i], target[i+1:]
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return true
	}
	if hn, err := os.Hostname(); err != nil || hn != host {
		// Held by another host (shared home directory): cannot check the pid.
		return true
	}
	err = syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
