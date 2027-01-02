package app

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/daemon"
	"github.com/aiguy110/tandem/internal/invites"
)

const minionHomeUsage = `usage: tandem minion create --session ID --models PROVIDER/MODEL[,PROVIDER/MODEL...] [--lifetime 24h] [--no-confirm]
       tandem minion list
       tandem minion approve ID
       tandem minion dismiss ID`

func runMinionHome(args []string, stdout, stderr io.Writer) int {
	method := http.MethodPost
	var body any
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("tandem minion create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		session := fs.String("session", "", "ID of the open local session")
		models := fs.String("models", "", "comma-separated gateway model IDs")
		lifetime := fs.Duration("lifetime", 24*time.Hour, "lifetime from issuance (1m to 720h)")
		withoutConfirmation := fs.Bool("no-confirm", false, "let the first redeemer join without approval")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *session == "" || *models == "" {
			fmt.Fprintln(stderr, minionHomeUsage)
			return 2
		}
		allowed := strings.Split(*models, ",")
		for i := range allowed {
			allowed[i] = strings.TrimSpace(allowed[i])
		}
		body = map[string]any{"action": "create", "session": *session, "models": allowed, "lifetime": lifetime.String(), "confirm": !*withoutConfirmation}
	case "list":
		if len(args) != 1 {
			fmt.Fprintln(stderr, minionHomeUsage)
			return 2
		}
		method = http.MethodGet
	case "approve", "dismiss":
		if len(args) != 2 {
			fmt.Fprintln(stderr, minionHomeUsage)
			return 2
		}
		body = map[string]any{"action": args[0], "id": args[1]}
	default:
		fmt.Fprintln(stderr, minionHomeUsage)
		return 2
	}
	raw, err := callDaemonWithTimeout(method, daemon.MinionAdminPath, body, 90*time.Second)
	if err == nil {
		switch args[0] {
		case "create":
			var found struct {
				Phrase string `json:"phrase"`
				invites.MinionInfo
			}
			if err = json.Unmarshal(raw, &found); err == nil {
				fmt.Fprintf(stdout, "Minion: %s\nHome key: %s\nPhrase (valid until %s): %s\n", found.ID, found.HomeKey,
					time.UnixMilli(found.RedeemBy).Format(time.RFC3339), found.Phrase)
				if !found.Confirm {
					fmt.Fprintln(stderr, "Anyone with this phrase can claim the minion and use its allowed models without approval. Share it privately.")
				}
			}
		case "list":
			var rows []invites.MinionInfo
			if err = json.Unmarshal(raw, &rows); err == nil {
				if len(rows) == 0 {
					fmt.Fprintln(stdout, "no minions")
				}
				for _, row := range rows {
					fmt.Fprintf(stdout, "%s\t%s\tsession=%s\t%s@%s\tkey=%s\tends=%s\n", row.ID, row.State, row.Session,
						row.User, row.HostName, row.Key, time.UnixMilli(row.Deadline).Format(time.RFC3339))
				}
			}
		case "approve":
			fmt.Fprintf(stdout, "Approved minion %s\n", args[1])
		case "dismiss":
			fmt.Fprintf(stdout, "Dismissed minion %s\n", args[1])
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "tandem minion %s: %v\n", args[0], err)
		return 1
	}
	return 0
}
