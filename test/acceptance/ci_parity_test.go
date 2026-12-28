package acceptance

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// builtins maps each task of `mise run check` that CI does not run as a
// [[repo.command]] to the vibe-check.toml settings that cover it.
var builtins = map[string][]string{
	// golangci-lint run also reports the formatters of .golangci.yml.
	"fmt:check":      {`go.fmt=true`, `go.lint="golangci-lint"`},
	"lint":           {`go.lint="golangci-lint"`},
	"mod:tidy:check": {`repo.freshness.command=["go", "mod", "tidy"]`},
	"typos":          {`repo.typos=true`},
	"actions:lint":   {`repo.actions=["actionlint"]`},
	"shell:lint":     {`repo.shell=["shellcheck"]`},
	// Without the baseline override, a vulnerability master has would pass.
	"vuln": {`go.vuln=true`, `baseline.go.vuln=false`},
	// This package has no build tag, so cover's `go test ./...` runs it.
	"acceptance:check": {`repo.command.command=["mise", "run", "cover", ":::", "e2e"]`},
}

var (
	checkTask = regexp.MustCompile(`(?ms)^\[tasks\.check\]$.*?^depends = \[$(.*?)^\]$`)
	taskTable = regexp.MustCompile(`(?m)^\[tasks\.(?:"([^"]+)"|([\w-]+))\]$`)
	quoted    = regexp.MustCompile(`"([^"]+)"`)
)

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(root + "/" + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func strs(s string) []string {
	var out []string
	for _, m := range quoted.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

// settings returns the `table.key=value` lines of a TOML file whose values
// each fit on one line, as vibe-check.toml's do.
func settings(text string) []string {
	var out []string
	table := ""
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			table = strings.Trim(line, "[]") + "."
			continue
		}
		key, value, ok := strings.Cut(line, " = ")
		if ok && !strings.HasPrefix(line, "#") {
			out = append(out, table+strings.Trim(key, `"`)+"="+value)
		}
	}
	return out
}

// TestCIRunsEveryTaskOfCheck holds vibe-check.toml, which CI runs, to
// `mise run check`, which the pre-push hook runs.
func TestCIRunsEveryTaskOfCheck(t *testing.T) {
	mise := read(t, "mise.toml")
	m := checkTask.FindStringSubmatch(mise)
	if m == nil {
		t.Fatal("mise.toml: no depends list in [tasks.check]; its form changed")
	}
	tasks := strs(m[1])
	if len(tasks) == 0 {
		t.Fatal("mise.toml: [tasks.check] depends on nothing")
	}
	defined := map[string]bool{}
	for _, m := range taskTable.FindAllStringSubmatch(mise, -1) {
		defined[m[1]+m[2]] = true
	}

	config := settings(read(t, "vibe-check.toml"))
	commands := map[string]bool{}
	for _, s := range config {
		args, ok := strings.CutPrefix(s, `repo.command.command=["mise", "run", `)
		if !ok {
			continue
		}
		for _, task := range strs(args) {
			if task == ":::" {
				continue
			}
			commands[task] = true
			if !defined[task] {
				t.Errorf("vibe-check.toml runs %q, which is not a task in mise.toml", task)
			}
		}
	}

	for _, task := range tasks {
		want, builtin := builtins[task]
		if !builtin && !commands[task] {
			t.Errorf("CI does not run %q: add it to vibe-check.toml as a [[repo.command]]", task)
		}
		for _, s := range want {
			if !slices.Contains(config, s) {
				t.Errorf("vibe-check.toml lacks %s, which covers %q in CI", s, task)
			}
		}
	}
	for task := range builtins {
		if !slices.Contains(tasks, task) {
			t.Errorf("builtins names %q, which `mise run check` does not run", task)
		}
	}
	if !slices.Contains(config, `repo.commits="conventional"`) {
		t.Error("vibe-check.toml does not check the commit messages")
	}
	if !commands["commits:title"] {
		t.Error("vibe-check.toml does not run commits:title, which checks the squash commit's subject")
	}
}

// TestCIRunsVibeCheckWithLockedTools checks the job itself: the required `CI`
// status waits for it, it uses the tools of mise.lock, and it hands over the
// pull request title.
func TestCIRunsVibeCheckWithLockedTools(t *testing.T) {
	var workflow struct {
		Env  map[string]string
		Jobs map[string]struct {
			If    string
			Needs []string
			Steps []struct {
				Uses string
				Env  map[string]string
				With map[string]string
			}
		}
	}
	if err := yaml.Unmarshal([]byte(read(t, ".github/workflows/ci.yml")), &workflow); err != nil {
		t.Fatal(err)
	}
	if workflow.Env["MISE_LOCKED"] != "1" {
		t.Error("ci.yml does not set MISE_LOCKED: tools could differ from mise.lock")
	}
	if !slices.Contains(workflow.Jobs["ci-ok"].Needs, "vibe-check") {
		t.Error("the required job ci-ok does not wait for vibe-check")
	}
	job := workflow.Jobs["vibe-check"]
	if job.If != "" {
		t.Error("the vibe-check job is conditional: ci-ok passes a skipped job")
	}
	provisioned, ran := false, false
	for _, step := range job.Steps {
		switch {
		case strings.HasPrefix(step.Uses, "jdx/mise-action@"):
			provisioned = true
		case strings.HasPrefix(step.Uses, "getkono/vibe-check@"):
			ran = true
			if !provisioned {
				t.Error("vibe-check runs before mise-action installs its tools")
			}
			if step.With["args"] != "--tools path" {
				t.Errorf("vibe-check args are %q, not --tools path: it would install tools with the lockfile off", step.With["args"])
			}
			if step.Env["PR_TITLE"] != "${{ github.event.pull_request.title }}" {
				t.Error("vibe-check is not given the pull request title")
			}
		}
	}
	if !ran {
		t.Error("the vibe-check job does not run getkono/vibe-check")
	}
}
