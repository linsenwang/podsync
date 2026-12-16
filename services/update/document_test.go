package update

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yangtfu/podsync/pkg/feed"
	"github.com/yangtfu/podsync/pkg/fs"
	"github.com/yangtfu/podsync/pkg/model"
)

func TestUnchangedDocument(t *testing.T) {
	local, err := fs.NewLocal(t.TempDir(), false)
	require.NoError(t, err)
	ctx := context.Background()
	p, err := feed.Build(ctx, &model.Feed{Title: "Show", Episodes: []*model.Episode{
		{ID: "one", Title: "Old", Status: model.EpisodeDownloaded, PubDate: time.Unix(1700000000, 0)},
	}}, &feed.Config{ID: "show"}, "https://local")
	require.NoError(t, err)
	p.LastBuildDate = "Tue, 15 Dec 2026 00:00:00 +0000"
	p.PubDate = p.LastBuildDate
	_, err = local.Create(ctx, "show.xml", strings.NewReader(p.String()))
	require.NoError(t, err)
	p.LastBuildDate = "Tue, 15 Dec 2026 01:00:00 +0000"
	require.True(t, unchangedDocument(local, "show.xml", p.String(), false))
	p.PubDate = p.LastBuildDate
	require.True(t, unchangedDocument(local, "show.xml", p.String(), true))
	require.False(t, unchangedDocument(local, "show.xml", p.String(), false))
	require.False(t, unchangedDocument(local, "show.xml", strings.ReplaceAll(p.String(), "Old", "New"), true))
	require.False(t, unchangedDocument(local, "show.xml", strings.ReplaceAll(p.String(), "2023", "2024"), true))
	p.PubDate = "Tue, 15 Dec 2026 02:00:00 +0000"
	_, err = local.Create(ctx, "show.xml", strings.NewReader(p.String()))
	require.NoError(t, err)
	p.PubDate = p.LastBuildDate
	require.False(t, unchangedDocument(local, "show.xml", p.String(), true))

	_, err = local.Create(ctx, "podsync.opml", strings.NewReader("same"))
	require.NoError(t, err)
	require.True(t, unchangedDocument(local, "podsync.opml", "same", false))
	require.False(t, unchangedDocument(local, "podsync.opml", "diff", false))
}
