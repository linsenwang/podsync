package update

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/yangtfu/podsync/pkg/feed"
	"github.com/yangtfu/podsync/pkg/model"
)

// Only read pins from the player's read-only sync mount. A GUID may itself
// contain slashes. No URL or filesystem path comes from a device record.
type pinRecord struct {
	On      *int   `json:"on"`
	Version int64  `json:"v"`
	Device  string `json:"dv"`
}
type pinSet map[taskID]bool
type pinState struct{ current atomic.Pointer[pinSet] }

func (p *pinState) snapshot() pinSet {
	if v := p.current.Load(); v != nil {
		return *v
	}
	return nil
}

type pinFile struct {
	stamp   time.Time
	size    int64
	records map[string]pinRecord
}
type pinCache map[string]pinFile

func (files pinCache) load(dir string) (pinSet, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	merged := map[string]pinRecord{}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, "dev-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if info.Size() > 8<<20 {
			continue
		}
		f := files[name]
		if !f.stamp.Equal(info.ModTime()) || f.size != info.Size() {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return nil, err
			}
			var doc struct {
				Pins map[string]pinRecord `json:"pins"`
			}
			if json.Unmarshal(data, &doc) != nil {
				continue
			}
			f = pinFile{info.ModTime(), info.Size(), doc.Pins}
			files[name] = f
		}
		for key, r := range f.records {
			if r.On == nil || (*r.On != 1 && *r.On != 0) {
				continue
			}
			old, ok := merged[key]
			if !ok || r.Version > old.Version || (r.Version == old.Version && r.Device > old.Device) {
				merged[key] = r
			}
		}
	}
	pins := pinSet{}
	for k, r := range merged {
		id, guid, ok := strings.Cut(k, "/")
		if ok && guid != "" && *r.On == 1 {
			pins[taskID{id, guid}] = true
		}
	}
	return pins, nil
}

func (u *Manager) WatchPins(ctx context.Context, dir string, queue func(string) bool) {
	files := pinCache{}
	pending := map[taskID]bool{}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		next, err := files.load(dir)
		if err != nil {
			log.WithError(err).Warn("reading podcast pins")
		} else {
			old := u.pins.snapshot()
			u.pins.current.Store(&next)
			for key := range next {
				cfg := u.feeds[key.feed]
				if !old[key] && cfg != nil && cfg.Provider == model.ProviderRSS {
					pending[key] = true
				}
			}
			accepted := map[string]bool{}
			for key := range pending {
				if !next[key] {
					delete(pending, key)
					continue
				}
				ep, err := u.db.GetEpisode(ctx, key.feed, key.episode)
				if err != nil || ep.Status == model.EpisodeDownloaded {
					delete(pending, key)
					continue
				}
				if accepted[key.feed] || queue(key.feed) {
					accepted[key.feed] = true
					delete(pending, key)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (pins pinSet) matches(cfg *feed.Config, ep *model.Episode) bool {
	filters := cfg.Filters
	if cfg.Provider == model.ProviderRSS && pins[taskID{cfg.ID, ep.ID}] {
		filters.MaxAge = 0
		filters.MinAge = 0
	}
	return matchFilters(ep, &filters)
}
