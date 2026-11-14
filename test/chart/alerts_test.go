//go:build chart

package chart

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

type alertRule struct {
	name, expr, severity, summary string
}

func alertRules(t *testing.T, args ...string) map[string]alertRule {
	t.Helper()
	rule := only(t, render(t, args...), "PrometheusRule")
	groups, _ := at(rule, "spec", "groups").([]any)
	out := map[string]alertRule{}
	for _, g := range groups {
		rules, _ := at(g, "rules").([]any)
		for _, r := range rules {
			a := alertRule{}
			a.name, _ = at(r, "alert").(string)
			a.expr, _ = at(r, "expr").(string)
			a.severity, _ = at(r, "labels", "severity").(string)
			a.summary, _ = at(r, "annotations", "summary").(string)
			out[a.name] = a
		}
	}
	return out
}

var everything = []string{"--values", chartDir + "/ci/everything-values.yaml"}

// A template placeholder that reaches the output is a bug in a template.
func TestNothingRendersATemplatePlaceholder(t *testing.T) {
	for _, values := range scenarios(t) {
		out, err := helmTemplate("--values", values)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"${", "{{", "<no value>", "%!"} {
			if i := strings.Index(out, bad); i >= 0 {
				t.Errorf("%s: the output contains %q near: %.120s", values, bad, out[max(0, i-60):])
			}
		}
	}
}

func TestAlertSummariesAreReadable(t *testing.T) {
	rules := alertRules(t, everything...)
	for name, want := range map[string]string{
		"GhmirrorDown":             "ghmirror: down",
		"GhmirrorNoCompletedCycle": "ghmirror: no completed cycle",
		"GhmirrorVolumeNearlyFull": "ghmirror: volume nearly full",
	} {
		if got := rules[name].summary; got != want {
			t.Errorf("%s summary = %q, want %q", name, got, want)
		}
	}
	for _, r := range rules {
		if !regexp.MustCompile(`^ghmirror: [a-z0-9 ]+$`).MatchString(r.summary) || r.severity == "" {
			t.Errorf("%s: summary %q, severity %q", r.name, r.summary, r.severity)
		}
	}
}

// A target that was never scraped has no `up` series at all.
func TestDownAlertCoversAnAbsentTarget(t *testing.T) {
	expr := alertRules(t, everything...)["GhmirrorDown"].expr
	if expr != `up{job="ghmirror"} == 0 or absent(up{job="ghmirror"})` {
		t.Errorf("GhmirrorDown: %s", expr)
	}
}

// The gauge is 0 until the first cycle completes, so the staleness alert
// must not fire on it; a quieter alert covers a process that never
// completes one. The threshold follows the poll interval.
func TestCycleAlertsFollowThePollInterval(t *testing.T) {
	for _, tt := range []struct {
		set  []string
		want string
	}{
		{nil, "> 900)"}, // the binary's default 2m: the 15 minute floor
		{[]string{"--set", "pollInterval=90s"}, "> 900)"},
		{[]string{"--set", "pollInterval=10m"}, "> 1800)"},
		{[]string{"--set", "pollInterval=1.5h"}, "> 16200)"},
		{[]string{"--set", "pollInterval=1d12h"}, "> 388800)"},
		{[]string{"--set", "pollInterval=1h", "--set", "prometheusRule.cycleStaleSeconds=1234"}, "> 1234)"},
	} {
		args := append([]string{"--values", minimal, "--set", "prometheusRule.enabled=true"}, tt.set...)
		rules := alertRules(t, args...)
		stale := rules["GhmirrorNoCompletedCycle"]
		if !strings.Contains(stale.expr, "time() - ghmirror_sync_last_completed_cycle_timestamp_seconds{job=\"ghmirror\"} "+tt.want) {
			t.Errorf("%v: %s", tt.set, stale.expr)
		}
		if !strings.HasPrefix(stale.expr, `(ghmirror_sync_last_completed_cycle_timestamp_seconds{job="ghmirror"} > 0) and `) {
			t.Errorf("GhmirrorNoCompletedCycle fires before the first cycle: %s", stale.expr)
		}
		never := rules["GhmirrorNoCycleSinceStart"]
		if never.severity != "warning" || stale.severity != "critical" ||
			!strings.Contains(never.expr, `_timestamp_seconds{job="ghmirror"} == 0`) ||
			!strings.Contains(never.expr, `time() - process_start_time_seconds{job="ghmirror"} > 3600`) {
			t.Errorf("GhmirrorNoCycleSinceStart: %s (%s)", never.expr, never.severity)
		}
	}
}

