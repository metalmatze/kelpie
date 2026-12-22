package orca

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/metalmatze/kelpie/internal/host"
)

// Orca bots: see the workspace IDs at the top of orca.go.

func botID(bot string) string { return botPrefix + bot }

func botChatID(bot, session string) string { return botPrefix + bot + chatSep + session }

// parseBot splits a bot workspace ID into the bot's id and the session of
// the chat, which is empty for the bot itself.
func parseBot(id string) (bot, session string, ok bool) {
	rest, ok := strings.CutPrefix(id, botPrefix)
	if !ok {
		return "", "", false
	}
	bot, session, _ = strings.Cut(rest, chatSep)
	return bot, session, bot != ""
}

// Bot is the workspace of the bot that workspace id is or is a chat of.
func Bot(id string) (string, bool) {
	bot, _, ok := parseBot(id)
	if !ok {
		return "", false
	}
	return botID(bot), true
}

// botChat is the workspace of chat session in the folder w of a local bot.
// A bot Orca does not list here, like one on a paired server, has none.
func (o *Orca) botChat(ctx context.Context, rows []worktree, w worktree, session string) (string, bool) {
	bots, err := o.bots(ctx)
	if err != nil {
		slog.Warn("orca bot chat: bot not found; using its folder", "bot", w.Bot, "err", err)
		return "", false
	}
	id, ok := botFolders(rows, local(bots))[w.WorktreeID]
	if !ok {
		return "", false
	}
	return botChatID(id, session), true
}

// bot is one of `orca bot list`. One on a paired computer has a server.
type bot struct {
	ID     string          `json:"id"`
	Name   string          `json:"name"`
	Server json.RawMessage `json:"server"`
}

// bots are every bot bot list names, local or on a paired server.
func (o *Orca) bots(ctx context.Context) ([]bot, error) {
	var resp struct {
		Bots []bot `json:"bots"`
	}
	if err := o.run(ctx, &resp, "bot", "list"); err != nil {
		return nil, err
	}
	return resp.Bots, nil
}

// local are the bots of this computer. Those on a paired server are left
// out: their chats are not here to deliver to.
func local(bots []bot) []bot {
	return slices.DeleteFunc(slices.Clone(bots), func(b bot) bool {
		return b.ID == "" || len(b.Server) > 0 && string(b.Server) != "null"
	})
}

// botFolders maps the folder workspace of each local bot to the bot's id.
func botFolders(rows []worktree, bots []bot) map[string]string {
	ids := map[string]string{}
	for _, b := range bots {
		ids[b.Name] = b.ID
	}
	folders := map[string]string{}
	for _, w := range rows {
		if id, ok := ids[w.homeBot()]; ok && w.homeBot() != "" {
			folders[w.WorktreeID] = id
		}
	}
	return folders
}

// botWorkspaces are every local bot and each of its open chats, the chats
// worktree ps lists in its folder, and the folders they stand for. A bot is
// listed as long as bot list names it, chats or not, so its watches end
// only when it is removed or moved to another computer. A failing bot list
// fails the poll, as listing no bots would end every bot's watches, unless
// Orca does not know the command (invalid_argument): one too old for bots
// works as before.
func (o *Orca) botWorkspaces(ctx context.Context, rows []worktree) ([]host.Workspace, map[string]string, error) {
	bots, err := o.bots(ctx)
	if err != nil && code(err) != "invalid_argument" {
		return nil, nil, err
	}
	// worktree ps showing a bot's folder while bot list names no bot at all,
	// here or on a paired server, is an Orca not done starting, or one that
	// stopped knowing bot list; either way listing no bots would end their
	// watches.
	if len(bots) == 0 && slices.ContainsFunc(rows, func(w worktree) bool { return w.homeBot() != "" }) {
		return nil, nil, cmp.Or(err, errors.New("orca bot list names no bot, but worktree ps shows a bot's folder"))
	}
	bots = local(bots)
	folders := botFolders(rows, bots)
	o.mu.Lock()
	o.folderBots = folders
	o.mu.Unlock()
	var out []host.Workspace
	for _, b := range bots {
		ws := host.Workspace{Host: o.Name(), ID: botID(b.ID)}
		var chats []host.Workspace
		for _, w := range rows {
			if folders[w.WorktreeID] != b.ID {
				continue
			}
			ws.Path = w.Path
			for _, a := range w.Agents {
				if s, ok := a.session(); ok {
					chats = append(chats, host.Workspace{Host: o.Name(), ID: botChatID(b.ID, s), Path: w.Path})
				}
			}
		}
		out = append(append(out, ws), chats...)
	}
	return out, folders, nil
}

