//go:build chart

package chart

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	docMetric = regexp.MustCompile(`\b(ghmirror_[a-z0-9_]+|up|process_start_time_seconds|kubelet_volume_stats_[a-z_]+)\b`)
	// docAlert is a row of the documentation's alert table: name,
	// severity, expression (with its `for`), meaning.
	docAlert = regexp.MustCompile("^\\| `(Ghmirror[A-Za-z]+)` \\| ([a-z]+) \\| (.+) \\| [^|]+ \\|$")
	docFor   = regexp.MustCompile("` for ([0-9a-z]+)")
	selector = regexp.MustCompile(`\{[^}]*\}`)
)

// metricsOf returns the series an expression reads, sorted.
func metricsOf(expr string) string {
	set := map[string]bool{}
	for _, m := range docMetric.FindAllString(selector.ReplaceAllString(expr, " "), -1) {
		set[m] = true
	}
	names := make([]string, 0, len(set))
	for m := range set {
		names = append(names, m)
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

// docs/observability.md and the PrometheusRule describe the same alerts:
// the same names, each with the same severity, `for` and series.
func TestAlertRulesMatchTheDocumentation(t *testing.T) {
	doc, err := os.ReadFile("../../docs/observability.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(doc), "## What to alert on")
	section, _, end := strings.Cut(section, "## Traces")
	if !found || !end {
		t.Fatal("docs/observability.md: no alert section between `What to alert on` and `Traces`")
	}
	rules := alertRules(t, everything...)
	documented := map[string]bool{}
	for _, line := range strings.Split(section, "\n") {
		m := docAlert.FindStringSubmatch(line)
		if m == nil {
			if strings.HasPrefix(line, "| `") {
				t.Errorf("docs/observability.md: not an alert row (name, severity, expression, meaning): %.60s", line)
			}
			continue
		}
		name, severity, expr := m[1], m[2], m[3]
		documented[name] = true
		rule, ok := rules[name]
		if !ok {
			t.Errorf("docs/observability.md documents %s, which the PrometheusRule does not have", name)
			continue
		}
		if rule.severity != severity {
			t.Errorf("%s: documented as %s, the rule is %s", name, severity, rule.severity)
		}
		if got, want := metricsOf(expr), metricsOf(rule.expr); got != want {
			t.Errorf("%s: documented on the series %q, the rule uses %q", name, got, want)
		}
		wait := ""
		if m := docFor.FindStringSubmatch(expr); m != nil {
			wait = m[1]
		}
		if wait != rule.wait {
			t.Errorf("%s: documented with for %q, the rule has for %q", name, wait, rule.wait)
		}
	}
	for name := range rules {
		if !documented[name] {
			t.Errorf("the PrometheusRule has %s, docs/observability.md does not", name)
		}
	}
	for _, phrase := range []string{`or absent(up{job="ghmirror"})`, `_timestamp_seconds{job="ghmirror"} > 0 and`} {
		if !strings.Contains(section, phrase) {
			t.Errorf("docs/observability.md lacks %q", phrase)
		}
	}
}
