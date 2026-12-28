package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/justin13888/ghmirror/internal/testing/readme"
)

// The user documentation states defaults in three places: the README's
// configuration table, the chart's values.yaml and .env.example. These tests
// hold each of them to `keys`, the one place a default is decided.

const (
	readmePath  = "../../README.md"
	valuesPath  = "../../charts/ghmirror/values.yaml"
	envFilePath = "../../.env.example"
)

func chartValues(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatalf("%s: %v", valuesPath, err)
	}
	return values
}

// lookup walks a dotted chart key; ok is false when the chart has no such
// value.
func lookup(values map[string]any, dotted string) (v any, ok bool) {
	v = values
	for part := range strings.SplitSeq(dotted, ".") {
		m, isMap := v.(map[string]any)
		if !isMap {
			return nil, false
		}
		if v, ok = m[part]; !ok {
			return nil, false
		}
	}
	return v, true
}

var upper = regexp.MustCompile(`[A-Z]`)

// configKey returns the binary's setting a chart value feeds: `pollInterval`
// is `poll_interval`. Nested chart values (persistence, otlp) have none.
func configKey(chartKey string) (key, bool) {
	name := upper.ReplaceAllStringFunc(chartKey, func(s string) string { return "_" + strings.ToLower(s) })
	for _, k := range keys {
		if k.name == name {
			return k, true
		}
	}
	return key{}, false
}

// chartDefault is the chart's own default as the README would print it, or
// "" when the chart leaves the value to the binary.
func chartDefault(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case []any:
		if len(v) == 0 {
			return ""
		}
	case map[string]any:
		return ""
	}
	return fmt.Sprint(v)
}

// Every row of the README's configuration table names a value the chart
// has, with the default the chart or, where the chart leaves it to the
// binary, the binary really uses.
func TestReadmeConfigurationTableStatesTheRealDefaults(t *testing.T) {
	sections, err := readme.Load(readmePath, "Configuration")
	if err != nil {
		t.Fatal(err)
	}
	values := chartValues(t)
	documented := map[string]bool{}
	for _, row := range sections[0].Rows() {
		if len(row) != 3 {
			t.Fatalf("row %q: want the columns Value, Default, Meaning", row)
		}
		name, stated := readme.Code(row[0]), readme.Code(row[1])
		documented[name] = true
		v, ok := lookup(values, name)
		if !ok {
			t.Errorf("README documents the chart value %q, which values.yaml does not have", name)
			continue
		}
		want := chartDefault(v)
		if k, ok := configKey(name); ok {
			if want != "" && want != k.def {
				t.Errorf("%s: values.yaml defaults to %q, the binary to %q", name, want, k.def)
			}
			want = k.def
		}
		if stated != want {
			t.Errorf("README states the default of %s as %q (in backticks; none means no default), the real one is %q", name, stated, want)
		}
	}
	for _, name := range []string{
		"include", "exclude", "skipArchived", "skipForks", "pollInterval", "retention", "minFree",
		"persistence.size", "persistence.storageClass", "persistence.existingClaim", "otlp.endpoint",
	} {
		if !documented[name] {
			t.Errorf("the README's configuration table no longer documents %s", name)
		}
	}
}

// fileName matches inline code that names a file, not a chart value.
var (
	fileName   = regexp.MustCompile(`\.(yaml|md|pem|bundle|git|example)$`)
	dottedCode = regexp.MustCompile(`^([a-z][A-Za-z]*(?:\.[a-z][A-Za-z]*)+)(?::.*)?$`)
)

// Every dotted chart value the README mentions anywhere exists.
func TestReadmeNamesOnlyChartValuesThatExist(t *testing.T) {
	whole, err := readme.Whole(readmePath)
	if err != nil {
		t.Fatal(err)
	}
	values := chartValues(t)
	checked := 0
	for _, code := range whole.Inline() {
		m := dottedCode.FindStringSubmatch(code)
		if m == nil || fileName.MatchString(m[1]) {
			continue
		}
		checked++
		if _, ok := lookup(values, m[1]); !ok {
			t.Errorf("README mentions the chart value `%s`, which values.yaml does not have", m[1])
		}
	}
	if checked < 5 {
		t.Errorf("only %d chart values recognised in the README: the pattern no longer matches how it writes them", checked)
	}
}

// The README's opening promises are the defaults in words.
func TestReadmeIntroductionStatesTheRealDefaults(t *testing.T) {
	whole, err := readme.Whole(readmePath)
	if err != nil {
		t.Fatal(err)
	}
	def := func(name string) time.Duration {
		k, _ := configKey(name)
		d, err := ParseDuration(k.def)
		if err != nil {
			t.Fatalf("default of %s: %v", name, err)
		}
		return d
	}
	for _, want := range []string{
		fmt.Sprintf("every %d minutes", int(def("pollInterval").Minutes())),
		fmt.Sprintf("%d days by default", int(def("retention").Hours()/24)),
	} {
		if !strings.Contains(strings.Join(strings.Fields(whole.Body), " "), want) {
			t.Errorf("README does not say %q, which is what the defaults are", want)
		}
	}
}

var binaryDefault = regexp.MustCompile("\\(binary default `?([^`)]+)`?\\)")

// values.yaml repeats the binary's default in the comment of each value it
// leaves empty.
func TestChartCommentsStateTheBinaryDefaults(t *testing.T) {
	data, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatal(err)
	}
	stated, checked := "", 0
	for line := range strings.SplitSeq(string(data), "\n") {
		if m := binaryDefault.FindStringSubmatch(line); m != nil {
			stated = m[1]
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "#") || stated == "" {
			continue
		}
		name, _, _ := strings.Cut(line, ":")
		k, ok := configKey(name)
		if !ok {
			t.Errorf("values.yaml states a binary default for %q, which is not a setting", name)
		} else if k.def != stated {
			t.Errorf("values.yaml says the binary default of %s is %q, it is %q", name, stated, k.def)
		}
		stated = ""
		checked++
	}
	if checked < 4 {
		t.Errorf("only %d binary defaults found in values.yaml comments", checked)
	}
}

var envExample = regexp.MustCompile(`^#?(GHM_[A-Z0-9_]+)=(.*)$`)

// .env.example names only settings that exist, and the defaults it shows
// commented out are the real ones.
func TestEnvExampleStatesTheRealDefaults(t *testing.T) {
	data, err := os.ReadFile(envFilePath)
	if err != nil {
		t.Fatal(err)
	}
	byEnv := map[string]key{}
	for _, k := range keys {
		byEnv[k.env()] = k
	}
	seen := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		m := envExample.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		seen++
		k, ok := byEnv[m[1]]
		switch {
		case !ok:
			t.Errorf(".env.example names %s, which is not a setting", m[1])
		case strings.HasPrefix(line, "#") && k.def != "" && m[2] != k.def:
			t.Errorf(".env.example shows %s=%s as the default, it is %q", m[1], m[2], k.def)
		case !strings.HasPrefix(line, "#") && !k.required:
			t.Errorf(".env.example sets %s, which is optional: show it commented out", m[1])
		}
	}
	if seen < 10 {
		t.Errorf("only %d settings found in .env.example", seen)
	}
}
