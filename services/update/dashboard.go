package update

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yangtfu/podsync/pkg/feed"
	"github.com/yangtfu/podsync/pkg/model"
)

type Task struct {
	Feed         string
	Title        string
	Stage        string
	Since        time.Time
	Bytes, Total int64
}

type taskID struct{ feed, episode string }

type monitor struct {
	mu          sync.Mutex
	tasks       map[taskID]Task
	recent      []Task
	paused      atomic.Bool
	inventoryMu sync.Mutex
	inventory   []Channel
	checked     time.Time
}

func (m *monitor) stage(id string, ep *model.Episode, stage string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tasks == nil {
		m.tasks = make(map[taskID]Task)
	}
	k := taskID{id, ep.ID}
	t := Task{Feed: id, Title: ep.Title, Stage: stage, Since: time.Now()}
	switch stage {
	case "done", "failed", "checked", "unavailable":
		delete(m.tasks, k)
		m.recent = append([]Task{t}, m.recent...)
		if len(m.recent) > 40 {
			m.recent = m.recent[:40]
		}
	case "":
		delete(m.tasks, k)
	default:
		m.tasks[k] = t
	}
}

func (m *monitor) progress(id string, ep *model.Episode, n, total int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := taskID{id, ep.ID}
	if t, ok := m.tasks[k]; ok && t.Stage == "download" {
		t.Bytes = n
		t.Total = total
		m.tasks[k] = t
	}
}

type Channel struct {
	ID, Title, Provider           string
	Total, Ready, Pending, Failed int
	Size                          int64
	Updated                       time.Time
	Errors                        []string
}

func (u *Manager) inventory(ctx context.Context) ([]Channel, error) {
	m := &u.monitor
	m.inventoryMu.Lock()
	defer m.inventoryMu.Unlock()
	if time.Since(m.checked) < 12*time.Second {
		return m.inventory, nil
	}
	channels := make([]Channel, 0, len(u.feeds))
	for id, cfg := range u.feeds {
		p, _ := feedProvider(cfg)
		c := Channel{ID: id, Title: cfg.Custom.Title, Provider: string(p)}
		f, err := u.db.GetFeed(ctx, id)
		if err != nil && err != model.ErrNotFound {
			return nil, err
		}
		if f != nil {
			if c.Title == "" {
				c.Title = f.Title
			}
			c.Updated = f.UpdatedAt
			for _, ep := range f.Episodes {
				switch ep.Status {
				case model.EpisodeDownloaded:
					c.Ready++
					c.Size += ep.Size
				case model.EpisodeNew, model.EpisodeAvailable, model.EpisodeError:
					if !u.pins.snapshot().matches(cfg, ep) {
						continue
					}
					if ep.Status == model.EpisodeError {
						c.Failed++
						if len(c.Errors) < 10 {
							c.Errors = append(c.Errors, ep.Title)
						}
					} else {
						c.Pending++
					}
				}
			}
		}
		c.Total = c.Ready + c.Pending + c.Failed
		if c.Title == "" {
			c.Title = id
		}
		channels = append(channels, c)
	}
	sort.Slice(channels, func(i, j int) bool { return channels[i].ID < channels[j].ID })
	m.checked = time.Now()
	m.inventory = channels
	return channels, nil
}

type Dashboard struct {
	Channels      []Channel
	Tasks, Recent []Task
	Paused        bool
}

func (u *Manager) Dashboard(ctx context.Context) (Dashboard, error) {
	channels, err := u.inventory(ctx)
	if err != nil {
		return Dashboard{}, err
	}
	m := &u.monitor
	m.mu.Lock()
	defer m.mu.Unlock()
	d := Dashboard{Channels: channels, Recent: m.recent, Paused: m.paused.Load()}
	for _, t := range m.tasks {
		d.Tasks = append(d.Tasks, t)
	}
	sort.Slice(d.Tasks, func(i, j int) bool { return d.Tasks[i].Since.Before(d.Tasks[j].Since) })
	return d, nil
}

func (u *Manager) PauseBackfill(pause bool) { u.monitor.paused.Store(pause) }

type retryMode struct{}

func (u *Manager) Retry(ctx context.Context, cfg *feed.Config) error {
	return u.Update(context.WithValue(ctx, retryMode{}, true), cfg)
}
