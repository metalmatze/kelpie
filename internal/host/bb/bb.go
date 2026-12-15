// Package bb is the BB host, built on the bb CLI.
package bb

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/metalmatze/kelpie/internal/host"
)

type BB struct {
	Bin  string
	Poll time.Duration
}

func (b *BB) Name() string { return "bb" }

func Caller() (string, bool) {
	if id := os.Getenv("BB_THREAD_ID"); id != "" {
		return "bb:" + id, true
	}
	return "", false
}

type thread struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	ArchivedAt *int64 `json:"archivedAt"`
	DeletedAt  *int64 `json:"deletedAt"`
}

func (t thread) live() bool {
	return t.ID != "" && t.ArchivedAt == nil && t.DeletedAt == nil
}

func (b *BB) Workspaces(ctx context.Context) ([]host.Workspace, error) {
	var out []host.Workspace
	for offset := 0; ; offset += 200 {
		data, err := b.run(ctx, "", "thread", "list", "--json", "--limit", "200", "--offset", strconv.Itoa(offset))
		if err != nil {
			return nil, err
		}
		var rows []thread
		if err := json.Unmarshal(data, &rows); err != nil {
			return nil, fmt.Errorf("bb thread list: %w", err)
		}
		for _, t := range rows {
			if t.live() {
				out = append(out, host.Workspace{Host: "bb", ID: "bb:" + t.ID, Agent: true})
			}
		}
		if len(rows) < 200 {
			return out, nil
		}
	}
}

func (b *BB) Watch(ctx context.Context, ev host.Events) error {
	poll := b.Poll
	if poll <= 0 {
		poll = 15 * time.Second
	}
	for {
		list, err := b.Workspaces(ctx)
		if err != nil {
			slog.Warn("bb unavailable; its workspaces keep their watches until it is back", "err", err, "every", poll)
		} else {
			ev.Resync(b.Name(), list)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (b *BB) State(ctx context.Context, ws host.Workspace) (host.AgentState, error) {
	data, err := b.run(ctx, "", "thread", "show", strings.TrimPrefix(ws.ID, "bb:"), "--json")
	if err != nil {
		return host.Unknown, err
	}
	var resp struct {
		Thread thread `json:"thread"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return host.Unknown, fmt.Errorf("bb thread show: %w", err)
	}
	if !resp.Thread.live() {
		return host.Unknown, fmt.Errorf("bb thread %s is gone", ws.ID)
	}
	switch resp.Thread.Status {
	case "active", "running":
		return host.Working, nil
	case "idle":
		return host.Idle, nil
	default:
		return host.Unknown, nil
	}
}

func (b *BB) Deliver(ctx context.Context, ws host.Workspace, text string) error {
	_, err := b.run(ctx, text, "thread", "tell", strings.TrimPrefix(ws.ID, "bb:"), "--mode", "queue", "--message-file", "-")
	return err
}

func (b *BB) Badge(context.Context, host.Workspace, host.Badge) error { return nil }

func (b *BB) Notify(context.Context, host.Notification) error { return errors.ErrUnsupported }

func (b *BB) run(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cmp.Or(b.Bin, os.Getenv("BB_CLI"), "bb"), args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("bb %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
