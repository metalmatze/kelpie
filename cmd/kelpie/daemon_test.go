package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/metalmatze/kelpie/internal/bind"
	"github.com/metalmatze/kelpie/internal/config"
	"github.com/metalmatze/kelpie/internal/control"
	"github.com/metalmatze/kelpie/internal/core"
	"github.com/metalmatze/kelpie/internal/diff"
	"github.com/metalmatze/kelpie/internal/host"
	"github.com/metalmatze/kelpie/internal/host/external"
	"github.com/metalmatze/kelpie/internal/route"
	"github.com/metalmatze/kelpie/internal/schedule"
	"github.com/metalmatze/kelpie/internal/state"
)

// A list of current state, like DESIGN's prom-local-errors, can miss a
// subject for one poll; forgetting it would make its return silent.
func TestListSourceKeepsSnapshotsByDefault(t *testing.T) {
	d := &daemon{runners: map[string]*runner{}}
	if err := d.buildRunners([]config.Source{{Name: "errors", Adapter: "cli", Run: []string{"true"}, Map: "."}}, state.NewMemory()); err != nil {
		t.Fatal(err)
	}
	if d.runners["errors"].d.ForgetMissing {
		t.Fatal("a list source forgets without forget_missing")
	}
}

func TestForgetMissing(t *testing.T) {
	cfg, err := config.Parse(t.Context(), []byte(providers(t)))
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{runners: map[string]*runner{}}
	if err := d.buildRunners(cfg.Sources, state.NewMemory()); err != nil {
		t.Fatal(err)
	}
	for name, r := range d.runners {
		if want := name == "linear"; r.d.ForgetMissing != want {
			t.Errorf("%s: ForgetMissing %v, want %v", name, r.d.ForgetMissing, want)
		}
	}
	if _, ok := d.runners["linear"]; !ok {
		t.Error("no linear source from the provider")
	}

	for _, tc := range []struct {
		name string
		src  config.Source
		err  string
	}{
		{"for_each", config.Source{Adapter: "cli", ForEach: &config.ForEach{Subjects: "x:{id}"}, ForgetMissing: true}, "forget_missing is for a list source"},
		{"streaming", config.Source{Adapter: "cli-watch", ForgetMissing: true}, "forget_missing needs adapter cli"},
		{"page on for_each", config.Source{Adapter: "cli", ForEach: &config.ForEach{Subjects: "x:{id}"}, Page: 50}, "page is the page size of a list source"},
	} {
		tc.src.Name, tc.src.Run, tc.src.Map = tc.name, []string{"true"}, "."
		d := &daemon{runners: map[string]*runner{}}
		if err := d.buildRunners([]config.Source{tc.src}, state.NewMemory()); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.err)
		}
	}
}

// A watch loop polls once more after its last watch ended. That poll must not
// store a snapshot, or a later watch of the subject would diff against it and
// report what changed while nobody watched.
func TestWatchObserverIgnoresUnwatchedSubject(t *testing.T) {
	st := state.NewMemory()
	df, err := diff.New("github-release", nil, st)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{binder: bind.New(st, false)}
	sub := core.Subject("github-release:acme/api")
	observe := d.watchObserver(&runner{d: df}, sub)
	obs := []core.Observation{{Subject: sub, Fields: map[string]any{"latest": "2026-11-01T00:00:00Z"}}}

	observe(obs)
	if _, ok := st.Snapshot("github-release", sub); ok {
		t.Fatal("stored a snapshot of a subject nobody watches")
	}

	d.binder.Bind(core.Binding{Subject: sub, Workspace: "w1:p1", Via: "explicit"})
	observe(obs)
	if _, ok := st.Snapshot("github-release", sub); !ok {
		t.Fatal("did not store a snapshot of a watched subject")
	}
}

