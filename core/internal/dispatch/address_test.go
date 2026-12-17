package dispatch

import (
	"testing"

	bridgev1 "github.com/MohammadBnei/ukubi-bridge/proto/gen/go/bridge/v1"
)

// @agent-reviewer addresses the reviewer role, by mention and label, case-insensitive; the role name still does.
func TestReviewerAliasAddress(t *testing.T) {
	comment := func(body string) *bridgev1.CloudEvent {
		return &bridgev1.CloudEvent{Type: "dev.bnei.forge.issue_comment.created", Subject: "forge/MohammadBnei/agent-fleet/pr/3",
			Data: []byte(`{"comment":{"body":"` + body + `"}}`)}
	}
	mentions, labels := roleNames("reviewer")
	for name, c := range map[string]struct {
		e    *bridgev1.CloudEvent
		want bool
	}{
		"the alias":         {comment("@agent-reviewer please"), true},
		"the role name":     {comment("@reviewer"), true},
		"another name":      {comment("@agent-reviewer-x"), false},
		"the alias in code": {comment("`@agent-reviewer`"), false},
	} {
		if got := addressesBy(c.e, mentions, labels); got != c.want {
			t.Errorf("%s: addresses %v, want %v", name, got, c.want)
		}
	}
	if m, _ := roleNames("dev"); len(m) != 1 || m[0] != "dev" {
		t.Errorf("dev has no alias: %v", m)
	}
	label := &bridgev1.CloudEvent{Type: "dev.bnei.forge.pull_request.label_updated", Subject: "forge/MohammadBnei/agent-fleet/pr/3", ActorLogin: "o",
		Data: []byte(`{"pull_request":{"labels":[{"name":"agent-reviewer"}]},"sender":{"login":"o"}}`)}
	if !addressesBy(label, mentions, labels) {
		t.Error("the alias label does not address the reviewer")
	}
}

// A hand-off wakes only who its text @mentions, never its publisher.
func TestHandOffTargets(t *testing.T) {
	hop := func(from, text string) *bridgev1.CloudEvent {
		return &bridgev1.CloudEvent{Type: "dev.bnei.agent.handoff", Subject: "forge/MohammadBnei/agent-fleet/pr/3",
			Actor: "agent", ActorLogin: "agent:" + from, Data: []byte(`{"text":"` + text + `"}`)}
	}
	for _, c := range []struct {
		name, key string
		names     []string
		e         *bridgev1.CloudEvent
		want      bool
	}{
		{"mentioned", "dev@r", []string{"dev"}, hop("reviewer@r", "@dev fix the nits"), true},
		{"untargeted", "dev@r", []string{"dev"}, hop("reviewer@r", "review done"), false},
		{"someone else mentioned", "dev@r", []string{"dev"}, hop("reviewer@r", "@other fix it"), false},
		{"quoted", "dev@r", []string{"dev"}, hop("reviewer@r", "> @dev"), false},
		{"its own publisher", "dev@r", []string{"dev"}, hop("dev@r", "@dev note to self"), false},
		{"no text", "dev@r", []string{"dev"}, &bridgev1.CloudEvent{ActorLogin: "agent:x", Data: []byte(`{"ask":"@dev"}`)}, false},
	} {
		if got := handsOffBy(c.e, c.key, c.names); got != c.want {
			t.Errorf("%s: handsOff %v, want %v", c.name, got, c.want)
		}
	}
}

// @dev@ukubi-game is not @dev: a following @ is no word boundary.
func TestMentionIsNotFollowedByAt(t *testing.T) {
	for _, c := range []struct {
		text, name string
		want       bool
	}{
		{"@dev please", "dev", true},
		{"@dev@ukubi-game please", "dev", false},
		{"ping @dev, then @dev@x", "dev", true},
		{"@owner@host", "owner", false},
		{"@agent-reviewer-agent-fleet@x", "agent-reviewer-agent-fleet", false},
	} {
		if got := mentions(c.text, c.name); got != c.want {
			t.Errorf("mentions(%q, %q) = %v, want %v", c.text, c.name, got, c.want)
		}
	}
}
