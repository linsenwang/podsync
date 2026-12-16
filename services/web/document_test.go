package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDocumentETag(t *testing.T) {
	root := t.TempDir()
	s := New(Config{}, http.Dir(root), nil, Options{})
	get := func(name, etag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/"+name, nil)
		r.Header.Set("If-None-Match", etag)
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, r)
		return w
	}
	for _, name := range []string{"show.xml", "podsync.opml"} {
		path := filepath.Join(root, name)
		stamp := time.Unix(1700000000, 0)
		require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
		require.NoError(t, os.Chtimes(path, stamp, stamp))
		first := get(name, "")
		require.Equal(t, http.StatusOK, first.Code)
		tag := first.Header().Get("ETag")
		require.NotEmpty(t, tag)
		cached := get(name, tag)
		require.Equal(t, http.StatusNotModified, cached.Code)
		require.Empty(t, cached.Body.String())
		require.NoError(t, os.WriteFile(path, []byte("new"), 0600))
		require.NoError(t, os.Chtimes(path, stamp, stamp.Add(time.Millisecond)))
		next := get(name, tag)
		require.Equal(t, "new", next.Body.String())
		require.NotEqual(t, tag, next.Header().Get("ETag"))
	}
	require.Equal(t, http.StatusNotFound, get("missing.xml", "").Code)
	require.Equal(t, http.StatusNotFound, get(".private.xml", "").Code)
}
