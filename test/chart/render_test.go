//go:build chart

// Package chart holds the invariants of charts/ghmirror and of the files
// that must agree with it. They need the pinned `helm` on PATH, so they are
// behind the `chart` build tag: run them with `mise run chart:invariants`.
package chart

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const chartDir = "../../charts/ghmirror"

// object is one rendered Kubernetes object.
type object = map[string]any

func kindOf(o object) string { s, _ := o["kind"].(string); return s }

// at walks nested maps; it returns nil when a key is missing.
func at(v any, path ...string) any {
	for _, key := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[key]
	}
	return v
}

// helmTemplate renders the chart and returns helm's combined output.
func helmTemplate(args ...string) (string, error) {
	cmd := exec.Command("helm", append([]string{"template", "ghmirror", chartDir, "--namespace", "ghmirror"}, args...)...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return stderr.String(), err
	}
	return out.String(), nil
}

// render renders the chart with the given arguments and parses the objects.
func render(t *testing.T, args ...string) []object {
	t.Helper()
	out, err := helmTemplate(args...)
	if err != nil {
		t.Fatalf("helm template %v: %v\n%s", args, err, out)
	}
	var objs []object
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var o object
		if err := dec.Decode(&o); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("rendered YAML: %v", err)
		}
		if o != nil {
			objs = append(objs, o)
		}
	}
	return objs
}

// scenarios lists the values files under the chart's ci/ directory.
func scenarios(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(chartDir, "ci", "*-values.yaml"))
	if err != nil || len(files) < 4 {
		t.Fatalf("ci scenarios: %v, %v", files, err)
	}
	return files
}

// eachScenario runs fn on the objects of every ci scenario.
func eachScenario(t *testing.T, fn func(t *testing.T, objs []object)) {
	t.Helper()
	for _, values := range scenarios(t) {
		t.Run(filepath.Base(values), func(t *testing.T) {
			fn(t, render(t, "--values", values))
		})
	}
}

// only returns the single object of a kind.
func only(t *testing.T, objs []object, kind string) object {
	t.Helper()
	var found []object
	for _, o := range objs {
		if kindOf(o) == kind {
			found = append(found, o)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d objects of kind %s, want 1", len(found), kind)
	}
	return found[0]
}

const minimal = chartDir + "/ci/minimal-values.yaml"
