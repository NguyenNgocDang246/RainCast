package geocode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestTileCachesOnDisk(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/osm-liberty/5/24/14.png" || r.URL.Query().Get("apiKey") != "k" {
			t.Errorf("url = %s", r.URL)
		}
		w.Write([]byte("png"))
	}))
	defer srv.Close()
	c := New("k", "ua", "")
	c.TileURL = srv.URL
	c.TileDir = t.TempDir()
	v := c.MapVersion(time.Now())

	for range 2 {
		b, err := c.Tile(context.Background(), 5, 24, 14, v)
		if err != nil || string(b) != "png" {
			t.Fatalf("%q %v", b, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (cached)", calls.Load())
	}
	if st := c.Stats(); st.TileFetched != 1 || st.TileCacheHits != 1 {
		t.Fatalf("stats = %+v", st)
	}
	if _, err := os.Stat(c.tilePath(v, 5, 24, 14)); err != nil {
		t.Fatalf("not cached under its version: %v", err)
	}
}

// A tile is kept for its whole version however old it gets, so neighbours
// fetched days apart still come from the same version's cache.
func TestTileKeptForItsVersion(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte("png"))
	}))
	defer srv.Close()
	c := New("k", "ua", "")
	c.TileURL = srv.URL
	c.TileDir = t.TempDir()
	v := c.MapVersion(time.Now())
	if _, err := c.Tile(context.Background(), 5, 24, 14, v); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(c.tilePath(v, 5, 24, 14), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Tile(context.Background(), 5, 24, 14, v); err != nil || calls.Load() != 1 {
		t.Fatalf("calls = %d, err %v; the version's tile should be reused", calls.Load(), err)
	}
	// The next version starts afresh.
	if _, err := c.Tile(context.Background(), 5, 24, 14, v+1); err != nil || calls.Load() != 2 {
		t.Fatalf("calls = %d, err %v; a new version should fetch again", calls.Load(), err)
	}
}

func TestTileVersionClamped(t *testing.T) {
	c := New("k", "ua", "")
	now := time.Now()
	cur := c.MapVersion(now)
	for v, want := range map[int64]int64{cur - 1: cur - 1, cur: cur, cur + 1: cur + 1, cur - 2: cur, cur + 9: cur, 0: cur, -5: cur} {
		if got := c.clampVersion(v, now); got != want {
			t.Errorf("clamp(%d) = %d, want %d", v, got, want)
		}
	}
	c.TileEpoch = 0
	if got := c.MapVersion(now); got != 0 {
		t.Errorf("no epoch: version %d", got)
	}
}

func TestTileFallsBackToPreviousVersionOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := New("k", "ua", "")
	c.TileURL = srv.URL
	c.TileDir = t.TempDir()
	v := c.MapVersion(time.Now())

	// Only a tile two versions old: no match, so an error rather than a
	// tile that would not meet its neighbours.
	if err := writeAtomic(c.tilePath(v-2, 5, 24, 14), []byte("ancient")); err != nil {
		t.Fatal(err)
	}
	if b, err := c.Tile(context.Background(), 5, 24, 14, v); err == nil {
		t.Fatalf("got %q, want an error", b)
	}
	if err := writeAtomic(c.tilePath(v-1, 5, 24, 14), []byte("prev")); err != nil {
		t.Fatal(err)
	}
	if b, err := c.Tile(context.Background(), 5, 24, 14, v); err != nil || string(b) != "prev" {
		t.Fatalf("%q %v, want the previous version's tile", b, err)
	}
	if _, err := os.Stat(c.tilePath(v, 5, 24, 14)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fallback stored under the current version: %v", err)
	}
}

func TestPruneTilesDropsOldVersions(t *testing.T) {
	c := New("k", "ua", "")
	c.TileDir = t.TempDir()
	cur := c.MapVersion(time.Now())
	keep := []string{c.tilePath(cur, 1, 0, 0), c.tilePath(cur-1, 1, 0, 0)}
	gone := []string{
		c.tilePath(cur-2, 1, 0, 0),
		filepath.Join(c.TileDir, c.TileStyle, "1", "0", "0.png"), // before versions
		filepath.Join(c.TileDir, "other-style", "v1", "1", "0", "0.png"),
	}
	for _, p := range append(keep, gone...) {
		if err := writeAtomic(p, []byte("png")); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.PruneTiles(); err != nil {
		t.Fatal(err)
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("kept tile removed: %s: %v", p, err)
		}
	}
	for _, p := range gone {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("old tile still there: %s: %v", p, err)
		}
	}
	c.TileDir = filepath.Join(c.TileDir, "missing")
	if err := c.PruneTiles(); err != nil {
		t.Fatalf("missing dir: %v", err)
	}
}

func TestTileRange(t *testing.T) {
	c := New("k", "ua", "")
	c.TileURL = "http://127.0.0.1:1" // any request would fail differently
	for _, zxy := range [][3]int{{-1, 0, 0}, {MaxTileZoom + 1, 0, 0}, {2, 4, 0}, {2, 0, 4}, {2, -1, 0}} {
		if _, err := c.Tile(context.Background(), zxy[0], zxy[1], zxy[2], 0); !errors.Is(err, ErrBadTile) {
			t.Errorf("%v: %v", zxy, err)
		}
	}
}

func TestPruneTilesSizeCap(t *testing.T) {
	c := New("k", "ua", "")
	c.TileDir = t.TempDir()
	c.TileMaxBytes = 25
	now := time.Now()
	v := c.MapVersion(now)
	var paths []string
	for i := range 4 { // 10 bytes each, oldest first
		path := c.tilePath(v, 1, 0, i)
		if err := writeAtomic(path, []byte("0123456789")); err != nil {
			t.Fatal(err)
		}
		mod := now.Add(time.Duration(i-4) * time.Minute)
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	if err := c.PruneTiles(); err != nil {
		t.Fatal(err)
	}
	for i, path := range paths {
		_, err := os.Stat(path)
		if gone := errors.Is(err, os.ErrNotExist); gone != (i < 2) {
			t.Errorf("tile %d: gone = %v, want the two oldest removed", i, gone)
		}
	}
}
