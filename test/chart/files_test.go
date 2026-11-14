//go:build chart

package chart

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/obs"
)

// metricToken matches what can only be a metric name in the alert
// expressions: `up`, or an identifier with an underscore (no PromQL function
// or keyword the rules use has one; one that does must be added to
// notMetrics below).
var metricToken = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)

var notMetrics = []string{}

// foreignMetrics are the series the alerts use that ghmirror does not
// produce itself: Prometheus' own `up`, the client library's process
// collector (on /metrics, see docs/observability.md) and the kubelet's
// volume statistics.
var foreignMetrics = []string{
	"up", "process_start_time_seconds",
	"kubelet_volume_stats_used_bytes", "kubelet_volume_stats_capacity_bytes",
}

// Every ghmirror_* metric an alert expression names is one the binary
// registers, and nothing else is used but the listed foreign series.
func TestAlertRulesUseRegisteredMetrics(t *testing.T) {
	registered := map[string]bool{}
	for _, m := range obs.Catalog() {
		registered[m.Name] = true
		if m.Type == "histogram" {
			for _, suffix := range []string{"_bucket", "_count", "_sum"} {
				registered[m.Name+suffix] = true
			}
		}
	}
	if len(registered) == 0 {
		t.Fatal("obs.Catalog() is empty")
	}
	rule := only(t, render(t, "--values", chartDir+"/ci/everything-values.yaml"), "PrometheusRule")
	groups, _ := at(rule, "spec", "groups").([]any)
	alerts, used := 0, map[string]bool{}
	for _, g := range groups {
		rules, _ := at(g, "rules").([]any)
		for _, r := range rules {
			alerts++
			name, _ := at(r, "alert").(string)
			expr, _ := at(r, "expr").(string)
			if name == "" || expr == "" {
				t.Errorf("a rule without alert or expr: %v", r)
			}
			// Label matchers, grouping lists and strings hold no metric names.
			bare := regexp.MustCompile(`\{[^}]*\}|\b(by|on|without|ignoring)\s*\([^)]*\)`).ReplaceAllString(expr, " ")
			for _, tok := range metricToken.FindAllString(bare, -1) {
				if (tok != "up" && !strings.Contains(tok, "_")) || slices.Contains(notMetrics, tok) {
					continue
				}
				used[tok] = true
				switch {
				case strings.HasPrefix(tok, "ghmirror_"):
					if !registered[tok] {
						t.Errorf("alert %s uses %s, which the binary does not register", name, tok)
					}
				case !slices.Contains(foreignMetrics, tok):
					t.Errorf("alert %s uses %s, which is neither a ghmirror metric nor a listed foreign one", name, tok)
				}
			}
		}
	}
	if alerts < 10 || !used["ghmirror_writer"] || !used["up"] {
		t.Errorf("%d alerts using %d metrics: the rule file was not parsed as expected", alerts, len(used))
	}
}

// The Go toolchain of the image is the one mise pins for everything else.
func TestContainerfileGoVersionMatchesMise(t *testing.T) {
	mise, err := os.ReadFile("../../mise.toml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^go = "([0-9.]+)"$`).FindSubmatch(mise)
	if m == nil {
		t.Fatal("mise.toml pins no Go version")
	}
	for _, file := range []string{"../../Containerfile", "../e2e/fakes/Containerfile"} {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "docker.io/library/golang:"+string(m[1])+"-alpine") {
			t.Errorf("%s does not build with Go %s, the version in mise.toml", file, m[1])
		}
	}
}

// release-please finds the two version lines by their marker; without it a
// release would publish the chart under the old version.
func TestChartVersionsCarryTheReleaseMarker(t *testing.T) {
	body, err := os.ReadFile(chartDir + "/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"version", "appVersion"} {
		re := regexp.MustCompile(`(?m)^` + key + `: "?[0-9]+\.[0-9]+\.[0-9]+"? # x-release-please-version$`)
		if !re.Match(body) {
			t.Errorf("Chart.yaml: %s has no x-release-please-version marker", key)
		}
	}
}

// The image the chart runs by default is the one the release publishes.
func TestDefaultImageIsTheReleasedOne(t *testing.T) {
	sts := only(t, render(t, "--values", minimal), "StatefulSet")
	containers, _ := at(sts, "spec", "template", "spec", "containers").([]any)
	if len(containers) != 1 {
		t.Fatalf("%d containers", len(containers))
	}
	image := fmt.Sprint(at(containers[0], "image"))
	if !regexp.MustCompile(`^ghcr\.io/justin13888/ghmirror:v[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(image) {
		t.Errorf("default image = %s, want ghcr.io/justin13888/ghmirror:v<appVersion>", image)
	}
}

// Without a previous release, release-please ignores the manifest's 0.0.0
// and proposes 1.0.0 unless initial-version says otherwise; after the first
// release, bump-minor-pre-major keeps breaking changes inside 0.x. The
// README tells users to follow `0.x`, which a 1.0.0 would never match.
func TestFirstReleaseIsZeroPointOne(t *testing.T) {
	var config struct {
		BumpMinorPreMajor bool `json:"bump-minor-pre-major"`
		Packages          map[string]struct {
			InitialVersion string `json:"initial-version"`
		} `json:"packages"`
	}
	readJSON(t, "../../release-please-config.json", &config)
	if got := config.Packages["."].InitialVersion; got != "0.1.0" {
		t.Errorf("release-please-config.json: initial-version of the root package = %q, want 0.1.0", got)
	}
	if !config.BumpMinorPreMajor {
		t.Error("release-please-config.json: bump-minor-pre-major is off, so a breaking change before 1.0 would release 1.0.0")
	}
	var manifest map[string]string
	readJSON(t, "../../.release-please-manifest.json", &manifest)
	version := manifest["."]
	if !strings.HasPrefix(version, "0.") {
		t.Errorf(".release-please-manifest.json: version %q is not 0.x", version)
	}
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), `semver: "0.x"`) {
		t.Error(`README.md no longer follows semver "0.x"; make this test agree with what it follows now`)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}
