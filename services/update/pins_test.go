package update

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yangtfu/podsync/pkg/db"
	"github.com/yangtfu/podsync/pkg/feed"
	"github.com/yangtfu/podsync/pkg/model"
)

func TestPinsFollowPlayerVersions(t *testing.T) {
	dir := t.TempDir()
	for name, doc := range map[string]string{
		"dev-a.json":   `{"pins":{"show/https://example.org/ep":{"on":1,"v":3,"dv":"z"},"show/old":{"on":1,"v":4}}}`,
		"dev-b.json":   `{"pins":{"show/https://example.org/ep":{"on":0,"v":3,"dv":"a"},"show/old":{"on":0,"v":5}}}`,
		"dev-bad.json": `{invalid`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(doc), 0600))
	}
	cache := pinCache{}
	pins, err := cache.load(dir)
	require.NoError(t, err)
	require.Equal(t, pinSet{{"show", "https://example.org/ep"}: true}, pins)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dev-a.json"), []byte(`{"pins":{}}`), 0600))
	pins, err = cache.load(dir)
	require.NoError(t, err)
	require.Empty(t, pins)
}

func TestPinnedRSSOverridesOnlyAge(t *testing.T) {
	ctx := context.Background()
	store, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	defer store.Close()
	cfg := &feed.Config{ID: "show", Provider: model.ProviderRSS, PageSize: 1, Filters: feed.Filters{MaxAge: 30}}
	old := time.Now().AddDate(-1, 0, 0)
	f := &model.Feed{Provider: model.ProviderRSS, Episodes: []*model.Episode{
		{ID: "old", PubDate: old, Status: model.EpisodeAvailable},
		{ID: "new", PubDate: time.Now(), Status: model.EpisodeAvailable},
		{ID: "pin", PubDate: old, Status: model.EpisodeAvailable},
	}}
	require.NoError(t, store.AddFeed(ctx, cfg.ID, f))
	u := Manager{db: store}
	u.pins.current.Store(&pinSet{{"show", "pin"}: true})
	list, err := u.fetchEpisodes(ctx, cfg)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "pin", list[0].ID)
	cfg.PageSize = 10
	cfg.Filters.MinDuration = 30
	list, err = u.fetchEpisodes(ctx, cfg)
	require.NoError(t, err)
	require.Empty(t, list)
	cfg.Filters.MinDuration = 0
	u.pins.current.Store(&pinSet{})
	list, err = u.fetchEpisodes(ctx, cfg)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "new", list[0].ID)
}
