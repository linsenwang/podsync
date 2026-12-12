package web

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/yangtfu/podsync/services/update"
)

type Controls struct {
	Manager *update.Manager
	DataDir string
	Enabled func(string) bool
	Busy    func(string) bool
	Next    func(string) time.Time
	Queue   func(string, bool) bool
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	c := s.options.Controls
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		data, err := c.Manager.Dashboard(r.Context())
		if err != nil {
			writeAPIError(w, 500, err)
			return
		}
		type state struct {
			Enabled, Busy bool
			Next          time.Time
		}
		states := map[string]state{}
		for id := range s.options.Feeds {
			states[id] = state{c.Enabled(id), c.Busy(id), c.Next(id)}
		}
		total, free := diskSpace(c.DataDir)
		writeJSON(w, 200, struct {
			update.Dashboard
			State          map[string]state
			Capacity, Free uint64
			Now            time.Time
		}{data, states, total, free, time.Now()})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(405)
		return
	}
	if r.Header.Get("X-Podcast-Action") != "manage" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		w.WriteHeader(403)
		return
	}
	var a struct{ Action, Feed string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&a) != nil {
		w.WriteHeader(400)
		return
	}
	count := 0
	switch a.Action {
	case "pause", "resume":
		c.Manager.PauseBackfill(a.Action == "pause")
	case "refresh", "retry":
		if a.Feed == "" || (a.Action == "retry" && a.Feed == "*") {
			w.WriteHeader(400)
			return
		}
		for id := range s.options.Feeds {
			if (a.Feed == "*" || id == a.Feed) && c.Enabled(id) && c.Queue(id, a.Action == "retry") {
				count++
			}
		}
	default:
		w.WriteHeader(400)
		return
	}
	writeJSON(w, 202, map[string]int{"accepted": count})
}