// Watching a subject again while the loop of its earlier watch still sleeps
// takes the baseline from the watch's own poll. Otherwise nothing would take
// it until that loop's next tick, an hour for releases, and a release
// published in between would be the silent baseline.
func TestRewatchTakesBaselineAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	page, polls := filepath.Join(dir, "page.json"), filepath.Join(dir, "polls")
	publish := func(latest string) {
		if err := os.WriteFile(page, []byte(`{"latest": "`+latest+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	publish("2026-11-01T00:00:00Z")

	st := state.NewMemory()
	d := &daemon{ctx: ctx, runners: map[string]*runner{}, badges: map[core.Subject]string{}, shown: map[string]string{}, binder: bind.New(st, false)}
	var err error
	if d.sched, err = schedule.New(filepath.Join(dir, "reminders.json"), 0, func(core.Reminder, time.Duration) {}); err != nil {
		t.Fatal(err)
	}
	src := config.Source{
		Name: "releases", Adapter: "cli", Every: config.Duration{Duration: time.Hour},
		ForEach:     &config.ForEach{Subjects: "rel:{id}"},
		Run:         []string{"sh", "-c", `cat "$0"; echo >> "$1"`, page, polls},
		Map:         "{fields: .}",
		Transitions: []config.Transition{{Field: "latest", Increased: true, Kind: "release.new"}},
	}
	if err := d.buildRunners([]config.Source{src}, st); err != nil {
		t.Fatal(err)
	}
	d.binder.SetWorkspaces("herdr", []host.Workspace{{Host: "herdr", ID: "w1:p1"}})
	req := control.WatchRequest{Subject: "rel:acme", Workspace: "w1:p1"}

	if _, err := d.Watch(ctx, req); err != nil {
		t.Fatal(err)
	}
	// The watch's poll, then the loop's first; after that the loop sleeps.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(polls); len(b) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the watch loop did not poll")
		}
	}
	time.Sleep(100 * time.Millisecond) // let that poll reach the observer
	if err := d.Unwatch(ctx, req); err != nil {
		t.Fatal(err)
	}

	publish("2026-11-10T00:00:00Z")
	if _, err := d.Watch(ctx, req); err != nil {
		t.Fatal(err)
	}
	snap, ok := st.Snapshot("releases", "rel:acme")
	if !ok || snap["latest"] != "2026-11-10T00:00:00Z" {
		t.Fatalf("baseline after re-watch: %v %v, want the release published before it", snap, ok)
	}
}

// An external host without local git paths works end to end: Watch binds the
// prefixed workspace, transitions deliver through the binary, and a Resync
// dropping that workspace unbinds only it without touching other hosts.
func TestExternalHostEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	wsFile := filepath.Join(dir, "workspaces.json")
	delivered := filepath.Join(dir, "delivered.txt")
	if err := os.WriteFile(wsFile, []byte(`[{"id":"s1","state":"idle"}]`), 0o644); err != nil {
		t.Fatal(err)
	}

	host.Register("exttest", false)
	h := external.New("exttest", []string{"sh", "-c", `
case "$1" in
  workspaces) cat "` + wsFile + `" ;;
  deliver)    [ "$2" = s1 ] && cat > "` + delivered + `" ;;
  *)          exit 1 ;;
esac`, "exttest"}, time.Hour, nil)

	st := state.NewMemory()
	b := bind.New(st, false)
	b.Await("exttest", "herdr")
	r := route.New(ctx, config.Delivery{
		Debounce:       config.Duration{Duration: 10 * time.Millisecond},
		UrgentDebounce: config.Duration{Duration: 10 * time.Millisecond},
		Retry:          config.Duration{Duration: 50 * time.Millisecond},
		Prefix:         "[kelpie]",
	}, route.NewRules(config.Rules{}, nil), b, []host.Host{h})

	d := &daemon{
		ctx:      ctx,
		binder:   b,
		router:   r,
		hosts:    []host.Host{h},
		runners:  map[string]*runner{},
		lastSeen: map[string]string{},
		badges:   map[core.Subject]string{},
		shown:    map[string]string{},
	}
	var err error
	if d.sched, err = schedule.New(filepath.Join(dir, "reminders.json"), 0, func(core.Reminder, time.Duration) {}); err != nil {
		t.Fatal(err)
	}

	d.refreshWorkspaces()
	b.SetWorkspaces("herdr", []host.Workspace{{Host: "herdr", ID: "w1:p1"}})
	b.Bind(core.Binding{Subject: "github:acme/api#7", Workspace: "exttest:s1", Via: "explicit"})
	b.Bind(core.Binding{Subject: "github:acme/api#8", Workspace: "w1:p1", Via: "explicit"})

	r.Route(core.Event{
		Subject: "github:acme/api#7",
		Kind:    "checks.failed",
		Summary: "1 failed: test",
		Urgent:  true,
		Fetch:   []string{"gh", "pr", "checks", "7", "-R", "acme/api"},
	})
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if body, err := os.ReadFile(delivered); err == nil && len(body) > 0 {
			if !strings.Contains(string(body), "github:acme/api#7 checks.failed: 1 failed: test") {
				t.Fatalf("unexpected delivery:\n%s", string(body))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("external host did not receive delivery")
		}
	}

	// Closing the external workspace unbinds only exttest:s1, leaving herdr's
	// watch intact.
	if err := os.WriteFile(wsFile, []byte(`[]`), 0o644); err != nil {
		t.Fatal(err)
	}
	d.refreshWorkspaces()
	if _, ok := b.Binding("github:acme/api#7", "exttest:s1"); ok {
		t.Fatal("closed external workspace kept its binding")
	}
	if _, ok := b.Binding("github:acme/api#8", "w1:p1"); !ok {
		t.Fatal("external host resync dropped herdr's binding")
	}
}