var docMetric = regexp.MustCompile(`\b(ghmirror_[a-z0-9_]+|up|process_start_time_seconds|kubelet_volume_stats_[a-z_]+)\b`)

// docs/observability.md and the PrometheusRule describe the same alerts:
// one rule per documented alert (the docs' "Clones turned away" row holds
// two expressions), built from the same series.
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
	rows, documented := 0, map[string]bool{}
	for _, line := range strings.Split(section, "\n") {
		cells := strings.Split(line, " | ")
		if !strings.HasPrefix(line, "| ") || len(cells) < 3 || strings.HasPrefix(line, "| Alert") || strings.HasPrefix(line, "|---") {
			continue
		}
		rows++
		for _, m := range docMetric.FindAllString(strings.Join(cells[1:len(cells)-1], " "), -1) {
			documented[m] = true
		}
	}
	rules := alertRules(t, everything...)
	if len(rules) != rows+1 {
		t.Errorf("%d alert rules for %d documented alerts (want one more rule than rows)", len(rules), rows)
	}
	used := map[string]bool{}
	for _, r := range rules {
		bare := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(r.expr, " ")
		for _, m := range docMetric.FindAllString(bare, -1) {
			used[m] = true
		}
	}
	for m := range documented {
		if !used[m] {
			t.Errorf("docs/observability.md alerts on %s, the PrometheusRule does not", m)
		}
	}
	for m := range used {
		if !documented[m] {
			t.Errorf("the PrometheusRule alerts on %s, docs/observability.md does not", m)
		}
	}
	for _, phrase := range []string{`or absent(up{job="ghmirror"})`, "No cycle since start", `_timestamp_seconds{job="ghmirror"} > 0 and`} {
		if !strings.Contains(section, phrase) {
			t.Errorf("docs/observability.md lacks %q", phrase)
		}
	}
}

func TestNetworkPolicy(t *testing.T) {
	// Scrapes would be dropped: say so instead of rendering it.
	out, err := helmTemplate("--values", minimal, "--set", "networkPolicy.enabled=true", "--set", "serviceMonitor.enabled=true")
	if err == nil || !strings.Contains(out, "networkPolicy.opsFrom (") {
		t.Errorf("a ServiceMonitor behind a NetworkPolicy without opsFrom rendered: %v\n%s", err, out)
	}
	ports := func(args ...string) string {
		np := only(t, render(t, append([]string{"--values", minimal, "--set", "networkPolicy.enabled=true"}, args...)...), "NetworkPolicy")
		var got []string
		egress, _ := at(np, "spec", "egress").([]any)
		for _, rule := range egress {
			if at(rule, "to") != nil {
				t.Errorf("a default egress rule names a destination: %v", rule)
			}
			list, _ := at(rule, "ports").([]any)
			for _, p := range list {
				got = append(got, strings.TrimSpace(strings.Join(flatten(at(p, "port")), "")+"/"+strings.Join(flatten(at(p, "protocol")), "")))
			}
		}
		return strings.Join(got, " ")
	}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{nil, "53/UDP 53/TCP 443/TCP"},
		{[]string{"--set", "oidc.issuer=http://dex.auth.svc:5556/dex"}, "53/UDP 53/TCP 443/TCP 5556/TCP"},
		{[]string{"--set", "oidc.issuer=http://dex.auth.svc"}, "53/UDP 53/TCP 443/TCP 80/TCP"},
		{[]string{"--set", "otlp.endpoint=http://otel.observability:4318"}, "53/UDP 53/TCP 443/TCP 4318/TCP"},
		{[]string{"--set", "otlp.endpoint=https://otel.example.com"}, "53/UDP 53/TCP 443/TCP"},
		{[]string{"--set", "otlp.endpoint=http://otel:4318", "--set", "networkPolicy.egress.otlp=false", "--set", "networkPolicy.egress.dns=false"}, "443/TCP"},
		{[]string{"--set", "networkPolicy.egress.https=false", "--set", "networkPolicy.egress.oidcIssuer=false"}, "53/UDP 53/TCP"},
	} {
		if got := ports(tt.args...); got != tt.want {
			t.Errorf("%v: egress ports %q, want %q", tt.args, got, tt.want)
		}
	}
}
