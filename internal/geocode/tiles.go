package geocode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultTileURL is Geoapify's raster map tile host.
const DefaultTileURL = "https://maps.geoapify.com/v1/tile"

// MaxTileZoom is the deepest zoom served; street level is plenty to pick a point.
const MaxTileZoom = 18

// DefaultTileEpoch is how long one map version lasts (Client.TileEpoch).
const DefaultTileEpoch = 7 * 24 * time.Hour

// ErrBadTile means the tile coordinates are out of range.
var ErrBadTile = errors.New("geocode: tile out of range")

// maxTileBytes caps one upstream tile.
const maxTileBytes = 2 << 20

// Tile returns the 256 px PNG map tile of map version v (MapVersion), from
// the disk cache in TileDir when this version has it. Tiles go through the
// server so the browser never sees the key.
//
// Every tile of a version is kept until the version ends, and the next one
// starts with an empty cache: neighbouring tiles fetched weeks apart can
// come from different renders of the map, whose labels no longer meet at
// the tile edges. A v other than the current version or its neighbours
// (clock skew, a tab left open across the change) is taken as the current
// one, so callers cannot fill the cache with versions of their own.
func (c *Client) Tile(ctx context.Context, z, x, y int, v int64) ([]byte, error) {
	if z < 0 || z > MaxTileZoom || x < 0 || y < 0 || x >= 1<<z || y >= 1<<z {
		return nil, ErrBadTile
	}
	v = c.clampVersion(v, time.Now())
	path := c.tilePath(v, z, x, y)
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			c.stats.tileCacheHits.Add(1)
			return b, nil
		}
	}
	b, err := c.fetchTile(ctx, z, x, y)
	if ctx.Err() != nil {
		return nil, ctx.Err() // the map panned away
	}
	if err != nil {
		c.stats.tileErrors.Add(1)
		// The previous version's tile, at the turn of a version, sits
		// among tiles of that version; anything older would not match.
		if prev := c.tilePath(v-1, z, x, y); prev != "" {
			if old, rerr := os.ReadFile(prev); rerr == nil {
				return old, nil
			}
		}
		return nil, err
	}
	c.stats.tileFetched.Add(1)
	if path != "" {
		if err := writeAtomic(path, b); err != nil {
			c.logf("tile cache write failed", "err", err)
		}
	}
	return b, nil
}

// MapVersion is the map version at now: TileEpoch-long periods since the
// Unix epoch, so every server and browser agrees on it. 0 without
// TileEpoch (one version forever).
func (c *Client) MapVersion(now time.Time) int64 {
	if c.TileEpoch <= 0 {
		return 0
	}
	return now.Unix() / int64(c.TileEpoch/time.Second)
}

// TileMaxAge is how long a tile of one version may be cached downstream.
func (c *Client) TileMaxAge() time.Duration {
	if c.TileEpoch <= 0 {
		return 30 * 24 * time.Hour
	}
	return c.TileEpoch
}

func (c *Client) clampVersion(v int64, now time.Time) int64 {
	cur := c.MapVersion(now)
	if v < cur-1 || v > cur+1 {
		return cur
	}
	return v
}

// tilePath is where tile z/x/y of version v is cached, "" without a cache.
func (c *Client) tilePath(v int64, z, x, y int) string {
	if c.TileDir == "" {
		return ""
	}
	return filepath.Join(c.versionDir(v), strconv.Itoa(z), strconv.Itoa(x), strconv.Itoa(y)+".png")
}

func (c *Client) versionDir(v int64) string {
	return filepath.Join(c.TileDir, c.TileStyle, "v"+strconv.FormatInt(v, 10))
}

// PruneTiles deletes the cached map tiles of versions before the previous
// one (and of other styles, and from before versions existed), temp files
// a crashed write left behind, then the oldest tiles until the cache fits
// in TileMaxBytes.
func (c *Client) PruneTiles() error {
	if c.TileDir == "" {
		return nil
	}
	now := time.Now()
	cur := c.MapVersion(now)
	entries, err := os.ReadDir(c.TileDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var keep []string
	for _, e := range entries {
		styleDir := filepath.Join(c.TileDir, e.Name())
		if e.Name() != c.TileStyle || !e.IsDir() {
			if err := os.RemoveAll(styleDir); err != nil {
				return err
			}
			continue
		}
		versions, err := os.ReadDir(styleDir)
		if err != nil {
			return err
		}
		for _, d := range versions {
			dir := filepath.Join(styleDir, d.Name())
			v, perr := strconv.ParseInt(strings.TrimPrefix(d.Name(), "v"), 10, 64)
			if d.IsDir() && strings.HasPrefix(d.Name(), "v") && perr == nil && v >= cur-1 && v <= cur+1 {
				keep = append(keep, dir)
				continue
			}
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
	}

	type tile struct {
		path string
		size int64
		mod  time.Time
	}
	var kept []tile
	var total int64
	for _, dir := range keep {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".tile-") {
				if now.Sub(info.ModTime()) > time.Hour {
					os.Remove(path)
				}
				return nil
			}
			kept = append(kept, tile{path, info.Size(), info.ModTime()})
			total += info.Size()
			return nil
		})
		if err != nil {
			return err
		}
	}
	if c.TileMaxBytes <= 0 || total <= c.TileMaxBytes {
		return nil
	}
	slices.SortFunc(kept, func(a, b tile) int { return a.mod.Compare(b.mod) })
	for _, t := range kept {
		if total <= c.TileMaxBytes {
			break
		}
		if err := os.Remove(t.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		total -= t.size
	}
	return nil
}

func (c *Client) fetchTile(ctx context.Context, z, x, y int) ([]byte, error) {
	if c.Key == "" {
		return nil, ErrNoKey
	}
	if c.pause.active(time.Now()) {
		return nil, errRateLimited
	}
	// Tiles share the key's request quota with geocoding.
	if err := c.rate.wait(ctx); err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/%s/%d/%d/%d.png?apiKey=%s", c.TileURL, c.TileStyle, z, x, y, url.QueryEscape(c.Key))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("geoapify tile: %w", stripURL(err))
	}
	req.Header.Set("User-Agent", c.UserAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("geoapify tile: %w", stripURL(err))
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		c.pause.extend(time.Now(), 2*time.Second)
		return nil, errRateLimited
	default:
		return nil, fmt.Errorf("geoapify tile: http %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxTileBytes))
	if err != nil {
		return nil, fmt.Errorf("geoapify tile: %w", err)
	}
	return b, nil
}

// writeAtomic writes via a temp file so a reader never sees half a tile.
func writeAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tile-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		os.Remove(f.Name())
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		os.Remove(f.Name())
		return err
	}
	return nil
}