// When an enabled external host fails describe at daemon startup, the daemon
// still awaits it so incoming events keep its saved bindings and stay queued
// instead of being dropped. Stuck notifications fall back to another host
// without panicking.
func TestSkippedExternalHostKeepsBindings(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	notified := filepath.Join(dir, "notified.json")
	healthyScript := filepath.Join(dir, "healthy.sh")
	script := `#!/bin/sh
case "$1" in
  describe)   printf 'kelpie: 1\nname: healthyext\ncapabilities: [notify]\n' ;;
  workspaces) printf '[]\n' ;;
  notify)     cat > "` + notified + `.tmp" && mv "` + notified + `.tmp" "` + notified + `" ;;
  *)          exit 1 ;;
esac
`
	if err := os.WriteFile(healthyScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfgYAML := "hosts:\n" +
		"  herdr: {enabled: false}\n" +
		"  healthyext: {command: ['" + healthyScript + "']}\n" +
		"  brokenext: {command: [sh, -c, 'echo down >&2; exit 1']}\n" +
		"  disabledext: {enabled: false, command: ['true']}\n"
	cfg, err := config.Parse(ctx, []byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Skipped) != 1 || !strings.Contains(cfg.Skipped[0], "host brokenext skipped") {
		t.Fatalf("skipped = %v, want brokenext", cfg.Skipped)
	}

	st := state.NewMemory()
	d := &daemon{
		ctx:      ctx,
		binder:   bind.New(st, false),
		runners:  map[string]*runner{},
		lastSeen: map[string]string{},
		badges:   map[core.Subject]string{},
		shown:    map[string]string{},
	}
	if err := d.initHosts(cfg, false); err != nil {
		t.Fatal(err)
	}
	if !d.binder.Unlisted("brokenext:s1") {
		t.Fatal("skipped enabled external host is not awaited")
	}
	if d.binder.Unlisted("disabledext:s1") {
		t.Fatal("disabled external host should not be awaited")
	}

	d.binder.Bind(core.Binding{Subject: "github:acme/api#10", Workspace: "brokenext:s1", Via: "explicit"})
	d.binder.Bind(core.Binding{Subject: "github:acme/api#11", Workspace: "disabledext:s1", Via: "explicit"})
	// Another host resyncing must leave both registered external hosts alone.
	d.binder.SetWorkspaces("herdr", nil)
	if _, ok := d.binder.Binding("github:acme/api#10", "brokenext:s1"); !ok {
		t.Fatal("herdr resync dropped skipped external host binding")
	}

	d.router = route.New(ctx, config.Delivery{
		Debounce:       config.Duration{Duration: 10 * time.Millisecond},
		UrgentDebounce: config.Duration{Duration: 10 * time.Millisecond},
		Retry:          config.Duration{Duration: 25 * time.Millisecond},
		Notify:         config.Notify{Stuck: config.Duration{Duration: 20 * time.Millisecond}},
		Prefix:         "[kelpie]",
	}, route.NewRules(config.Rules{}, nil), d.binder, d.hosts)

	d.router.Route(core.Event{
		Subject: "github:acme/api#10",
		Kind:    "checks.failed",
		Summary: "1 failed: test",
		Urgent:  true,
	})
	// Wait until the stuck notification reaches healthyext, proving the batch
	// retried while unlisted and fallback notification handled the nil host.
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if body, err := os.ReadFile(notified); err == nil && len(body) > 0 {
			if !strings.Contains(string(body), "brokenext:s1") {
				t.Fatalf("unexpected fallback notification: %s", string(body))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stuck notification did not fall back to healthyext")
		}
	}
	if _, ok := d.binder.Binding("github:acme/api#10", "brokenext:s1"); !ok {
		t.Fatal("event dropped binding of skipped enabled external host")
	}
	if got := d.router.Queued()["brokenext:s1"]; got != 1 {
		t.Fatalf("queued for brokenext:s1 = %d, want 1", got)
	}

	// A disabled external host is not awaited, so an event ends its binding.
	d.router.Route(core.Event{Subject: "github:acme/api#11", Kind: "checks.failed", Summary: "1 failed", Urgent: true})
	if _, ok := d.binder.Binding("github:acme/api#11", "disabledext:s1"); ok {
		t.Fatal("disabled external host kept its binding after an event")
	}
}

// paneHost is a host whose workspaces nest, like Orca's agent panes in a
// worktree: "orca:pane:<key>@<worktree>" falls back to "orca:<worktree>".
type paneHost struct{ list []host.Workspace }

func (*paneHost) Name() string { return "orca" }
func (h *paneHost) Workspaces(context.Context) ([]host.Workspace, error) {
	return h.list, nil
}
func (*paneHost) Watch(ctx context.Context, _ host.Events) error { <-ctx.Done(); return ctx.Err() }
func (*paneHost) State(context.Context, host.Workspace) (host.AgentState, error) {
	return host.Idle, nil
}
func (*paneHost) Deliver(context.Context, host.Workspace, string) error { return nil }
func (*paneHost) Badge(context.Context, host.Workspace, host.Badge) error {
	return nil
}
func (*paneHost) Notify(context.Context, host.Notification) error { return errors.ErrUnsupported }
func (*paneHost) Fallback(id string) (string, bool) {
	rest, ok := strings.CutPrefix(id, "orca:pane:")
	if !ok {
		return "", false
	}
	_, wt, ok := strings.Cut(rest, "@")
	return "orca:" + wt, ok
}

const (
	paneWT   = "orca:r::/src"
	paneA    = "orca:pane:t1:leaf@r::/src"
	paneGone = "orca:pane:t9:leaf@r::/src"
)

func paneDaemon(t *testing.T) (*daemon, *paneHost) {
	t.Helper()
	ph := &paneHost{list: []host.Workspace{{Host: "orca", ID: paneWT, Path: "/src", Agent: true}, {Host: "orca", ID: paneA, Path: "/src"}}}
	return hostDaemon(t, ph, ph.list), ph
}

// hostDaemon is a daemon with one host, h, which lists list, and a source
// that watches rel:<id> subjects.
func hostDaemon(t *testing.T, h host.Host, list []host.Workspace) *daemon {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	dir := t.TempDir()
	page := filepath.Join(dir, "page.json")
	if err := os.WriteFile(page, []byte(`{"latest": "2026-11-01T00:00:00Z"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	st := state.NewMemory()
	d := &daemon{ctx: ctx, runners: map[string]*runner{}, lastSeen: map[string]string{}, badges: map[core.Subject]string{}, shown: map[string]string{}, binder: bind.New(st, false), hosts: []host.Host{h}}
	var err error
	if d.sched, err = schedule.New(filepath.Join(dir, "reminders.json"), 0, func(core.Reminder, time.Duration) {}); err != nil {
		t.Fatal(err)
	}
	src := config.Source{
		Name: "releases", Adapter: "cli", Every: config.Duration{Duration: time.Hour},
		ForEach:     &config.ForEach{Subjects: "rel:{id}"},
		Run:         []string{"cat", page},
		Map:         "{fields: .}",
		Transitions: []config.Transition{{Field: "latest", Increased: true, Kind: "release.new"}},
	}
	if err := d.buildRunners([]config.Source{src}, st); err != nil {
		t.Fatal(err)
	}
	d.Resync("orca", list)
	return d
}

func workspacesOf(d *daemon, s core.Subject) []string {
	var out []string
	for _, bd := range d.binder.Bindings(s) {
		out = append(out, bd.Workspace)
	}
	slices.Sort(out)
	return out
}

// A pane that is gone hands its watches and reminders to its worktree; with
// the worktree gone too they end, and another host's stay.
func TestResyncPaneFallback(t *testing.T) {
	d, ph := paneDaemon(t)
	d.binder.SetWorkspaces("herdr", []host.Workspace{{Host: "herdr", ID: "w1:p1"}})
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: paneA, Via: "explicit", Since: since})
	d.binder.Bind(core.Binding{Subject: "rel:other", Workspace: "w1:p1", Via: "explicit"})
	if _, err := d.sched.Add(core.Reminder{Workspace: paneA, Text: "look", Due: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}

	d.Resync("orca", ph.list[:1]) // the pane is gone, the worktree is not
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{paneWT}) {
		t.Fatalf("watch of the gone pane is on %v; want its worktree", got)
	}
	if bd, _ := d.binder.Binding("rel:acme", paneWT); !bd.Since.Equal(since) {
		t.Errorf("moved binding since %v; want %v", bd.Since, since)
	}
	if rs := d.sched.List(paneWT); len(rs) != 1 || len(d.sched.List(paneA)) != 0 {
		t.Errorf("reminders on the worktree = %v; want the pane's", rs)
	}

	d.Resync("orca", nil) // the worktree is gone too
	if got := workspacesOf(d, "rel:acme"); len(got) != 0 {
		t.Errorf("watch is on %v; want it ended", got)
	}
	if len(d.sched.List("")) != 0 {
		t.Errorf("reminders = %v; want them ended", d.sched.List(""))
	}
	if got := workspacesOf(d, "rel:other"); !slices.Equal(got, []string{"w1:p1"}) {
		t.Errorf("other host's watch is on %v; want it untouched", got)
	}
}

// A pane that is not in the worktree's watch list yet replaces the
// worktree's watch of the subject, so that one update is delivered once.
func TestWatchFromPaneTakesOverWorktree(t *testing.T) {
	d, _ := paneDaemon(t)
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: paneWT, Via: "branch", Since: since})

	resp, err := d.Watch(t.Context(), control.WatchRequest{Subject: "rel:acme", Workspace: paneA})
	if err != nil {
		t.Fatal(err)
	}
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{paneA}) {
		t.Errorf("watch is on %v; want the pane alone", got)
	}
	if bd, _ := d.binder.Binding("rel:acme", paneA); !bd.Since.Equal(since) {
		t.Errorf("binding since %v; want the worktree's %v", bd.Since, since)
	}
	if len(resp.Others) != 0 {
		t.Errorf("others = %v; the replaced worktree is not another watcher", resp.Others)
	}
}

// A watch from the worktree, like one typed in a shell tab, leaves a
// subject its pane watches to the pane, so that one update is delivered
// once; a subject no pane watches binds the worktree.
func TestWatchFromWorktreeDefersToPane(t *testing.T) {
	d, _ := paneDaemon(t)
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: paneA, Via: "explicit", Since: since})

	resp, err := d.Watch(t.Context(), control.WatchRequest{Subject: "rel:acme", Workspace: paneWT})
	if err != nil {
		t.Fatal(err)
	}
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{paneA}) {
		t.Errorf("watch is on %v; want the pane alone", got)
	}
	if resp.Workspace != paneA || len(resp.Others) != 0 {
		t.Errorf("response = %s, others %v; want the pane, which gets the updates, and no others", resp.Workspace, resp.Others)
	}
	if bd, _ := d.binder.Binding("rel:acme", paneA); !bd.Since.Equal(since) {
		t.Errorf("binding since %v; want the pane's %v", bd.Since, since)
	}

	if _, err := d.Watch(t.Context(), control.WatchRequest{Subject: "rel:other", Workspace: paneWT}); err != nil {
		t.Fatal(err)
	}
	if got := workspacesOf(d, "rel:other"); !slices.Equal(got, []string{paneWT}) {
		t.Errorf("watch is on %v; want the worktree", got)
	}
}

func TestUnwatchFromPaneEndsWorktreeBinding(t *testing.T) {
	d, _ := paneDaemon(t)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: paneWT, Via: "explicit", Since: time.Now()})
	req := control.WatchRequest{Subject: "rel:acme", Workspace: paneA}
	if err := d.Unwatch(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if got := workspacesOf(d, "rel:acme"); len(got) != 0 {
		t.Errorf("watch is on %v; want it ended", got)
	}
	if err := d.Unwatch(t.Context(), req); err == nil {
		t.Error("unwatch with nothing watching succeeded")
	}
}

// Unwatch from the worktree, like one typed in a shell tab, ends the watch
// of the one pane that holds it, the one watch from there named; with two
// panes holding it, it names them and ends neither.
func TestUnwatchFromWorktreeEndsPaneBinding(t *testing.T) {
	d, ph := paneDaemon(t)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: paneA, Via: "explicit", Since: time.Now()})
	req := control.WatchRequest{Subject: "rel:acme", Workspace: paneWT}
	if err := d.Unwatch(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if got := workspacesOf(d, "rel:acme"); len(got) != 0 {
		t.Errorf("watch is on %v; want it ended", got)
	}
	if err := d.Unwatch(t.Context(), req); err == nil {
		t.Error("unwatch with nothing watching succeeded")
	}

	const paneB = "orca:pane:t2:leaf@r::/src"
	ph.list = append(ph.list, host.Workspace{Host: "orca", ID: paneB, Path: "/src"})
	d.Resync("orca", ph.list)
	for _, p := range []string{paneA, paneB} {
		d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: p, Via: "explicit", Since: time.Now()})
	}
	err := d.Unwatch(t.Context(), req)
	if err == nil || !strings.Contains(err.Error(), paneA) || !strings.Contains(err.Error(), paneB) {
		t.Errorf("unwatch with two panes watching = %v; want an error naming both", err)
	}
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{paneA, paneB}) {
		t.Errorf("watch is on %v; want both panes kept", got)
	}
}

// A pane the host does not list, like an Orca terminal without a tab, takes
// the worktree it is in.
func TestWorkspaceUnlistedPaneUsesWorktree(t *testing.T) {
	d, _ := paneDaemon(t)
	ws, err := d.workspace(paneGone)
	if err != nil || ws.ID != paneWT {
		t.Errorf("workspace(%s) = %q, %v; want %s", paneGone, ws.ID, err, paneWT)
	}
	if _, err := d.workspace("orca:pane:t9:leaf@r::/nowhere"); err == nil {
		t.Error("a pane of an unlisted worktree resolved")
	}
	if _, err := d.workspace("orca:r::/nowhere"); err == nil {
		t.Error("an unlisted worktree resolved")
	}
}

// When a pane closes and a sibling pane of its worktree watches the same
// subject, the closed pane's watch ends instead of moving: the worktree
// would deliver every update a second time.
func TestResyncPaneFallbackSkipsWatchedSibling(t *testing.T) {
	d, ph := paneDaemon(t)
	sibling := host.Workspace{Host: "orca", ID: "orca:pane:t2:leaf@r::/src", Path: "/src"}
	ph.list = append(ph.list, sibling)
	d.Resync("orca", ph.list)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: paneA, Via: "explicit", Since: time.Now()})
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: sibling.ID, Via: "explicit", Since: time.Now()})
	d.binder.Bind(core.Binding{Subject: "rel:solo", Workspace: paneA, Via: "explicit", Since: time.Now()})

	d.Resync("orca", []host.Workspace{ph.list[0], sibling}) // paneA closed
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{sibling.ID}) {
		t.Errorf("shared watch is on %v; want the sibling alone", got)
	}
	if got := workspacesOf(d, "rel:solo"); !slices.Equal(got, []string{paneWT}) {
		t.Errorf("sole watch is on %v; want the worktree", got)
	}
}

// botHost groups an Orca bot and its chats, "orca:bot:<id>/chat:<s>", which
// fall back to the bot, "orca:bot:<id>".
type botHost struct{ paneHost }

func (*botHost) Fallback(id string) (string, bool) {
	bot, chat, ok := strings.Cut(id, "/chat:")
	return bot, ok && chat != ""
}

func (*botHost) Group(id string) (string, bool) {
	bot, _, _ := strings.Cut(id, "/chat:")
	return bot, strings.HasPrefix(bot, "orca:bot:")
}

const (
	bot   = "orca:bot:b1"
	chat1 = bot + "/chat:s1"
	chat2 = bot + "/chat:s2"
)

func botDaemon(t *testing.T) (*daemon, *botHost) {
	t.Helper()
	bh := &botHost{paneHost{list: []host.Workspace{{Host: "orca", ID: bot}, {Host: "orca", ID: chat1}, {Host: "orca", ID: chat2}}}}
	return hostDaemon(t, bh, bh.list), bh
}

// A bot holds one watch of a subject: a watch from another of its chats
// moves it there, keeping its start, instead of delivering twice.
func TestWatchFromBotChatTakesOverSibling(t *testing.T) {
	d, _ := botDaemon(t)
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: chat1, Via: "explicit", Since: since})

	resp, err := d.Watch(t.Context(), control.WatchRequest{Subject: "rel:acme", Workspace: chat2})
	if err != nil {
		t.Fatal(err)
	}
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{chat2}) {
		t.Errorf("watch is on %v; want the chat that asked last alone", got)
	}
	if bd, _ := d.binder.Binding("rel:acme", chat2); !bd.Since.Equal(since) {
		t.Errorf("binding since %v; want %v", bd.Since, since)
	}
	if len(resp.Others) != 0 {
		t.Errorf("others = %v; want none", resp.Others)
	}
}

// Any chat of a bot ends the bot's watch, wherever in the bot it is.
func TestUnwatchFromAnyBotChat(t *testing.T) {
	for _, holder := range []string{chat1, bot} {
		d, _ := botDaemon(t)
		d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: holder, Via: "explicit", Since: time.Now()})
		if err := d.Unwatch(t.Context(), control.WatchRequest{Subject: "rel:acme", Workspace: chat2}); err != nil {
			t.Fatalf("unwatch of %s's watch: %v", holder, err)
		}
		if got := workspacesOf(d, "rel:acme"); len(got) != 0 {
			t.Errorf("watch is on %v; want it ended", got)
		}
	}
}

// The watches and reminders of a closed chat move to its bot, which keeps
// them until the bot itself is gone.
func TestResyncBotChatFallback(t *testing.T) {
	d, bh := botDaemon(t)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: chat1, Via: "explicit", Since: time.Now()})
	if _, err := d.sched.Add(core.Reminder{Workspace: chat1, Text: "look", Due: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	d.Resync("orca", bh.list[:1]) // both chats closed
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{bot}) {
		t.Fatalf("watch of the closed chat is on %v; want its bot", got)
	}
	if rs := d.sched.List(bot); len(rs) != 1 {
		t.Errorf("reminders on the bot = %v; want the chat's", rs)
	}
	d.Resync("orca", nil) // the bot is removed
	if got := workspacesOf(d, "rel:acme"); len(got) != 0 {
		t.Errorf("watch is on %v; want it ended with the bot", got)
	}
	if rs := d.sched.List(""); len(rs) != 0 {
		t.Errorf("reminders = %v; want them ended with the bot", rs)
	}
}

// Status names the group of a bot's chats and of the bot, so kelpie
// reminders from any of them lists the bot's reminders; a pane has none.
func TestStatusGroups(t *testing.T) {
	d, _ := botDaemon(t)
	withRouter(d)
	st := d.Status(t.Context())
	for _, id := range []string{bot, chat1, chat2} {
		if st.Owner(id) != bot {
			t.Errorf("owner of %s = %s; want %s", id, st.Owner(id), bot)
		}
	}
	p, _ := paneDaemon(t)
	withRouter(p)
	if st := p.Status(t.Context()); st.Owner(paneA) != paneA {
		t.Errorf("owner of a pane = %s; want itself", st.Owner(paneA))
	}
}

// withRouter gives d a router whose batches wait an hour, so they stay
// queued for the test to look at.
func withRouter(d *daemon) {
	hour := config.Duration{Duration: time.Hour}
	d.router = route.New(d.ctx, config.Delivery{Debounce: hour, UrgentDebounce: hour, Retry: hour, Prefix: "[kelpie]"}, route.NewRules(config.Rules{}, nil), d.binder, d.hosts)
}

// An update waiting for a bot chat that closes, like a fired one-shot
// reminder that left nothing bound, moves to the bot; one waiting for a
// closed pane is dropped, as before, since a sibling may hold its copy.
func TestResyncMovesQueuedBatchOfBotChatOnly(t *testing.T) {
	d, bh := botDaemon(t)
	withRouter(d)
	d.router.Route(core.Event{Subject: "reminder:r1", Kind: "reminder.due", Workspace: chat1, Summary: "look"})
	d.Resync("orca", []host.Workspace{bh.list[0], bh.list[2]}) // chat1 closed
	if q := d.router.Queued(); q[bot] != 1 || q[chat1] != 0 {
		t.Errorf("queued = %v; want the batch under the bot", q)
	}

	p, ph := paneDaemon(t)
	withRouter(p)
	p.router.Route(core.Event{Subject: "reminder:r1", Kind: "reminder.due", Workspace: paneA, Summary: "look"})
	p.Resync("orca", ph.list[:1]) // the pane closed
	if q := p.router.Queued(); q[paneWT] != 0 {
		t.Errorf("queued = %v; want the pane's batch not moved to the worktree", q)
	}
}

// A watch from a chat takes over the bot's own watch of the subject, and
// one from the bot takes over a chat's: a bot holds one.
func TestWatchBotAndChatTakeOver(t *testing.T) {
	d, _ := botDaemon(t)
	d.binder.Bind(core.Binding{Subject: "rel:acme", Workspace: bot, Via: "explicit", Since: time.Now()})
	if _, err := d.Watch(t.Context(), control.WatchRequest{Subject: "rel:acme", Workspace: chat1}); err != nil {
		t.Fatal(err)
	}
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{chat1}) {
		t.Errorf("watch is on %v; want the chat", got)
	}
	if _, err := d.Watch(t.Context(), control.WatchRequest{Subject: "rel:acme", Workspace: bot}); err != nil {
		t.Fatal(err)
	}
	if got := workspacesOf(d, "rel:acme"); !slices.Equal(got, []string{bot}) {
		t.Errorf("watch is on %v; want the bot, which asked last", got)
	}
}
