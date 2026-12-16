package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/metalmatze/kelpie/internal/config"
	"github.com/metalmatze/kelpie/internal/core"
	"github.com/metalmatze/kelpie/internal/diff"
	"github.com/metalmatze/kelpie/internal/route"
	"github.com/metalmatze/kelpie/internal/state"
)

func jiraConfig(t *testing.T) *config.Config {
	t.Helper()
	path, err := filepath.Abs("../../cmd/kelpie-jira/describe.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(t.Context(), []byte(`providers: {jira: {command: [sh, -c, "cat '`+path+`'"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Skipped) > 0 || len(cfg.Warnings) > 0 {
		t.Fatalf("skipped %v, warnings %v", cfg.Skipped, cfg.Warnings)
	}
	return cfg
}

func TestJiraProvider(t *testing.T) {
	cfg := jiraConfig(t)
	for _, name := range []string{"jira", "jira-issue"} {
		src, ok := cfg.Source(name)
		if !ok || cfg.From[name] != "jira" {
			t.Fatalf("%s: %v, from %q", name, ok, cfg.From[name])
		}
		if src.Auth != nil {
			t.Errorf("%s: unexpected auth %+v", name, src.Auth)
		}
	}
	d, ok := cfg.Provider("jira")
	if !ok {
		t.Fatal("jira provider not loaded")
	}
	if !slices.Equal(d.Me, []string{"me"}) {
		t.Errorf("me = %v, want [me]", d.Me)
	}
	if !d.Claims("https://acme.atlassian.net/browse/PROJ-123") ||
		!d.Claims("https://acme.atlassian.net/jira/software/c/projects/PROJ/issues/PROJ-123") ||
		!d.Claims("https://acme.atlassian.net/jira/software/c/projects/PROJ/boards/1?selectedIssue=PROJ-123") ||
		!d.Claims("PROJ-123") ||
		!d.Claims("jira:PROJ-123") ||
		d.Claims("https://linear.app/acme/issue/PROJ-123") ||
		d.Claims("acme/api") {
		t.Error("targets")
	}
	if len(d.Branches) != 1 {
		t.Fatalf("branches = %v, want 1", d.Branches)
	}
	bp, err := core.NewBranchPattern(d.Branches[0].Subject, d.Branches[0].Branch)
	if err != nil {
		t.Fatal(err)
	}
	for branch, want := range map[string]bool{
		"proj-123-fix-auth":  true,
		"user/PROJ-123":      true,
		"feat/proj-123/test": true,
		"proj-1234":          false,
		"xproj-123":          false,
		"feat/MY_PROJ-123":   false,
		"main":               false,
	} {
		applies, names := bp.Match("jira:PROJ-123", branch)
		if !applies || names != want {
			t.Errorf("branch %q: applies=%v names=%v, want true/%v", branch, applies, names, want)
		}
	}
	if applies, names := bp.Match("jira:MY_PROJ-123", "feat/MY_PROJ-123"); !applies || !names {
		t.Errorf("underscore project key branch did not match: applies=%v names=%v", applies, names)
	}

	plain, err := config.Parse(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.Source("jira"); ok {
		t.Error("jira without its provider")
	}
}

func TestJiraIssueSource(t *testing.T) {
	cfg := jiraConfig(t)
	src, _ := cfg.Source("jira-issue")
	m, err := diff.NewMapper(src.Map, src.Slurp)
	if err != nil {
		t.Fatal(err)
	}
	d, err := diff.New(src.Name, src.Transitions, state.NewMemory())
	if err != nil {
		t.Fatal(err)
	}
	badgeExpr, err := diff.NewExpr(src.Badge)
	if err != nil {
		t.Fatal(err)
	}
	refuseExpr, err := diff.NewExpr(src.Refuse)
	if err != nil {
		t.Fatal(err)
	}
	rules := route.NewRules(cfg.Rules, []string{"me@example.com"})
	parent := &core.Observation{Subject: "jira:PROJ-42", Fields: map[string]any{"id": "PROJ-42"}}

	poll := func(file string) ([]core.Observation, []core.Event) {
		t.Helper()
		raw, err := os.ReadFile("../../testdata/jira-issue/" + file)
		if err != nil {
			t.Fatal(err)
		}
		obs, err := m.Map(raw, parent)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if len(obs) != 1 {
			t.Fatalf("%s: got %d observations, want 1", file, len(obs))
		}
		evs := d.Observe(obs)
		for _, ev := range evs {
			for _, forbidden := range []string{"INJECT_", "atl-paas.net"} {
				if strings.Contains(ev.Summary, forbidden) ||
					strings.Contains(ev.URL, forbidden) ||
					strings.Contains(ev.Actor, forbidden) ||
					strings.Contains(strings.Join(ev.Fetch, " "), forbidden) {
					t.Fatalf("%s: %s leaked %q in %+v", file, ev.Kind, forbidden, ev)
				}
			}
		}
		return obs, evs
	}

	evalStr := func(expr *diff.Expr, fields map[string]any) string {
		t.Helper()
		v, err := expr.Eval(fields, nil)
		if err != nil {
			t.Fatal(err)
		}
		s, _ := v.(string)
		return s
	}

	obs, evs := poll("1.json")
	if len(evs) != 0 {
		t.Fatalf("baseline fired %+v", evs)
	}
	if got := evalStr(badgeExpr, obs[0].Fields); got != "PROJ-42 In Progress ⛔2" {
		t.Errorf("baseline badge = %q", got)
	}
	if got := evalStr(refuseExpr, obs[0].Fields); got != "" {
		t.Errorf("baseline refuse = %q, want empty", got)
	}

	obs, evs = poll("2.json")
	if got := evalStr(badgeExpr, obs[0].Fields); got != "PROJ-42 In Review ⛔1" {
		t.Errorf("2.json badge = %q", got)
	}
	gotByKind := map[string]core.Event{}
	for _, ev := range evs {
		gotByKind[ev.Kind] = ev
	}
	if len(gotByKind) != 4 {
		t.Fatalf("2.json events = %+v, want 4", evs)
	}
	if gotByKind["status.changed"].Summary != "In Progress → In Review" {
		t.Errorf("status.changed = %q", gotByKind["status.changed"].Summary)
	}
	if gotByKind["assignee.changed"].Summary != "assigned to Bob Jones" {
		t.Errorf("assignee.changed = %q", gotByKind["assignee.changed"].Summary)
	}
	if ev := gotByKind["comment.added"]; ev.Actor != "carol@example.com" || ev.Summary != "1 new by Carol Lee" ||
		!slices.Equal(ev.Fetch, []string{"acli", "jira", "workitem", "comment", "list", "--key", "PROJ-42", "--order", "-created", "--limit", "10"}) {
		t.Errorf("comment.added = %+v", ev)
	}
	if _, drop := rules.Drop(gotByKind["comment.added"]); drop {
		t.Error("carol's comment dropped")
	}
	if gotByKind["blocker.done"].Summary != "blocker PROJ-10 is Closed; 1 still open" {
		t.Errorf("blocker.done = %q", gotByKind["blocker.done"].Summary)
	}

	_, evs = poll("3.json")
	if len(evs) != 1 || evs[0].Kind != "comment.added" || evs[0].Actor != "me@example.com" {
		t.Fatalf("3.json events = %+v", evs)
	}
	if reason, drop := rules.Drop(evs[0]); !drop || reason != "ignored actor" {
		t.Errorf("self comment not dropped: drop=%v reason=%q", drop, reason)
	}

	obs, evs = poll("4.json")
	if got := evalStr(badgeExpr, obs[0].Fields); got != "PROJ-42 In Review" {
		t.Errorf("4.json badge = %q", got)
	}
	gotByKind = map[string]core.Event{}
	for _, ev := range evs {
		gotByKind[ev.Kind] = ev
	}
	if ev := gotByKind["comment.added"]; ev.Actor != "Jira Automation[bot]" {
		t.Errorf("bot comment actor = %q", ev.Actor)
	} else if _, drop := rules.Drop(ev); !drop {
		t.Error("bot comment not dropped")
	}
	if gotByKind["blocker.done"].Summary != "blocker PROJ-11 is Done; no open blockers left" {
		t.Errorf("4.json blocker.done = %q", gotByKind["blocker.done"].Summary)
	}

	obs, evs = poll("5.json")
	if len(evs) != 1 || evs[0].Kind != "state.done" || !evs[0].Terminal || !evs[0].Urgent || evs[0].Summary != "Released (Fixed); kelpie stops watching" {
		t.Fatalf("5.json events = %+v", evs)
	}
	if got := evalStr(refuseExpr, obs[0].Fields); got != "PROJ-42 is already Released" {
		t.Errorf("5.json refuse = %q", got)
	}

	_, evs = poll("6.json")
	if len(evs) != 1 || evs[0].Kind != "state.reopened" || evs[0].Summary != "reopened: Released → In Review" {
		t.Fatalf("6.json same-status reopen = %+v", evs)
	}

	_, evs = poll("7.json")
	if len(evs) != 1 || evs[0].Kind != "state.done" || evs[0].Summary != "Won't Fix; kelpie stops watching" {
		t.Fatalf("7.json events = %+v", evs)
	}

	_, evs = poll("8.json")
	var kinds []string
	gotByKind = map[string]core.Event{}
	for _, ev := range evs {
		kinds = append(kinds, ev.Kind)
		gotByKind[ev.Kind] = ev
	}
	slices.Sort(kinds)
	if !slices.Equal(kinds, []string{"assignee.changed", "state.reopened", "status.changed"}) {
		t.Fatalf("8.json different-status reopen kinds = %v", kinds)
	}
	if gotByKind["state.reopened"].Summary != "reopened: Won't Fix → To Do" {
		t.Errorf("8.json reopened = %q", gotByKind["state.reopened"].Summary)
	}
	if gotByKind["assignee.changed"].Summary != "unassigned" {
		t.Errorf("8.json assignee = %q", gotByKind["assignee.changed"].Summary)
	}
}

func TestJiraAssignedReopen(t *testing.T) {
	src, _ := jiraConfig(t).Source("jira")
	m, err := diff.NewMapper(src.Map, src.Slurp)
	if err != nil {
		t.Fatal(err)
	}
	d, err := diff.New(src.Name, src.Transitions, state.NewMemory())
	if err != nil {
		t.Fatal(err)
	}
	d.ForgetMissing, d.Page = src.ForgetMissing, src.Page

	for _, step := range []struct {
		file string
		want []string
	}{
		{"1.json", nil},
		{"2.json", []string{"state.done"}},
		{"3.json", nil},
		{"4.json", []string{"state.reopened"}},
		{"5.json", []string{"state.done"}},
		{"6.json", nil},
		{"7.json", []string{"state.reopened", "status.changed"}},
	} {
		raw, err := os.ReadFile("../../testdata/jira/" + step.file)
		if err != nil {
			t.Fatal(err)
		}
		obs, err := m.Map(raw, nil)
		if err != nil {
			t.Fatalf("%s: %v", step.file, err)
		}
		var kinds []string
		for _, ev := range d.Observe(obs) {
			kinds = append(kinds, ev.Kind)
		}
		slices.Sort(kinds)
		if !slices.Equal(kinds, step.want) {
			t.Errorf("%s: fired %v, want %v", step.file, kinds, step.want)
		}
	}
}

func TestJiraIssueTimezonesAndMove(t *testing.T) {
	src, _ := jiraConfig(t).Source("jira-issue")
	m, err := diff.NewMapper(src.Map, src.Slurp)
	if err != nil {
		t.Fatal(err)
	}
	d, err := diff.New(src.Name, src.Transitions, state.NewMemory())
	if err != nil {
		t.Fatal(err)
	}
	badgeExpr, err := diff.NewExpr(src.Badge)
	if err != nil {
		t.Fatal(err)
	}
	parent := &core.Observation{Subject: "jira:PROJ-42", Fields: map[string]any{"id": "PROJ-42"}}

	edtPoll := []byte(`{
		"key": "PROJ-42",
		"fields": {
			"status": {"name": "In Progress", "statusCategory": {"key": "indeterminate"}},
			"comment": {"comments": [
				{"created": "2026-11-01T01:30:00.123-0400", "author": {"accountType": "atlassian", "displayName": "Alice", "emailAddress": "alice@example.com"}}
			]}
		}
	}`)
	obs, err := m.Map(edtPoll, parent)
	if err != nil {
		t.Fatal(err)
	}
	if obs[0].Fields["comment_at"] != "2026-11-01T05:30:00.123Z" {
		t.Fatalf("comment_at = %v, want UTC", obs[0].Fields["comment_at"])
	}
	if evs := d.Observe(obs); len(evs) != 0 {
		t.Fatalf("baseline fired %+v", evs)
	}

	estMovedPoll := []byte(`{
		"key": "NEW-7",
		"fields": {
			"status": {"name": "In Progress", "statusCategory": {"key": "indeterminate"}},
			"comment": {"comments": [
				{"created": "2026-11-01T01:30:00.123-0400", "author": {"accountType": "atlassian", "displayName": "Alice", "emailAddress": "alice@example.com"}},
				{"created": "2026-11-01T01:15:00.456-0500", "author": {"accountType": "atlassian", "displayName": "Bob", "emailAddress": "bob@example.com"}}
			]}
		}
	}`)
	obs, err = m.Map(estMovedPoll, parent)
	if err != nil {
		t.Fatal(err)
	}
	if obs[0].Subject != "jira:PROJ-42" {
		t.Errorf("moved issue subject = %q, want jira:PROJ-42", obs[0].Subject)
	}
	if !slices.Equal(obs[0].Fetch, []string{"acli", "jira", "workitem", "view", "NEW-7"}) {
		t.Errorf("moved issue fetch = %v", obs[0].Fetch)
	}
	if v, err := badgeExpr.Eval(obs[0].Fields, nil); err != nil || v != "NEW-7 In Progress" {
		t.Errorf("moved issue badge = %v, %v", v, err)
	}
	evs := d.Observe(obs)
	if len(evs) != 1 || evs[0].Kind != "comment.added" || evs[0].Actor != "bob@example.com" || evs[0].Summary != "1 new by Bob" {
		t.Fatalf("DST comment events = %+v", evs)
	}
	if !slices.Equal(evs[0].Fetch, []string{"acli", "jira", "workitem", "comment", "list", "--key", "NEW-7", "--order", "-created", "--limit", "10"}) {
		t.Errorf("moved comment fetch = %v", evs[0].Fetch)
	}
}
