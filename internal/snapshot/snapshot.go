// Package snapshot takes short-lived ZFS snapshots so a running browser's
// profile can be read at a single point in time.
package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const namePrefix = "helium-sync-"

// ErrUnsupported means the path is not on a ZFS dataset.
var ErrUnsupported = errors.New("path is not on a ZFS dataset")

// Snapshot is a ZFS snapshot of the dataset that holds a path.
type Snapshot struct {
	Dataset string
	Name    string
	// Path is the snapshot view of the path passed to Take.
	Path string
}

type mount struct {
	source, fstype, target string
}

func findMount(ctx context.Context, path string) (mount, error) {
	out, err := exec.CommandContext(ctx, "findmnt", "-n", "-r", "-o", "SOURCE,FSTYPE,TARGET", "--target", path).Output()
	if err != nil {
		return mount{}, fmt.Errorf("findmnt %s: %w", path, err)
	}
	fields := strings.Fields(strings.SplitN(string(out), "\n", 2)[0])
	if len(fields) != 3 {
		return mount{}, fmt.Errorf("unexpected findmnt output %q", out)
	}
	return mount{unescape(fields[0]), fields[1], unescape(fields[2])}, nil
}

// unescape decodes the \xHH escapes of findmnt -r.
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			var c byte
			if _, err := fmt.Sscanf(s[i+2:i+4], "%02x", &c); err == nil {
				b.WriteByte(c)
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func zfsBin() string {
	if p, err := exec.LookPath("zfs"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/sbin/zfs", "/sbin/zfs"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "zfs"
}

func zfs(ctx context.Context, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, zfsBin(), args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("zfs %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Take snapshots the ZFS dataset that holds path.
func Take(ctx context.Context, path string) (*Snapshot, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	m, err := findMount(ctx, abs)
	if err != nil {
		return nil, err
	}
	if m.fstype != "zfs" {
		return nil, ErrUnsupported
	}
	rel, err := filepath.Rel(m.target, abs)
	if err != nil {
		return nil, err
	}

	cleanupStale(ctx, m.source, time.Hour)

	name := namePrefix + time.Now().UTC().Format("20060102T150405.000000000Z")
	if err := zfs(ctx, "snapshot", m.source+"@"+name); err != nil {
		return nil, err
	}
	s := &Snapshot{
		Dataset: m.source,
		Name:    name,
		Path:    filepath.Join(m.target, ".zfs", "snapshot", name, rel),
	}
	// The first access mounts the snapshot under .zfs.
	if _, err := os.Stat(s.Path); err != nil {
		s.Release(ctx)
		return nil, fmt.Errorf("snapshot not readable at %s: %w", s.Path, err)
	}
	return s, nil
}

// Release destroys the snapshot.
func (s *Snapshot) Release(ctx context.Context) error {
	full := s.Dataset + "@" + s.Name
	var err error
	for i := 0; i < 3; i++ {
		if err = zfs(ctx, "destroy", full); err == nil {
			return nil
		}
		time.Sleep(time.Second)
	}
	// Still busy (automount in use): let ZFS destroy it once released.
	if derr := zfs(ctx, "destroy", "-d", full); derr == nil {
		return nil
	}
	return err
}

// cleanupStale destroys helium-sync snapshots older than maxAge, left behind
// by a run that was killed before Release.
func cleanupStale(ctx context.Context, dataset string, maxAge time.Duration) {
	out, err := exec.CommandContext(ctx, zfsBin(), "list", "-H", "-p", "-t", "snapshot", "-d", "1", "-o", "name,creation", dataset).Output()
	if err != nil {
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.Contains(fields[0], "@"+namePrefix) {
			continue
		}
		var created int64
		if _, err := fmt.Sscanf(fields[1], "%d", &created); err != nil {
			continue
		}
		if time.Since(time.Unix(created, 0)) > maxAge {
			_ = zfs(ctx, "destroy", fields[0])
		}
	}
}
