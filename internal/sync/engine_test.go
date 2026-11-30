package sync

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/obscure"

	"github.com/stonespren/helium-sync/internal/config"
	"github.com/stonespren/helium-sync/internal/profile"
)

func TestSelectKeep(t *testing.T) {
	stamps := []string{
		"20261130T120000Z", "20261130T110000Z", "20261130T100000Z",
		"20261129T230000Z", "20261129T080000Z",
		"20261127T120000Z",
	}
	got := selectKeep(stamps, 2, 2)
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"20261129T230000Z", "20261130T110000Z", "20261130T120000Z"}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("selectKeep = %v, want %v", keys, want)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestBackupRestorePrune runs sync, sync, restore of the first backup and
// prune against an rclone local remote.
func TestBackupRestorePrune(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	heliumDir := filepath.Join(home, "helium")
	remoteDir := filepath.Join(home, "remote")
	prof := profile.Profile{Name: "Default", Path: filepath.Join(heliumDir, "Default")}
	les := filepath.Join(prof.Path, "Local Extension Settings", "ext")

	write(t, filepath.Join(prof.Path, "Bookmarks"), "v1")
	write(t, filepath.Join(les, "000003.ldb"), "table")
	write(t, filepath.Join(les, "MANIFEST-000001"), "manifest")
	write(t, filepath.Join(prof.Path, "Cookies"), "secret")

	cfg := &config.Config{
		HeliumDir:    heliumDir,
		Backend:      "rclone",
		RcloneRemote: remoteDir,
		Snapshot:     "none",
		KeepLast:     1,
		KeepDaily:    0,

		RequireEncryption: noEncryption(),
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	resetDebounce := func() { os.Remove(filepath.Join(config.StateDir(), "last_sync_Default")) }

	res, err := eng.SyncProfile(ctx, prof, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Uploaded != 3 {
		t.Fatalf("initial upload: uploaded %d, want 3 (Cookies excluded, .ldb included)", res.Uploaded)
	}
	first, _ := eng.remote.Current(ctx, "Default")

	// Second state: changed bookmarks, a new LevelDB log.
	time.Sleep(1100 * time.Millisecond)
	resetDebounce()
	write(t, filepath.Join(prof.Path, "Bookmarks"), "v2")
	write(t, filepath.Join(les, "000004.log"), "newer writes")
	res, err = eng.SyncProfile(ctx, prof, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Uploaded != 2 {
		t.Fatalf("second sync: uploaded %d, want 2", res.Uploaded)
	}

	backups, err := eng.Backups(ctx, "Default")
	if err != nil || len(backups) != 2 {
		t.Fatalf("backups = %v, %v; want 2", backups, err)
	}
	oldest := backups[1].Stamp

	// Restore the first backup: v1 is back and the newer log is gone.
	time.Sleep(1100 * time.Millisecond)
	res, err = eng.RestoreProfile(ctx, prof, oldest)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(prof.Path, "Bookmarks")); got != "v1" {
		t.Errorf("Bookmarks after restore = %q, want v1", got)
	}
	if _, err := os.Stat(filepath.Join(les, "000004.log")); !os.IsNotExist(err) {
		t.Errorf("000004.log survived the restore: %v", err)
	}
	if read(t, filepath.Join(prof.Path, "Cookies")) != "secret" {
		t.Error("restore touched an excluded file")
	}
	cur, _ := eng.remote.Current(ctx, "Default")
	if !reflect.DeepEqual(cur.FileChecksums, first.FileChecksums) {
		t.Error("current manifest is not the restored state")
	}

	// The next sync after a restore has nothing to do.
	resetDebounce()
	res, err = eng.SyncProfile(ctx, prof, false)
	if err != nil || res.Uploaded+res.Downloaded+res.Deleted != 0 {
		t.Fatalf("sync after restore: %+v, %v", res, err)
	}

	// keep_last=1: only the newest backup and its objects stay.
	pr, err := eng.Prune(ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Manifests != 2 || pr.Objects != 2 {
		t.Errorf("prune removed %d backups / %d objects, want 2 / 2", pr.Manifests, pr.Objects)
	}
	time.Sleep(1100 * time.Millisecond)
	os.Remove(filepath.Join(prof.Path, "Bookmarks"))
	if _, err := eng.RestoreProfile(ctx, prof, ""); err != nil {
		t.Fatalf("restore after prune: %v", err)
	}
	if read(t, filepath.Join(prof.Path, "Bookmarks")) != "v1" {
		t.Error("restore after prune lost Bookmarks")
	}
}

func TestSyncRefusesLiveProfileWithoutSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	heliumDir := filepath.Join(home, "helium")
	prof := profile.Profile{Name: "Default", Path: filepath.Join(heliumDir, "Default")}
	write(t, filepath.Join(prof.Path, "Bookmarks"), "v1")
	host, _ := os.Hostname()
	if err := os.Symlink(host+"-"+itoaPid(), filepath.Join(heliumDir, "SingletonLock")); err != nil {
		t.Fatal(err)
	}
	eng, err := NewEngine(&config.Config{
		HeliumDir: heliumDir, Backend: "rclone", RcloneRemote: filepath.Join(home, "remote"),
		Snapshot: "none", KeepLast: 1, RequireEncryption: noEncryption(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SyncProfile(context.Background(), prof, false); err == nil {
		t.Fatal("sync of a running profile without snapshot succeeded")
	}
	if _, err := eng.RestoreProfile(context.Background(), prof, ""); err == nil {
		t.Fatal("restore into a running profile succeeded")
	}
}

func itoaPid() string { return strconv.Itoa(os.Getpid()) }

func noEncryption() *bool { b := false; return &b }

func TestRequireEncryption(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := filepath.Join(home, "store")
	t.Setenv("RCLONE_CONFIG_HSTESTCRYPT_TYPE", "crypt")
	t.Setenv("RCLONE_CONFIG_HSTESTCRYPT_REMOTE", store)
	t.Setenv("RCLONE_CONFIG_HSTESTCRYPT_PASSWORD", obscure.MustObscure("test password"))
	t.Setenv("RCLONE_CONFIG_HSTESTALIAS_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_HSTESTALIAS_REMOTE", "hstestcrypt:sub")

	heliumDir := filepath.Join(home, "helium")
	prof := profile.Profile{Name: "Default", Path: filepath.Join(heliumDir, "Default")}
	write(t, filepath.Join(prof.Path, "Bookmarks"), "plaintext-bookmark-marker")

	newEng := func(remote string) (*Engine, error) {
		return NewEngine(&config.Config{
			HeliumDir: heliumDir, Backend: "rclone", RcloneRemote: remote,
			Snapshot: "none", KeepLast: 1,
		})
	}

	if _, err := newEng(filepath.Join(home, "plain")); err == nil {
		t.Fatal("plain remote accepted while encryption is required")
	}
	if _, err := newEng("hstestalias:"); err != nil {
		t.Fatalf("alias to a crypt remote refused: %v", err)
	}
	eng, err := newEng("hstestcrypt:")
	if err != nil {
		t.Fatalf("crypt remote refused: %v", err)
	}
	if _, err := eng.SyncProfile(context.Background(), prof, false); err != nil {
		t.Fatal(err)
	}

	files := 0
	filepath.WalkDir(store, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		files++
		b, _ := os.ReadFile(p)
		for _, needle := range []string{"plaintext-bookmark-marker", "Bookmarks", "file_checksums"} {
			if strings.Contains(string(b), needle) || strings.Contains(p, needle) {
				t.Errorf("%q readable in stored file %s", needle, p)
			}
		}
		return nil
	})
	if files < 3 {
		t.Fatalf("expected an object and two manifests in the store, found %d files", files)
	}
}
