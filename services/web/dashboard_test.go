package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yangtfu/podsync/pkg/feed"
)

func TestManagementCommands(t *testing.T) {
	var calls []string
	s := Server{options: Options{Feeds: map[string]*feed.Config{"one": {}, "off": {}}, Controls: &Controls{
		Enabled: func(id string) bool { return id == "one" },
		Queue: func(id string, retry bool) bool {
			if retry {
				id += " retry"
			}
			calls = append(calls, id)
			return true
		},
	}}}
	for _, tc := range []struct {
		action, feed string
		header       bool
		code         int
	}{
		{"refresh", "*", false, 403}, {"refresh", "*", true, 202}, {"retry", "one", true, 202}, {"retry", "*", true, 400}, {"refresh", "", true, 400},
	} {
		req := httptest.NewRequest("POST", "/api/dashboard", strings.NewReader(`{"Action":"`+tc.action+`","Feed":"`+tc.feed+`"}`))
		if tc.header {
			req.Header.Set("X-Podcast-Action", "manage")
		}
		w := httptest.NewRecorder()
		s.dashboard(w, req)
		if w.Code != tc.code {
			t.Fatal(tc, w.Code)
		}
	}
	if strings.Join(calls, ",") != "one,one retry" {
		t.Fatal(calls)
	}
}
