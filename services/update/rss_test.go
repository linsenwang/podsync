package update

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yangtfu/podsync/pkg/db"
	"github.com/yangtfu/podsync/pkg/feed"
	"github.com/yangtfu/podsync/pkg/model"
)

func TestRSSBackfill(t *testing.T) {
	ctx := context.Background()
	store, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	defer store.Close()
	cfg := &feed.Config{ID: "pod", Provider: model.ProviderRSS, Format: model.FormatAudio, PageSize: 1}
	ep := &model.Episode{ID: "https://example.org/episode/123", Title: "New", VideoURL: "https://cdn.example.org/new.m4a", Status: model.EpisodeAvailable, PubDate: time.Now(), Size: 500}
	f := &model.Feed{Provider: cfg.Provider, Format: cfg.Format, Title: "Pod", Episodes: []*model.Episode{
		{ID: "a", Title: "Old", VideoURL: "https://cdn.example.org/old.mp3", Status: model.EpisodeAvailable}, ep,
	}}
	require.NoError(t, store.AddFeed(ctx, cfg.ID, f))
	u := Manager{db: store}
	list, err := u.fetchEpisodes(ctx, cfg)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, ep.ID, list[0].ID)
	require.NoError(t, store.UpdateEpisode(cfg.ID, ep.ID, func(e *model.Episode) error { e.Status = model.EpisodeDownloaded; e.Size = 321; return nil }))
	list, err = u.fetchEpisodes(ctx, cfg)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "a", list[0].ID)
	saved, err := store.GetFeed(ctx, cfg.ID)
	require.NoError(t, err)
	p, err := feed.Build(ctx, saved, cfg, "https://local")
	require.NoError(t, err)
	name := feed.EpisodeName(cfg, ep)
	require.Regexp(t, "^[a-f0-9]{64}[.]mp3$", name)
	require.Contains(t, p.String(), ep.ID)
	require.Contains(t, p.String(), "https://local/pod/"+name)
	require.Contains(t, p.String(), `length="321"`)
	require.Contains(t, p.String(), "https://cdn.example.org/old.mp3")
}

func TestRSSUpdatedEnclosurePreservesDownload(t *testing.T) {
	ctx := context.Background()
	store, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	defer store.Close()
	ep := &model.Episode{ID: "one", Status: model.EpisodeDownloaded, Size: 321, VideoURL: "https://cdn/old"}
	f := &model.Feed{Provider: model.ProviderRSS, Episodes: []*model.Episode{ep}}
	require.NoError(t, store.AddFeed(ctx, "show", f))
	ep.VideoURL = "https://cdn/new"
	ep.Status = model.EpisodeAvailable
	ep.Size = 500
	require.NoError(t, store.AddFeed(ctx, "show", f))
	got, err := store.GetEpisode(ctx, "show", "one")
	require.NoError(t, err)
	require.Equal(t, ep.VideoURL, got.VideoURL)
	require.Equal(t, model.EpisodeDownloaded, got.Status)
	require.EqualValues(t, 321, got.Size)
}
