package app

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/aiguy110/tandem/internal/messaging"
	"github.com/aiguy110/tandem/internal/telegram"
)

const telegramUsage = `usage: tandem telegram status
       tandem telegram connect PADDLER < TOKEN_FILE
       tandem telegram disconnect PADDLER
       tandem telegram invite PADDLER [PERSON]
       tandem telegram unlink PADDLER PERSON
       tandem telegram group-invite PADDLER
       tandem telegram group-unlink PADDLER CHAT_ID
       tandem telegram group-default PADDLER CHAT_ID on|off
       tandem telegram approvals PADDLER on|off

Connect reads a BotFather token from standard input, not from arguments.
An invite defaults to owner and can be redeemed once within 24 hours.
A group invite adds the bot to one group; a person linked to the bot must
open it. The group's default paddler gets main-chat messages that mention no
bot. Status shows each group's CHAT_ID.
Approvals sets whether permission requests and forms go to the owner's
Telegram chat; it starts on.`

func runTelegram(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, telegramUsage)
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(stdout, telegramUsage)
		return 0
	}
	req := telegram.AdminRequest{Action: args[0]}
	if len(args) > 1 {
		req.Slug = args[1]
	}
	group := strings.HasPrefix(req.Action, "group-")
	if len(args) > 2 && !group && req.Action != "approvals" {
		req.Person = args[2]
	}
	if len(args) > 2 && group {
		id, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			return usage()
		}
		req.ChatID = id
	}
	switch req.Action {
	case "group-invite":
		if len(args) != 2 || req.Slug == "" {
			return usage()
		}
		req.Action = "invite_group"
	case "group-unlink":
		if len(args) != 3 || req.Slug == "" {
			return usage()
		}
		req.Action = "unlink_group"
	case "group-default":
		if len(args) != 4 || req.Slug == "" || args[3] != "on" && args[3] != "off" {
			return usage()
		}
		req.Action, req.Default = "default_group", args[3] == "on"
	case "approvals":
		if len(args) != 3 || req.Slug == "" || args[2] != "on" && args[2] != "off" {
			return usage()
		}
		req.Approvals = args[2] == "on"
	case "status":
		if len(args) != 1 {
			return usage()
		}
	case "connect", "disconnect":
		if len(args) != 2 || req.Slug == "" {
			return usage()
		}
	case "invite":
		if len(args) < 2 || len(args) > 3 || req.Slug == "" {
			return usage()
		}
	case "unlink":
		if len(args) != 3 || req.Slug == "" || req.Person == "" {
			return usage()
		}
	default:
		return usage()
	}
	if req.Action == "connect" {
		if stdinIsTerminal() {
			fmt.Fprintln(stderr, "Pipe the BotFather token to stdin or connect in Paddler Details; an interactive terminal would echo the token.")
			return 2
		}
		s := bufio.NewScanner(stdin)
		s.Buffer(make([]byte, 256), 4096)
		if !s.Scan() || strings.TrimSpace(s.Text()) == "" {
			fmt.Fprintln(stderr, "telegram connect: expected a BotFather token on stdin")
			return 2
		}
		req.BotToken = strings.TrimSpace(s.Text())
	}
	var raw []byte
	var err error
	if req.Action == "status" {
		raw, err = callDaemon(http.MethodGet, telegram.Path, nil)
	} else {
		raw, err = callDaemon(http.MethodPost, telegram.Path, req)
	}
	var out telegram.AdminResult
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		fmt.Fprintf(stderr, "telegram %s: %v\n", args[0], err)
		return 1
	}
	switch req.Action {
	case "invite":
		if out.Invite == nil {
			fmt.Fprintln(stderr, "telegram invite: daemon did not return an invite")
			return 1
		}
		if req.Person == "" || req.Person == messaging.OwnerHandle {
			fmt.Fprintln(stderr, "This invite is for the owner: whoever opens it first is treated as you.")
		}
		fmt.Fprintln(stdout, out.Invite.Link)
	case "invite_group":
		if out.Invite == nil {
			fmt.Fprintln(stderr, "telegram group-invite: daemon did not return an invite")
			return 1
		}
		if out.Invite.Command != "" {
			fmt.Fprintf(stderr, "If the bot is already in the group, or does not confirm there, send this in the group instead:\n  %s\n", out.Invite.Command)
		}
		fmt.Fprintln(stdout, out.Invite.Link)
	case "unlink_group":
		fmt.Fprintf(stdout, "%s: group %d unlinked\n", req.Slug, req.ChatID)
	case "default_group":
		fmt.Fprintf(stdout, "%s: default for group %d is %s\n", req.Slug, req.ChatID, args[3])
	case "approvals":
		fmt.Fprintf(stdout, "%s: approvals in Telegram are %s\n", req.Slug, args[2])
	case "disconnect":
		fmt.Fprintf(stdout, "%s: Telegram disconnected\n", req.Slug)
	case "unlink":
		fmt.Fprintf(stdout, "%s: %s unlinked\n", req.Slug, req.Person)
	default:
		if len(out.Bots) == 0 {
			fmt.Fprintln(stdout, "No Telegram bots connected.")
		}
		for _, b := range out.Bots {
			fmt.Fprintf(stdout, "%s: @%s (topics: %t)\n", b.Paddler, b.Username, b.Topics)
			if !b.Approvals {
				fmt.Fprintln(stdout, "  approvals in Telegram: off")
			}
			for _, l := range b.Links {
				fmt.Fprintf(stdout, "  %s: %s\n", l.Person, l.TelegramName)
			}
			for _, g := range b.Groups {
				note := ""
				if g.Default {
					note = " (default)"
				}
				fmt.Fprintf(stdout, "  group %d: %s%s\n", g.ChatID, g.Title, note)
			}
			if d := b.GroupDashboard; d != nil {
				switch d.State {
				case "ready":
					fmt.Fprintf(stdout, "  dashboard in groups: %s\n", d.Link)
				case "setup":
					fmt.Fprintf(stdout, "  dashboard in groups: not set up; in BotFather, enable the bot's Mini App with %s\n", d.AppURL)
				default:
					fmt.Fprintln(stdout, "  dashboard in groups: could not ask Telegram")
				}
			}
		}
	}
	return 0
}