// botState is the state of a bot's chat, or for the bot itself of its open
// Home Chat, and that chat's session. A bot whose Home Chat is closed has
// none, and is Unknown: Orca opens one for the next message.
func (o *Orca) botState(ctx context.Context, bot, session string) (host.AgentState, string, error) {
	if session == "" {
		var resp struct {
			Chats []struct {
				ID     string `json:"id"`
				Home   bool   `json:"home"`
				Closed bool   `json:"closed"`
			} `json:"chats"`
		}
		if err := o.run(ctx, &resp, "bot", "chats", "--bot", bot); err != nil {
			return host.Unknown, "", err
		}
		for _, c := range resp.Chats {
			if c.Home && !c.Closed {
				session = c.ID
			}
		}
		if session == "" {
			return host.Unknown, "", nil
		}
	}
	rows, err := o.list(ctx)
	if err != nil {
		return host.Unknown, "", err
	}
	for _, w := range rows {
		for _, a := range w.Agents {
			if s, ok := a.session(); ok && s == session {
				return a.state(), session, nil
			}
		}
	}
	return host.Unknown, session, nil
}

// Group makes a bot and its chats one group: the bot is one agent, whichever
// of its chats set a watch, so it holds one watch of a subject, and any of
// its chats can end it.
func (o *Orca) Group(id string) (string, bool) { return Bot(id) }

// botNote ends what kelpie sends a bot. Orca tells a bot to answer a
// handoff with orchestration reply, which kelpie, having no mailbox, cannot
// take: the reply fails with terminal_not_found.
const botNote = "\n\n(From kelpie, which reads no replies: act on this in this chat. Do not answer it with orca orchestration reply.)"

// deliverBot hands text to a bot's chat, or for the bot itself to its open
// Home Chat, or with none open to bot:<id>, for which Orca opens one. Orca
// frames a status to a bot as for its information only, to answer with
// silence, so kelpie sends a handoff, which the bot acts on. Like any chat,
// only an idle one gets it.
func (o *Orca) deliverBot(ctx context.Context, bot, session, text string) error {
	s, home, err := o.botState(ctx, bot, session)
	if err != nil {
		return err
	}
	switch {
	case s == host.Blocked:
		return host.ErrBlocked
	case s == host.Working:
		return host.ErrBusy
	case s == host.Unknown && session != "":
		// Closed: the next poll moves its watches to the bot.
		return fmt.Errorf("orca bot %s has no open chat %s", bot, session)
	}
	// To the chat whose state was checked: a Home Chat replaced since would
	// take bot:<id> while busy. A closed one fails the send, which is retried.
	to := "bot:" + bot
	if home != "" {
		to = "orca_session_id:" + home
	}
	return o.send(ctx, to, "handoff", text+botNote)
}

// botStates adds the states of bot b, whose folder is w, and of its chats.
// A bot is ready once all of its chats are: its Home Chat is not known
// without asking bot chats, and Deliver checks it anyway.
func botStates(now map[string]host.AgentState, b string, w worktree) {
	now[botID(b)] = w.state()
	for _, a := range w.Agents {
		if s, ok := a.session(); ok {
			now[botChatID(b, s)] = a.state()
		}
	}
}
