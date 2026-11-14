package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const composePath = "../../compose.yaml"

// compose.yaml tells the reader how many settings .env.example makes them
// fill in. The number is the count of uncommented variables in the file's
// "required" block, and each of them is a setting this binary knows.
func TestComposeHeaderCountsTheRequiredSettings(t *testing.T) {
	env, err := os.ReadFile(envFilePath)
	if err != nil {
		t.Fatal(err)
	}
	_, block, found := strings.Cut(string(env), "# --- required")
	block, _, end := strings.Cut(block, "# --- optional")
	if !found || !end {
		t.Fatalf("%s: no block between `# --- required` and `# --- optional`", envFilePath)
	}
	required := regexp.MustCompile(`(?m)^(GHM_[A-Z_]+)=`).FindAllStringSubmatch(block, -1)
	for _, m := range required {
		known := false
		for _, k := range keys {
			known = known || (k.required && k.env() == m[1])
		}
		if !known {
			t.Errorf("%s lists %s as required, which is not a required setting", envFilePath, m[1])
		}
	}
	words := []string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine"}
	if len(required) == 0 || len(required) >= len(words) {
		t.Fatalf("%s has %d required settings", envFilePath, len(required))
	}
	compose, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatal(err)
	}
	said := regexp.MustCompile(`fill in the (\w+) required settings`).FindSubmatch(compose)
	if said == nil {
		t.Fatalf("%s does not say how many settings to fill in", composePath)
	}
	if got, want := string(said[1]), words[len(required)]; got != want {
		t.Errorf("%s says to fill in the %s required settings; %s has %s", composePath, got, envFilePath, want)
	}
}
