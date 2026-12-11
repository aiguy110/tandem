package orchestration

import (
	"strings"
	"testing"
	"time"
)

func TestMatcher(t *testing.T) {
	turn := Event{Kind: KindTurnEnded, ID: "s1:p1",
		Fields: map[string]string{"sessionId": "s1", "sessionName": "visa-check", "repo": "/repos/visa", "paddler": "visa", "stopReason": "end_turn"},
		Text:   "visa-check end_turn", Scope: Scope{SessionID: "s1", Paddler: "visa", Repo: "/repos/visa"}}
	message := Event{Kind: KindMessageReceived, ID: "env-1",
		Fields: map[string]string{"to": "@paddler:home/visa", "from": "@session:home/worker", "messageKind": "send"},
		Text:   "The Embassy appointment moved; visa renewal is fine.", PrivateText: true, Scope: Scope{Paddler: "visa"}}
	for _, tc := range []struct {
		name  string
		match Match
		ev    Event
		owner string
		want  bool
	}{
		{"kind matches", Match{Kind: KindTurnEnded, Scope: ScopeAny}, turn, OwnerUser, true},
		{"other kind", Match{Kind: KindSessionIdle, Scope: ScopeAny}, turn, OwnerUser, false},
		{"field equality", Match{Kind: KindTurnEnded, Fields: map[string]string{"stopReason": "end_turn"}, Scope: ScopeAny}, turn, OwnerUser, true},
		{"field mismatch", Match{Kind: KindTurnEnded, Fields: map[string]string{"stopReason": "cancelled"}, Scope: ScopeAny}, turn, OwnerUser, false},
		{"all fields must hold", Match{Kind: KindTurnEnded, Fields: map[string]string{"stopReason": "end_turn", "repo": "/other"}, Scope: ScopeAny}, turn, OwnerUser, false},
		{"own scope for paddler", Match{Kind: KindTurnEnded, Scope: ScopeOwn}, turn, "visa", true},
		{"own scope excludes other paddler", Match{Kind: KindTurnEnded, Scope: ScopeOwn}, turn, "taxes", false},
		{"own scope for user is everything", Match{Kind: KindTurnEnded, Scope: ScopeOwn}, turn, OwnerUser, true},
		{"session scope", Match{Kind: KindTurnEnded, Scope: "session:s1"}, turn, "taxes", true},
		{"other session scope", Match{Kind: KindTurnEnded, Scope: "session:s2"}, turn, OwnerUser, false},
		{"paddler scope", Match{Kind: KindTurnEnded, Scope: "paddler:visa"}, turn, "taxes", true},
		{"repo scope", Match{Kind: KindTurnEnded, Scope: "repo:/repos/visa"}, turn, OwnerUser, true},
		{"other repo scope", Match{Kind: KindTurnEnded, Scope: "repo:/repos"}, turn, OwnerUser, false},
		{"keyword whole token", Match{Kind: KindMessageReceived, Scope: ScopeAny, Keywords: [][]string{{"embassy"}}}, message, OwnerUser, true},
		{"keyword is not a substring match", Match{Kind: KindMessageReceived, Scope: ScopeAny, Keywords: [][]string{{"embass"}}}, message, OwnerUser, false},
		{"keyword group is AND", Match{Kind: KindMessageReceived, Scope: ScopeAny, Keywords: [][]string{{"embassy", "passport"}}}, message, OwnerUser, false},
		{"keyword groups are OR", Match{Kind: KindMessageReceived, Scope: ScopeAny, Keywords: [][]string{{"embassy", "passport"}, {"renewal", "visa"}}}, message, OwnerUser, true},
		{"multi-word term is contiguous", Match{Kind: KindMessageReceived, Scope: ScopeAny, Keywords: [][]string{{"embassy appointment"}}}, message, OwnerUser, true},
		{"multi-word term out of order", Match{Kind: KindMessageReceived, Scope: ScopeAny, Keywords: [][]string{{"appointment embassy"}}}, message, OwnerUser, false},
		{"body visible to the recipient paddler", Match{Kind: KindMessageReceived, Scope: ScopeAny, Keywords: [][]string{{"embassy"}}}, message, "visa", true},
		{"body hidden from other paddlers", Match{Kind: KindMessageReceived, Scope: ScopeAny, Keywords: [][]string{{"embassy"}}}, message, "taxes", false},
		{"no keywords ignore body visibility", Match{Kind: KindMessageReceived, Scope: ScopeAny}, message, "taxes", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.match
			for i, group := range m.Keywords {
				for j := range group {
					m.Keywords[i][j] = strings.ToLower(group[j])
				}
			}
			if got := m.matches(newSubject(tc.ev), tc.owner); got != tc.want {
				t.Fatalf("matches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMessageSummaryHidesBodyFromNonRecipients(t *testing.T) {
	ev := Event{Kind: KindMessageReceived, Fields: map[string]string{"messageKind": "send", "from": "a", "to": "b"}, Text: "secret plans", PrivateText: true, Scope: Scope{Paddler: "visa"}}
	if got := ev.summary("taxes"); strings.Contains(got, "secret") {
		t.Fatalf("summary for another paddler leaked the body: %q", got)
	}
	if got := ev.summary("visa"); !strings.Contains(got, "secret plans") {
		t.Fatalf("summary for the recipient lacks the body: %q", got)
	}
}

func TestMatchNormalize(t *testing.T) {
	for _, tc := range []struct {
		name, owner, wantErr, wantScope string
		match                           Match
	}{
		{name: "paddler default scope", owner: "visa", match: Match{Kind: KindSessionIdle}, wantScope: ScopeOwn},
		{name: "user default scope", owner: OwnerUser, match: Match{Kind: KindSessionIdle}, wantScope: ScopeAny},
		{name: "unknown kind", owner: OwnerUser, match: Match{Kind: "ticket_changed"}, wantErr: "unknown event kind"},
		{name: "unknown field", owner: OwnerUser, match: Match{Kind: KindTimerFired, Fields: map[string]string{"stopReason": "x"}}, wantErr: "no field"},
		{name: "bad scope", owner: OwnerUser, match: Match{Kind: KindSessionIdle, Scope: "repo:relative"}, wantErr: "absolute"},
		{name: "unknown scope", owner: OwnerUser, match: Match{Kind: KindSessionIdle, Scope: "host:x"}, wantErr: "invalid scope"},
		{name: "empty group", owner: OwnerUser, match: Match{Kind: KindSessionIdle, Keywords: [][]string{{}}}, wantErr: "keyword group"},
		{name: "blank term", owner: OwnerUser, match: Match{Kind: KindSessionIdle, Keywords: [][]string{{" - "}}}, wantErr: "keyword terms"},
		{name: "legacy identity scope", owner: OwnerUser, match: Match{Kind: KindSessionIdle, Scope: "identity:visa"}, wantScope: "paddler:visa"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.match.normalize(tc.owner)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got.Scope != tc.wantScope {
				t.Fatalf("got %+v err=%v, want scope %q", got, err, tc.wantScope)
			}
		})
	}
	got, err := Match{Kind: KindSessionIdle, Keywords: [][]string{{" Embassy "}}}.normalize(OwnerUser)
	if err != nil || got.Keywords[0][0] != "embassy" {
		t.Fatalf("keywords not lowercased and trimmed: %+v err=%v", got.Keywords, err)
	}
	got, err = Match{Kind: KindTimerFired, Fields: map[string]string{"identity": "visa"}}.normalize(OwnerUser)
	if err != nil || got.Fields["paddler"] != "visa" || len(got.Fields) != 1 {
		t.Fatalf("legacy identity field not renamed: %+v err=%v", got.Fields, err)
	}
}

func TestTriggerSpecNormalize(t *testing.T) {
	ptr := func(v int) *int { return &v }
	base := func(a TriggerAction) TriggerSpec {
		return TriggerSpec{Name: "watch", Match: Match{Kind: KindTurnEnded}, Action: a}
	}
	for _, tc := range []struct {
		name    string
		spec    TriggerSpec
		owner   string
		human   bool
		wantErr string
	}{
		{name: "wake self", spec: base(TriggerAction{Type: ActionWakePaddler, Slug: "visa"}), owner: "visa"},
		{name: "legacy wake_identity", spec: base(TriggerAction{Type: "wake_identity", Slug: "visa"}), owner: "visa"},
		{name: "wake other paddler refused", spec: base(TriggerAction{Type: ActionWakePaddler, Slug: "taxes"}), owner: "visa", wantErr: "only wake itself"},
		{name: "human may retarget", spec: base(TriggerAction{Type: ActionWakePaddler, Slug: "taxes"}), owner: "visa", human: true},
		{name: "user may wake any paddler", spec: base(TriggerAction{Type: ActionWakePaddler, Slug: "taxes"}), owner: OwnerUser},
		{name: "prompt needs text", spec: base(TriggerAction{Type: ActionPromptSession, SessionID: "s1", Prompt: "  "}), owner: OwnerUser, wantErr: "non-empty prompt"},
		{name: "run_script needs absolute repo", spec: base(TriggerAction{Type: ActionRunScript, Repo: "repo", Script: "x.ts"}), owner: OwnerUser, wantErr: "absolute repo"},
		{name: "notify title length", spec: base(TriggerAction{Type: ActionNotify, Title: strings.Repeat("x", 81)}), owner: OwnerUser, wantErr: "title"},
		{name: "unknown action", spec: base(TriggerAction{Type: "email"}), owner: OwnerUser, wantErr: "unknown action"},
		{name: "debounce range", spec: TriggerSpec{Name: "x", Match: Match{Kind: KindTurnEnded}, Action: TriggerAction{Type: ActionNotify, Title: "t"}, DebounceSec: ptr(3601)}, owner: OwnerUser, wantErr: "debounceSec"},
		{name: "budget range", spec: TriggerSpec{Name: "x", Match: Match{Kind: KindTurnEnded}, Action: TriggerAction{Type: ActionNotify, Title: "t"}, MaxPerHour: ptr(0)}, owner: OwnerUser, wantErr: "maxPerHour"},
		{name: "name required", spec: TriggerSpec{Match: Match{Kind: KindTurnEnded}, Action: TriggerAction{Type: ActionNotify, Title: "t"}}, owner: OwnerUser, wantErr: "name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.spec.normalize(tc.owner, tc.human)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || *got.DebounceSec != DefaultDebounceSec || *got.MaxPerHour != DefaultMaxPerHour {
				t.Fatalf("got %+v err=%v", got, err)
			}
		})
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"90m": 90 * time.Minute, "2d": 48 * time.Hour, "1d12h": 36 * time.Hour, "36h": 36 * time.Hour} {
		if got, err := parseDuration(in); err != nil || got != want {
			t.Fatalf("parseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "soon", "2 days"} {
		if _, err := parseDuration(in); err == nil {
			t.Fatalf("parseDuration(%q) accepted", in)
		}
	}
}

func TestCardTextKeepsTwoSentences(t *testing.T) {
	if got := cardText("One. Two! Three? Four.", 200); got != "One. Two!" {
		t.Fatalf("cardText = %q", got)
	}
	if got := cardText(strings.Repeat("a", 300), 200); len([]rune(got)) != 200 || !strings.HasSuffix(got, "…") {
		t.Fatalf("cardText did not clip: %d runes", len([]rune(got)))
	}
}
