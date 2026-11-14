package gitx

import (
	"os"
	"path/filepath"
	"strconv"
)

// baseEnv is the complete environment of a child before per-call additions.
// Nothing is inherited from the parent except the value of PATH.
func baseEnv(home, tmp string) []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = defaultPath
	}
	return []string{
		"PATH=" + path,
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"LANG=C",
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=ghmirror",
		"GIT_AUTHOR_EMAIL=ghmirror@localhost",
		"GIT_COMMITTER_NAME=ghmirror",
		"GIT_COMMITTER_EMAIL=ghmirror@localhost",
	}
}

// Environ returns the environment a child would get for the given call. The
// credential values are included, so the result must never be logged.
//
// Variables gitx sets come last, so neither Options.ExtraEnv nor Cmd.Env
// can redirect a command to another repository or another askpass helper.
func (r *Runner) Environ(c Cmd) []string {
	env := make([]string, 0, len(r.baseEnv)+len(c.Env)+2*len(c.Config)+10)
	env = append(env, r.baseEnv...)
	env = append(env, c.Env...)
	config := c.Config
	if c.Dir != "" {
		env = append(env,
			// Explicit GIT_DIR: no repository discovery at all. The ceiling
			// is belt and braces for helpers that might discover anyway.
			"GIT_DIR="+c.Dir,
			"GIT_CEILING_DIRECTORIES="+filepath.Dir(c.Dir),
		)
		// The repository is ours even when the volume's owner is not the
		// user we run as (a Kubernetes fsGroup mount, a changed runAsUser):
		// without this git refuses it as "dubious ownership". Scoped to the
		// one directory this command is about.
		config = append([]string{"safe.directory=" + c.Dir}, config...)
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(config)))
	for i, kv := range config {
		key, value := kv, ""
		for j := 0; j < len(kv); j++ {
			if kv[j] == '=' {
				key, value = kv[:j], kv[j+1:]
				break
			}
		}
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+key, "GIT_CONFIG_VALUE_"+n+"="+value)
	}
	if c.Creds != nil {
		env = append(env,
			"GIT_ASKPASS="+r.askpass,
			askpassMarkerEnv+"=1",
			askpassUserEnv+"="+c.Creds.Username,
			askpassPassEnv+"="+c.Creds.Password,
			askpassOriginEnv+"="+c.Creds.Origin,
		)
	}
	return env
}
