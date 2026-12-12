package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yangtfu/podsync/pkg/db"
	"github.com/yangtfu/podsync/pkg/feed"
	"github.com/yangtfu/podsync/pkg/model"
)

func TestPinnedPlaybackLocalOnly(t *testing.T) {
	root := t.TempDir()
	store, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	defer store.Close()
	c := &feed.Config{ID: "show", Provider: model.ProviderRSS, Format: model.FormatAudio}
	s := New(Config{}, http.Dir(root), store, Options{Feeds: map[string]*feed.Config{"show": c}})
	ep := &model.Episode{ID: "https://podcast.example/ep?a=b&c=d", VideoURL: "https://cdn.example/remote.mp3", Status: model.EpisodeAvailable}
	require.NoError(t, store.AddFeed(context.Background(), c.ID, &model.Feed{Provider: c.Provider, Episodes: []*model.Episode{ep}}))
	get := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/pinned.mp3?feed=show&guid="+url.QueryEscape(ep.ID), nil)
		r.Header.Set("Range", "bytes=2-4")
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, r)
		return w
	}
	require.Equal(t, http.StatusServiceUnavailable, get().Code)
	require.NoError(t, os.Mkdir(filepath.Join(root, c.ID), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, c.ID, feed.EpisodeName(c, ep)), []byte("0123456789"), 0600))
	require.NoError(t, store.UpdateEpisode(c.ID, ep.ID, func(e *model.Episode) error { e.Status = model.EpisodeDownloaded; return nil }))
	w := get()
	require.Equal(t, http.StatusPartialContent, w.Code)
	require.Equal(t, "234", w.Body.String())
	require.Empty(t, w.Header().Get("Location"))
}
