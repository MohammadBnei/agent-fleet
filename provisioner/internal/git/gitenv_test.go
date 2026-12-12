package git

import (
	"slices"
	"testing"
)

func TestMergeGitConfigEnv_KeepsTheAmbientEntries(t *testing.T) {
	base := []string{"PATH=/bin", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url.http://a/.insteadOf", "GIT_CONFIG_VALUE_0=https://b/"}
	add := []string{"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http.x/.extraHeader", "GIT_CONFIG_VALUE_0=h0", "GIT_CONFIG_KEY_1=http.y/.extraHeader", "GIT_CONFIG_VALUE_1=h1"}
	got := mergeGitConfigEnv(base, add)
	for _, w := range []string{"PATH=/bin", "GIT_CONFIG_KEY_0=url.http://a/.insteadOf", "GIT_CONFIG_VALUE_0=https://b/",
		"GIT_CONFIG_KEY_1=http.x/.extraHeader", "GIT_CONFIG_VALUE_1=h0", "GIT_CONFIG_KEY_2=http.y/.extraHeader", "GIT_CONFIG_VALUE_2=h1", "GIT_CONFIG_COUNT=3"} {
		if !slices.Contains(got, w) {
			t.Errorf("missing %q in %v", w, got)
		}
	}
	n := 0
	for _, e := range got {
		if len(e) > 17 && e[:17] == "GIT_CONFIG_COUNT=" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d COUNT entries", n)
	}
	// No ambient config: the add's own numbering stands.
	if got := mergeGitConfigEnv([]string{"A=b"}, add); !slices.Contains(got, "GIT_CONFIG_COUNT=2") || !slices.Contains(got, "GIT_CONFIG_KEY_1=http.y/.extraHeader") {
		t.Errorf("plain merge: %v", got)
	}
}
