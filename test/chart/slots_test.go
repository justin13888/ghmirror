//go:build chart

package chart

import (
	"regexp"
	"testing"
)

// The saturation alert compares the slots in use with the number of slots
// the binary reports: a constant in the rule would be wrong as soon as the
// binary's limit changed. (The `> 0` keeps it quiet for a process that has
// not built its handler yet and reports no slots.)
func TestCloneSlotAlertFollowsTheBinary(t *testing.T) {
	rules := alertRules(t, everything...)
	rule := rules["GhmirrorCloneSlotsSaturated"]
	want := `ghmirror_upload_pack_in_flight{job="ghmirror"} >= (ghmirror_upload_pack_slots{job="ghmirror"} > 0)`
	if rule.expr != want || rule.wait != "15m" {
		t.Errorf("GhmirrorCloneSlotsSaturated: %s for %s, want %s for 15m", rule.expr, rule.wait, want)
	}
	constant := regexp.MustCompile(`ghmirror_upload_pack_in_flight(\{[^}]*\})? *[<>=!]+ *[0-9]`)
	for name, r := range rules {
		if constant.MatchString(r.expr) {
			t.Errorf("%s compares the slots in use with a constant: %s", name, r.expr)
		}
	}
}
