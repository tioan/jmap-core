package jmapcore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteMetricsText(t *testing.T) {
	var b strings.Builder
	err := WriteMetrics(&b, "example_tool_", []Metric{
		{
			Name: "moved_total", Help: "Messages moved.\nSecond line \\ backslash.", Type: Counter,
			Samples: []Sample{
				{Labels: map[string]string{"account": "a@example.org", "folder": `Quote " and \`}, Value: 3},
				{Labels: map[string]string{"account": "b@example.org"}, Value: 0},
			},
		},
		{Name: "last_run_timestamp_seconds", Help: "End of the last run.", Type: Gauge, Samples: []Sample{{Value: 1.5}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `# HELP example_tool_moved_total Messages moved.\nSecond line \\ backslash.
# TYPE example_tool_moved_total counter
example_tool_moved_total{account="a@example.org",folder="Quote \" and \\"} 3
example_tool_moved_total{account="b@example.org"} 0
# HELP example_tool_last_run_timestamp_seconds End of the last run.
# TYPE example_tool_last_run_timestamp_seconds gauge
example_tool_last_run_timestamp_seconds 1.5
`
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestWriteMetricsRejectsBadNames(t *testing.T) {
	cases := map[string]struct {
		prefix string
		m      Metric
	}{
		"prefix with a dash": {"my-tool_", Metric{Name: "x", Type: Gauge}},
		"name with a space":  {"p_", Metric{Name: "a b", Type: Gauge}},
		"unknown type":       {"p_", Metric{Name: "x", Type: "histogram"}},
		"bad label name":     {"p_", Metric{Name: "x", Type: Gauge, Samples: []Sample{{Labels: map[string]string{"a-b": "v"}}}}},
	}
	for name, c := range cases {
		var b strings.Builder
		if err := WriteMetrics(&b, c.prefix, []Metric{c.m}); err == nil {
			t.Errorf("%s: no error, wrote %q", name, b.String())
		}
	}
}

func TestWriteMetricsFileIsAtomicAndReadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tool.prom")
	if err := os.WriteFile(path, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteMetricsFile(path, "p_", []Metric{{Name: "up", Help: "Up.", Type: Gauge, Samples: []Sample{{Value: 1}}}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "p_up 1\n") || strings.Contains(string(data), "old") {
		t.Errorf("file %q, err %v", data, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, want 0644 for the collector", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("%d files left in the directory, want only the result", len(entries))
	}

	// A bad metric leaves the old file alone and no temporary file behind.
	if err := WriteMetricsFile(path, "bad-prefix", []Metric{{Name: "x", Type: Gauge}}); err == nil {
		t.Fatal("want an error")
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "p_up 1") {
		t.Errorf("a failed write changed the file: %q", data)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("%d files left after a failed write", len(entries))
	}
}

func TestAccountLabel(t *testing.T) {
	if got := AccountLabel("a@example.org", false, "salt"); got != "a@example.org" {
		t.Errorf("unhashed: %q", got)
	}
	h1 := AccountLabel("a@example.org", true, "salt")
	if !strings.HasPrefix(h1, "acct-") || len(h1) != len("acct-")+16 || strings.Contains(h1, "example") {
		t.Errorf("hashed label %q", h1)
	}
	if h1 != AccountLabel("a@example.org", true, "salt") {
		t.Error("the label must be stable for one salt")
	}
	if h1 == AccountLabel("a@example.org", true, "other") || h1 == AccountLabel("b@example.org", true, "salt") {
		t.Error("another salt or account must give another label")
	}
}

func TestSortSamples(t *testing.T) {
	s := []Sample{
		{Labels: map[string]string{"account": "b"}},
		{Labels: map[string]string{"account": "a", "x": "2"}},
		{Labels: map[string]string{"account": "a", "x": "1"}},
	}
	SortSamples(s)
	got := s[0].Labels["x"] + s[1].Labels["x"] + s[2].Labels["account"]
	if got != "12b" {
		t.Errorf("order %q", got)
	}
}
