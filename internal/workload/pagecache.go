package workload

import (
	"context"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// cacheRefresh is how often the node agent checks that the cached images
// are still in the page cache.
const cacheRefresh = 5 * time.Minute

// imageCache keeps the files of chosen images in the page cache, so that
// restores read them from memory instead of the disk.
type imageCache struct {
	wanted  []v1alpha1.ImageReference
	wake    chan struct{}
	started bool
	// resident holds the last measurement per image directory, so that
	// reporting the images does not map every file on every sync.
	resident map[string]residency
}

type residency struct {
	at     time.Time
	cached int64
}

// residencyMaxAge is how old a measurement of the page cache may be.
const residencyMaxAge = 30 * time.Second

// cachedBytes is the part of an image directory in the page cache, measured
// at most every residencyMaxAge.
func (m *Manager) cachedBytes(dir string) int64 {
	m.mu.Lock()
	r, ok := m.cache.resident[dir]
	m.mu.Unlock()
	if ok && m.now().Sub(r.at) < residencyMaxAge {
		return r.cached
	}
	_, cached := dirResidency(dir)
	m.mu.Lock()
	if m.cache.resident == nil {
		m.cache.resident = map[string]residency{}
	}
	m.cache.resident[dir] = residency{at: m.now(), cached: cached}
	m.mu.Unlock()
	return cached
}

// SetCachedImages sets the images whose files are kept in the page cache,
// from the spec of the GPUNode. The agent calls it after every sync.
func (m *Manager) SetCachedImages(refs []v1alpha1.ImageReference) {
	m.init()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ImageDir == "" {
		return
	}
	if !m.cache.started {
		m.cache.started = true
		m.cache.wake = make(chan struct{}, 1)
		go m.keepCached(context.Background())
	}
	if slices.Equal(refs, m.cache.wanted) {
		return
	}
	m.cache.wanted = slices.Clone(refs)
	select {
	case m.cache.wake <- struct{}{}:
	default:
	}
}

// keepCached reads the wanted images into the page cache, one after the
// other, whenever less than 95 % of one is resident.
func (m *Manager) keepCached(ctx context.Context) {
	t := time.NewTicker(cacheRefresh)
	defer t.Stop()
	for {
		m.mu.Lock()
		wanted := slices.Clone(m.cache.wanted)
		m.mu.Unlock()
		for _, ref := range wanted {
			dirs, _ := filepath.Glob(filepath.Join(m.ImageDir, ref.Namespace, ref.Pod, "*"))
			for _, dir := range dirs {
				size, cached := dirResidency(dir)
				if size == 0 || float64(cached) >= 0.95*float64(size) {
					continue
				}
				start := time.Now()
				if err := warmDir(ctx, dir); err != nil {
					m.Log.Warn("reading an image into the page cache failed", "image", ref.Namespace+"/"+ref.Pod, "error", err)
					continue
				}
				m.Log.Info("image read into the page cache", "image", ref.Namespace+"/"+ref.Pod, "bytes", size, "seconds", time.Since(start).Round(time.Second).Seconds())
				m.changed()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-m.cache.wake:
		case <-t.C:
		}
	}
}

// dirResidency returns the size of the files of a directory and how much of
// them is in the page cache.
func dirResidency(dir string) (size, cached int64) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		size += fi.Size()
		if r, err := residentBytes(p, fi.Size()); err == nil {
			cached += r
		}
		return nil
	})
	return size, cached
}

// warmDir reads every file of a directory once.
func warmDir(ctx context.Context, dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return warmFile(p)
	})
}
