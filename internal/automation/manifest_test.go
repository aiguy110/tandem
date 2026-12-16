package automation

import (
	"errors"
	"strings"
	"testing"
)

func TestParseManifest(t *testing.T) {
	source := []byte(`
/**
 * @tandem
 * name: inbox watcher
 * description: Finds interesting mail.
 * tools:
 *   - name: tandem-playwright.browser_find
 *     reason: Search the inbox
 * browser:
 *   snapshot: signed-in-mail
 * schedule:
 *   cron: "every 5m"
 *   timezone: America/New_York
 *   concurrency: skip
 * wake:
 *   agentProfile: inbox-triage
 *   prompt: Review the matching message.
 *   suppression: until_closed
 */
import { report } from "tandem:runtime";
`)
	m, err := ParseManifest(source)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "inbox watcher" || len(m.Tools) != 1 || m.Tools[0].Reason != "Search the inbox" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	if m.Browser == nil || m.Browser.Snapshot != "signed-in-mail" {
		t.Fatalf("unexpected browser: %+v", m.Browser)
	}
	if m.Schedule == nil || m.Schedule.Cron != "every 5m" || m.Schedule.Concurrency != "skip" {
		t.Fatalf("unexpected schedule: %+v", m.Schedule)
	}
	if m.Wake == nil || m.Wake.AgentProfile != "inbox-triage" || m.Wake.Suppression != WakeSuppressionUntilClosed {
		t.Fatalf("unexpected wake: %+v", m.Wake)
	}
}

func TestParseManifestRequiresLeadingComment(t *testing.T) {
	_, err := ParseManifest([]byte(`console.log("before"); /** @tandem
name: late
*/`))
	if !errors.Is(err, ErrNoFrontmatter) {
		t.Fatalf("got %v, want ErrNoFrontmatter", err)
	}
}

func TestParseManifestRejectsUnknownAndInvalidFields(t *testing.T) {
	tests := []struct {
		name, yaml, contains string
	}{
		{"unknown", "name: x\npermissions: []", "field permissions not found"},
		{"missing name", "description: x", "name is required"},
		{"missing reason", "name: x\ntools:\n  - name: browser.find", "reason is required"},
		{"duplicate tool", "name: x\ntools:\n  - name: a\n    reason: one\n  - name: a\n    reason: two", "listed more than once"},
		{"empty snapshot", "name: x\nbrowser: {}", "browser.snapshot is required"},
		{"missing cron", "name: x\nschedule:\n  timezone: UTC", "schedule.cron is required"},
		{"bad concurrency", "name: x\nschedule:\n  cron: daily\n  concurrency: replace", "must be skip or queue"},
		{"missing agent", "name: x\nwake:\n  prompt: help", "wake.agentProfile is required"},
		{"bad wake suppression", "name: x\nwake:\n  agentProfile: triage\n  suppression: forever", "wake.suppression must be"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := []byte("/**\n * @tandem\n" + tt.yaml + "\n */")
			_, err := ParseManifest(source)
			if err == nil || !strings.Contains(err.Error(), tt.contains) {
				t.Fatalf("got %v, want error containing %q", err, tt.contains)
			}
		})
	}
}

func TestWakeProfileTargets(t *testing.T) {
	for _, tc := range []struct {
		profile, host, slug, err string
	}{
		{profile: "paddler:shepherd", slug: "shepherd"},
		{profile: "paddler:llu-d4tfbvm4/shepherd", host: "llu-d4tfbvm4", slug: "shepherd"},
		{profile: "inbox-triage"},
		{profile: "identity:shepherd", err: "use paddler:shepherd"},
		{profile: "paddler:/shepherd", err: "must be paddler:<slug>"},
		{profile: "paddler:a/b/c", err: "must be paddler:<slug>"},
		{profile: "paddler:", err: "must be paddler:<slug>"},
	} {
		m := Manifest{Name: "x", Wake: &WakeSpec{AgentProfile: tc.profile}}
		err := m.Validate()
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %v, want %q", tc.profile, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.profile, err)
		}
		host, slug, _ := ParsePaddlerWake(tc.profile)
		if host != tc.host || slug != tc.slug {
			t.Errorf("%s: parsed %q/%q, want %q/%q", tc.profile, host, slug, tc.host, tc.slug)
		}
	}
}
