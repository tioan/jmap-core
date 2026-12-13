package jmapcore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Metric types of the Prometheus text format that tools of this kind use.
const (
	Counter = "counter"
	Gauge   = "gauge"
)

// Sample is one value of a metric.
type Sample struct {
	Labels map[string]string
	Value  float64
}

// Metric is a named series with its help text and type.
type Metric struct {
	// Name without the prefix, for example "moved_total".
	Name    string
	Help    string
	Type    string
	Samples []Sample
}

var (
	namePart = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelKey = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// WriteMetrics writes metrics in the Prometheus text format. Each name is
// prefix+Name; the prefix is the caller's (for example "jmap_snooze_"), so
// that no lab or tool name is built in.
func WriteMetrics(w io.Writer, prefix string, metrics []Metric) error {
	var b strings.Builder
	for _, m := range metrics {
		name := prefix + m.Name
		if !namePart.MatchString(name) {
			return fmt.Errorf("metric name %q is not valid", name)
		}
		if m.Type != Counter && m.Type != Gauge {
			return fmt.Errorf("metric %s: type %q is not counter or gauge", name, m.Type)
		}
		fmt.Fprintf(&b, "# HELP %s %s\n", name, escapeHelp(m.Help))
		fmt.Fprintf(&b, "# TYPE %s %s\n", name, m.Type)
		for _, s := range m.Samples {
			b.WriteString(name)
			if len(s.Labels) > 0 {
				keys := make([]string, 0, len(s.Labels))
				for k := range s.Labels {
					if !labelKey.MatchString(k) {
						return fmt.Errorf("metric %s: label name %q is not valid", name, k)
					}
					keys = append(keys, k)
				}
				sort.Strings(keys)
				b.WriteByte('{')
				for i, k := range keys {
					if i > 0 {
						b.WriteByte(',')
					}
					fmt.Fprintf(&b, `%s="%s"`, k, escapeLabel(s.Labels[k]))
				}
				b.WriteByte('}')
			}
			fmt.Fprintf(&b, " %s\n", formatValue(s.Value))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// WriteMetricsFile writes the metrics to path atomically (a temporary file
// next to it, then a rename), readable by the collector (mode 0644).
func WriteMetricsFile(path, prefix string, metrics []Metric) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := WriteMetrics(tmp, prefix, metrics); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// AccountLabel is the value of an "account" label. Unhashed it is the
// address itself. Hashed it is "acct-" and the first 16 hex digits of the
// SHA-256 of salt, a zero byte and the address: stable for one salt, so
// series keep their identity, and not readable as an address. It hides the
// address from a casual reader of the metrics, no more: whoever knows the
// salt can test a guessed address.
func AccountLabel(account string, hashed bool, salt string) string {
	if !hashed {
		return account
	}
	sum := sha256.Sum256([]byte(salt + "\x00" + account))
	return "acct-" + hex.EncodeToString(sum[:])[:16]
}

func escapeHelp(s string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(s)
}

func escapeLabel(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func formatValue(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%g", v)
}

// SortSamples orders samples by their labels, so that a file does not change
// when only the iteration order of a map did.
func SortSamples(samples []Sample) {
	key := func(s Sample) string {
		keys := make([]string, 0, len(s.Labels))
		for k := range s.Labels {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(k + "=" + s.Labels[k] + "\x00")
		}
		return b.String()
	}
	slices.SortFunc(samples, func(a, b Sample) int { return strings.Compare(key(a), key(b)) })
}
