package bb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/metalmatze/kelpie/internal/host"
)

func fakeBB(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bb")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nset -eu\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestCaller(t *testing.T) {
	for _, id := range []string{"", "thr_abc123"} {
		t.Setenv("BB_THREAD_ID", id)
		got, ok := Caller()
		want := ""
		if id != "" {
			want = "bb:" + id
		}
		if got != want || ok != (id != "") {
			t.Fatalf("Caller() = %q, %v", got, ok)
		}
	}
}

func TestDeliver(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BB_TEST_DIR", dir)
	bin := fakeBB(t, `printf '%s\n' "$@" > "$BB_TEST_DIR/args"
cat > "$BB_TEST_DIR/stdin"
`)
	text := "line one\n`touch /no` $(echo unsafe) 'quoted'\n"
	for _, source := range []string{"config", "env", "path"} {
		t.Run(source, func(t *testing.T) {
			b := &BB{}
			t.Setenv("BB_CLI", "")
			switch source {
			case "config":
				b.Bin = bin
				t.Setenv("BB_CLI", "/does/not/exist")
			case "env":
				t.Setenv("BB_CLI", bin)
			case "path":
				t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			if err := b.Deliver(t.Context(), host.Workspace{ID: "bb:thr_abc123"}, text); err != nil {
				t.Fatal(err)
			}
			args, err := os.ReadFile(filepath.Join(dir, "args"))
			if err != nil || string(args) != "thread\ntell\nthr_abc123\n--mode\nqueue\n--message-file\n-\n" {
				t.Fatalf("args = %q, %v", args, err)
			}
			stdin, err := os.ReadFile(filepath.Join(dir, "stdin"))
			if err != nil || string(stdin) != text {
				t.Fatalf("stdin = %q, %v", stdin, err)
			}
		})
	}
}

func TestState(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		want           host.AgentState
		wantErr        bool
	}{
		{"active", `{"thread":{"id":"thr_a","status":"active"}}`, host.Working, false},
		{"running", `{"thread":{"id":"thr_a","status":"running"}}`, host.Working, false},
		{"idle", `{"thread":{"id":"thr_a","status":"idle"}}`, host.Idle, false},
		{"unknown", `{"thread":{"id":"thr_a","status":"other"}}`, host.Unknown, false},
		{"archived", `{"thread":{"id":"thr_a","status":"idle","archivedAt":123}}`, host.Unknown, true},
		{"deleted", `{"thread":{"id":"thr_a","status":"idle","deletedAt":123}}`, host.Unknown, true},
		{"missing", `{"thread":null}`, host.Unknown, true},
		{"empty", `{}`, host.Unknown, true},
		{"invalid", `not json`, host.Unknown, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := fakeBB(t, `[ "$*" = 'thread show thr_a --json' ] || exit 2
cat <<'JSON'
`+tc.response+"\nJSON\n")
			got, err := (&BB{Bin: bin}).State(t.Context(), host.Workspace{ID: "bb:thr_a"})
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("State() = %q, %v", got, err)
			}
		})
	}
}

func TestWorkspaces(t *testing.T) {
	bin := fakeBB(t, `[ "$*" = 'thread list --json --limit 200 --offset 0' ] || exit 2
printf '%s' '[{"id":"thr_a","status":"active","archivedAt":null,"deletedAt":null},{"id":"thr_b","status":"idle"},{"id":"thr_archived","archivedAt":123},{"id":"thr_deleted","deletedAt":123},{}]'
`)
	b := &BB{Bin: bin}
	got, err := b.Workspaces(t.Context())
	want := []host.Workspace{{Host: "bb", ID: "bb:thr_a", Agent: true}, {Host: "bb", ID: "bb:thr_b", Agent: true}}
	if err != nil || !slices.EqualFunc(got, want, func(a, b host.Workspace) bool {
		return a.Host == b.Host && a.ID == b.ID && a.Agent == b.Agent
	}) {
		t.Fatalf("Workspaces() = %+v, %v", got, err)
	}
	if b.Name() != "bb" || host.HostOf("bb:thr_a") != "bb" || !host.ReportsAgent("bb") {
		t.Fatal("bb is not registered as an agent host")
	}
}

