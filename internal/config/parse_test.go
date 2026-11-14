package config

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestParseDuration(t *testing.T) {
	good := map[string]time.Duration{
		"365d":    365 * day,
		"1d":      day,
		"0d":      0,
		"1d12h":   36 * time.Hour,
		"2d30m":   48*time.Hour + 30*time.Minute,
		"90s":     90 * time.Second,
		"2m":      2 * time.Minute,
		"1h30m":   90 * time.Minute,
		"1.5h":    90 * time.Minute,
		"100ms":   100 * time.Millisecond,
		"106751d": 106751 * day,
	}
	for in, want := range good {
		if got, err := ParseDuration(in); err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "d", "abc", "5", "1.5d", "-1d", "-5m", "1d-5m", "1dd", "d5",
		"106752d", "106751d24h", "99999999999999999999d", "1d1d", "5 d",
	} {
		if got, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q) accepted: %v", in, got)
		}
	}
}

func TestParseMinFree(t *testing.T) {
	good := map[string]MinFree{
		"10%":        {Percent: 10},
		"0%":         {},
		"0":          {},
		"99.9%":      {Percent: 99.9},
		"5GiB":       {Bytes: 5 << 30},
		"500MB":      {Bytes: 500e6},
		"1TiB":       {Bytes: 1 << 40},
		"2TB":        {Bytes: 2e12},
		"64KiB":      {Bytes: 64 << 10},
		"10KB":       {Bytes: 10e3},
		"7MiB":       {Bytes: 7 << 20},
		"3GB":        {Bytes: 3e9},
		"4096B":      {Bytes: 4096},
		"1073741824": {Bytes: 1 << 30},
		"5 GiB":      {Bytes: 5 << 30},
	}
	for in, want := range good {
		if got, err := ParseMinFree(in); err != nil || got != want {
			t.Errorf("ParseMinFree(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "%", "100%", "150%", "-1%", "NaN%", "ten%", "5G", "5gib", "GiB", "-5GiB",
		"1.5GiB", "99999999999TiB", "18446744073709551616", "5GiB%",
	} {
		if got, err := ParseMinFree(in); err == nil {
			t.Errorf("ParseMinFree(%q) accepted: %+v", in, got)
		}
	}
}

func TestMinFreeBelow(t *testing.T) {
	pct := MinFree{Percent: 10}
	if !pct.Below(99, 1000) || pct.Below(100, 1000) || pct.Below(500, 1000) {
		t.Error("percentage threshold is wrong")
	}
	abs := MinFree{Bytes: 4096}
	if !abs.Below(4095, 1<<40) || abs.Below(4096, 1<<40) {
		t.Error("absolute threshold is wrong")
	}
	if (MinFree{}).Below(0, 1000) {
		t.Error("a disabled guard tripped")
	}
}

// The loader never panics, and whatever it accepts is internally
// consistent.
func FuzzLoad(f *testing.F) {
	f.Add("GHM_WORKERS=4\nGHM_RETENTION=365d", "workers: 2\ninclude:\n  - a/*\n")
	f.Add("GHM_MIN_FREE=10%\nGHM_INCLUDE=*/*,x/y", "min_free: 5GiB\nretention: forever\n")
	f.Add("GHM_POLL_INTERVAL=1d2h\nGHM_BOGUS=1", "exclude: [a/b, c/d]\npoll_interval: 3m\n")
	f.Add("GHM_HTTP_ADDR=:1\nGHM_LOG_LEVEL=warn", "&a [*a]: x\n? [1,2]\n: 3\n")
	f.Add("GHM_PUBLIC_URL=http://[::1]:80/x", "app_id: 0x10\nskip_forks: yes\n")
	f.Fuzz(func(t *testing.T, envText, yamlText string) {
		env := append([]string{}, required...)
		env = append(env, "GHM_CONFIG=/etc/ghmirror.yaml")
		env = append(env, strings.Split(envText, "\n")...)
		c, err := LoadFrom(env, fileWith(yamlText))
		if err != nil {
			if c != nil {
				t.Fatal("a config was returned together with an error")
			}
			return
		}
		switch {
		case c.AppID <= 0, c.Workers < 1, c.Workers > maxWorkers, c.PollInterval < time.Second,
			c.Retention < 0, len(c.Include) == 0, c.DataDir == "", c.PublicURL == "",
			c.MinFree.Percent < 0, c.MinFree.Percent >= 100, math.IsNaN(c.MinFree.Percent),
			c.MinFree.Percent > 0 && c.MinFree.Bytes > 0:
			t.Fatalf("accepted an inconsistent config: %+v", c)
		}
		for _, g := range append(append([]string{}, c.Include...), c.Exclude...) {
			if g != strings.ToLower(g) || strings.Count(g, "/") != 1 {
				t.Fatalf("accepted glob %q", g)
			}
		}
	})
}
