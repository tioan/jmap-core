package main

import (
	"bytes"
	"net/http"
	"sort"

	jmapcore "github.com/tioan/jmap-core"
)

// metrics are the Prometheus text of the service, served on the metrics
// listener only.
func (s *server) metrics() []jmapcore.Metric {
	label := func(user string) map[string]string {
		return map[string]string{"account": jmapcore.AccountLabel(user, s.cfg.HashAccountLabels, s.cfg.LabelSalt)}
	}
	ready := 0.0
	s.cache.mu.RLock()
	if s.cache.ready {
		ready = 1
	}
	lastPass := s.cache.lastPass
	var lastRun, lastSuccess, errs, feeds, entries, unmatched, actions []jmapcore.Sample
	for _, a := range s.accounts {
		st := s.cache.accounts[a.User]
		l := label(a.User)
		nf := float64(len(s.store.list(a.User)))
		feeds = append(feeds, jmapcore.Sample{Labels: l, Value: nf})
		if st == nil {
			continue
		}
		if !st.LastRun.IsZero() {
			lastRun = append(lastRun, jmapcore.Sample{Labels: l, Value: float64(st.LastRun.Unix())})
		}
		if !st.LastSuccess.IsZero() {
			lastSuccess = append(lastSuccess, jmapcore.Sample{Labels: l, Value: float64(st.LastSuccess.Unix())})
		}
		errs = append(errs, jmapcore.Sample{Labels: l, Value: float64(st.Errors)})
		actions = append(actions, jmapcore.Sample{Labels: l, Value: float64(st.Actions)})
		n, u := 0, 0
		for _, f := range st.Feeds {
			n += len(f.Entries)
		}
		for _, x := range st.Unmatched {
			u += x.Count
		}
		entries = append(entries, jmapcore.Sample{Labels: l, Value: float64(n)})
		unmatched = append(unmatched, jmapcore.Sample{Labels: l, Value: float64(u)})
	}
	s.cache.mu.RUnlock()
	var pass []jmapcore.Sample
	if !lastPass.IsZero() {
		pass = []jmapcore.Sample{{Value: float64(lastPass.Unix())}}
	}
	s.stats.mu.Lock()
	logins := counterSamples("result", s.stats.logins)
	feedReqs := counterSamples("result", s.stats.feeds)
	limited := counterSamples("class", s.stats.rateLimited)
	s.stats.mu.Unlock()
	return []jmapcore.Metric{
		{Name: "ready", Help: "1 once the first read of all accounts is done.", Type: jmapcore.Gauge, Samples: []jmapcore.Sample{{Value: ready}}},
		{Name: "last_pass_timestamp_seconds", Help: "End of the last read of all accounts.", Type: jmapcore.Gauge, Samples: pass},
		{Name: "last_run_timestamp_seconds", Help: "Last read of an account.", Type: jmapcore.Gauge, Samples: lastRun},
		{Name: "last_success_timestamp_seconds", Help: "Last read of an account that worked.", Type: jmapcore.Gauge, Samples: lastSuccess},
		{Name: "errors_total", Help: "Reads of an account that failed.", Type: jmapcore.Counter, Samples: errs},
		{Name: "newsletters", Help: "Newsletters of an account.", Type: jmapcore.Gauge, Samples: feeds},
		{Name: "feed_entries", Help: "Entries in the feeds of an account.", Type: jmapcore.Gauge, Samples: entries},
		{Name: "unmatched_messages", Help: "Mails in the newsletter folder that no newsletter takes.", Type: jmapcore.Gauge, Samples: unmatched},
		{Name: "actions_total", Help: "Mails marked read or moved.", Type: jmapcore.Counter, Samples: actions},
		{Name: "logins_total", Help: "Finished logins by result.", Type: jmapcore.Counter, Samples: logins},
		{Name: "feed_requests_total", Help: "Feed requests by result.", Type: jmapcore.Counter, Samples: feedReqs},
		{Name: "rate_limited_total", Help: "Requests refused by the rate limit, by class.", Type: jmapcore.Counter, Samples: limited},
		{Name: "sessions", Help: "Open web sessions.", Type: jmapcore.Gauge, Samples: []jmapcore.Sample{{Value: float64(s.sessions.count())}}},
	}
}

func counterSamples(key string, m map[string]int) []jmapcore.Sample {
	var out []jmapcore.Sample
	for k, v := range m {
		out = append(out, jmapcore.Sample{Labels: map[string]string{key: k}, Value: float64(v)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Labels[key] < out[j].Labels[key] })
	return out
}

// metricsHandler is the metrics listener's handler.
func (s *server) metricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		var buf bytes.Buffer
		if err := jmapcore.WriteMetrics(&buf, s.cfg.MetricsPrefix, s.metrics()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write(buf.Bytes())
	})
	return mux
}