func TestWorkspacesPagination(t *testing.T) {
	var rows []string
	for i := range 200 {
		rows = append(rows, fmt.Sprintf(`{"id":"thr_%d"}`, i))
	}
	bin := fakeBB(t, `case "$*" in
  'thread list --json --limit 200 --offset 0') printf '%s' '`+"["+strings.Join(rows, ",")+"]"+`' ;;
  'thread list --json --limit 200 --offset 200') printf '%s' '[{"id":"thr_last"}]' ;;
  *) exit 2 ;;
esac
`)
	got, err := (&BB{Bin: bin}).Workspaces(t.Context())
	if err != nil || len(got) != 201 || got[200].ID != "bb:thr_last" {
		t.Fatalf("Workspaces() has %d rows, %v", len(got), err)
	}
}

func TestCommandErrors(t *testing.T) {
	for _, script := range []string{"echo unavailable >&2; exit 3", `printf '%s' '{"ok":false,"error":{"code":"thread_not_found","message":"HTTP 404: Thread not found"}}'; exit 1`} {
		b := &BB{Bin: fakeBB(t, script)}
		if _, err := b.Workspaces(t.Context()); err == nil {
			t.Fatal("Workspaces accepted a failed command")
		}
		if state, err := b.State(t.Context(), host.Workspace{ID: "bb:thr_a"}); err == nil || state != host.Unknown {
			t.Fatalf("State() = %q, %v", state, err)
		}
		if err := b.Deliver(t.Context(), host.Workspace{ID: "bb:thr_a"}, "hello"); err == nil {
			t.Fatal("Deliver accepted a failed command")
		}
	}
	b := &BB{Bin: fakeBB(t, "echo 'not json'")}
	if _, err := b.Workspaces(t.Context()); err == nil {
		t.Fatal("Workspaces accepted invalid JSON")
	}
}

type events struct {
	lists  [][]host.Workspace
	cancel context.CancelFunc
}

func (e *events) Resync(_ string, list []host.Workspace) {
	e.lists = append(e.lists, list)
	if len(e.lists) == 2 {
		e.cancel()
	}
}
func (*events) Upsert(host.Workspace)               {}
func (*events) Remove(string, string)               {}
func (*events) Move(string, string, host.Workspace) {}
func (*events) AgentReady(string, string)           {}

func TestWatchCleanup(t *testing.T) {
	for _, remaining := range []string{`[]`, `[{"id":"thr_a","archivedAt":123}]`, `[{"id":"thr_a","deletedAt":123}]`} {
		t.Run(remaining, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "polled")
			t.Setenv("BB_TEST_MARKER", marker)
			bin := fakeBB(t, `if [ -e "$BB_TEST_MARKER" ]; then
  printf '%s' '`+remaining+`'
else
  touch "$BB_TEST_MARKER"
  printf '%s' '[{"id":"thr_a","status":"idle"}]'
fi
`)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ev := &events{cancel: cancel}
			b := &BB{Bin: bin, Poll: time.Millisecond}
			if err := b.Watch(ctx, ev); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if len(ev.lists) != 2 || len(ev.lists[0]) != 1 || len(ev.lists[1]) != 0 {
				t.Fatalf("resyncs = %+v", ev.lists)
			}
		})
	}
}

func TestWatchKeepsWorkspacesOnError(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "polls")
	t.Setenv("BB_TEST_COUNTER", counter)
	bin := fakeBB(t, `n=0
[ ! -f "$BB_TEST_COUNTER" ] || n=$(cat "$BB_TEST_COUNTER")
n=$((n + 1))
printf '%s' "$n" > "$BB_TEST_COUNTER"
case "$n" in
  1) printf '%s' '[{"id":"thr_a"}]' ;;
  2) echo unavailable >&2; exit 1 ;;
  *) printf '%s' '[]' ;;
esac
`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ev := &events{cancel: cancel}
	if err := (&BB{Bin: bin, Poll: time.Millisecond}).Watch(ctx, ev); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	count, err := os.ReadFile(counter)
	if err != nil || string(count) != "3" || len(ev.lists) != 2 || len(ev.lists[0]) != 1 || len(ev.lists[1]) != 0 {
		t.Fatalf("polls = %q, %v; resyncs = %+v", count, err, ev.lists)
	}
}
