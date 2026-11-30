package profile

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestFilterAllowed(t *testing.T) {
	def := NewFilter(nil, nil)
	cases := []struct {
		f    Filter
		path string
		want bool
	}{
		{def, "Local Extension Settings/abc/000123.ldb", true},
		{def, "Local Extension Settings/abc/MANIFEST-000001", true},
		{def, "Bookmarks", true},
		{def, "Cookies", false},
		{def, "Extensions/x/Cache/a", false},
		{def, "IndexedDB/x", false},
		{def, "../etc/passwd", false},
		{NewFilter([]string{"."}, []string{"Cache"}), "IndexedDB/x/000005.ldb", true},
		{NewFilter([]string{"."}, []string{"Cache"}), "Cache/data_0", false},
	}
	for _, c := range cases {
		if got := c.f.Allowed(c.path); got != c.want {
			t.Errorf("Allowed(%q) with include %v = %v, want %v", c.path, c.f.Include, got, c.want)
		}
	}
}

func TestHeliumRunning(t *testing.T) {
	dir := t.TempDir()
	if HeliumRunning(dir) {
		t.Fatal("no lock: want not running")
	}
	host, _ := os.Hostname()
	lock := filepath.Join(dir, "SingletonLock")

	set := func(target string) {
		os.Remove(lock)
		if err := os.Symlink(target, lock); err != nil {
			t.Fatal(err)
		}
	}
	set(host + "-" + strconv.Itoa(os.Getpid()))
	if !HeliumRunning(dir) {
		t.Error("lock held by a live pid: want running")
	}
	set(host + "-999999999")
	if HeliumRunning(dir) {
		t.Error("lock held by a dead pid: want not running")
	}
	set("some-other-host-1")
	if !HeliumRunning(dir) {
		t.Error("lock held by another host: want running")
	}
}

func TestScanProfileCache(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "Bookmarks")
	os.WriteFile(p, []byte("one"), 0o600)
	os.MkdirAll(filepath.Join(root, "Cache"), 0o700)
	os.WriteFile(filepath.Join(root, "Cache", "x"), []byte("x"), 0o600)

	cache := map[string]CacheEntry{}
	f := NewFilter([]string{"."}, []string{"Cache"})
	entries, err := ScanProfile(root, f, cache)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries=%v err=%v", entries, err)
	}
	// A cache hit must be used without reading the file.
	c := cache["Bookmarks"]
	c.Sum = "cached"
	cache["Bookmarks"] = c
	entries, _ = ScanProfile(root, f, cache)
	if entries[0].Checksum != "cached" {
		t.Errorf("cache not used: %s", entries[0].Checksum)
	}
	os.Remove(p)
	ScanProfile(root, f, cache)
	if _, ok := cache["Bookmarks"]; ok {
		t.Error("deleted file still in cache")
	}
}
