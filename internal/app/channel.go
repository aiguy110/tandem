package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/messaging"
)

const channelUsage = `usage: tandem channel list
       tandem channel add NAME [--user HANDLE] [--to PADDLER]...
       tandem channel revoke NAME

A channel acts for one person (--user, default "owner") and may message only
the paddlers named by --to (default broker). A person other than the owner
must be added first (tandem person add) and granted each paddler. add prints
the channel's token once.`

const personUsage = `usage: tandem person list
       tandem person add HANDLE [--name NAME] [--paddler PADDLER]...
       tandem person grant HANDLE PADDLER...
       tandem person revoke HANDLE PADDLER
       tandem person remove HANDLE

A person other than the owner may message, through a channel, only the
paddlers they are granted. add and grant keep existing grants; remove also
revokes every channel acting for the person.`

// runPerson manages people and their paddler grants on the running daemon.
func runPerson(args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, personUsage)
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	type addRequest struct {
		Handle   string   `json:"handle"`
		Name     string   `json:"name,omitempty"`
		Paddlers []string `json:"paddlers"`
	}
	var (
		method = http.MethodGet
		query  = ""
		body   any
	)
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return usage()
		}
	case "add":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return usage()
		}
		req := addRequest{Handle: args[1], Paddlers: []string{}}
		for i := 2; i < len(args); i += 2 {
			if i+1 >= len(args) || (args[i] != "--name" && args[i] != "--paddler") {
				return usage()
			}
			if args[i] == "--name" {
				req.Name = args[i+1]
			} else {
				req.Paddlers = append(req.Paddlers, args[i+1])
			}
		}
		method, body = http.MethodPost, req
	case "grant":
		if len(args) < 3 {
			return usage()
		}
		method, body = http.MethodPost, addRequest{Handle: args[1], Paddlers: args[2:]}
	case "revoke":
		if len(args) != 3 {
			return usage()
		}
		method, query = http.MethodDelete, "?handle="+url.QueryEscape(args[1])+"&paddler="+url.QueryEscape(args[2])
	case "remove":
		if len(args) != 2 {
			return usage()
		}
		method, query = http.MethodDelete, "?handle="+url.QueryEscape(args[1])
	default:
		return usage()
	}
	raw, err := callDaemon(method, messaging.PeopleAdminPath+query, body)
	if err != nil {
		fmt.Fprintf(stderr, "person %s: %v\n", args[0], err)
		return 1
	}
	switch args[0] {
	case "list":
		var resp struct {
			People []messaging.PersonInfo `json:"people"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			fmt.Fprintf(stderr, "person list: %v\n", err)
			return 1
		}
		if len(resp.People) == 0 {
			fmt.Fprintln(stdout, "no people")
		}
		for _, p := range resp.People {
			fmt.Fprintf(stdout, "%s\tname=%s\tpaddlers=%s\n", p.Handle, orNone(p.Name), orNone(strings.Join(p.Paddlers, ",")))
		}
	case "add", "grant":
		var resp struct {
			Person messaging.PersonInfo `json:"person"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			fmt.Fprintf(stderr, "person %s: %v\n", args[0], err)
			return 1
		}
		fmt.Fprintf(stdout, "%s may message: %s\n", resp.Person.Handle, orNone(strings.Join(resp.Person.Paddlers, ", ")))
	case "revoke":
		fmt.Fprintf(stdout, "%s may no longer message %s\n", args[1], args[2])
	case "remove":
		fmt.Fprintf(stdout, "%s removed, with their grants and channels\n", args[1])
	}
	return 0
}

// runChannel manages message channel credentials on the running daemon.
func runChannel(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, channelUsage)
		return 2
	}
	var (
		method = http.MethodGet
		query  = ""
		body   any
	)
	switch args[0] {
	case "list":
		if len(args) != 1 {
			fmt.Fprintln(stderr, channelUsage)
			return 2
		}
	case "add":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			fmt.Fprintln(stderr, channelUsage)
			return 2
		}
		req := struct {
			Name      string   `json:"name"`
			User      string   `json:"user,omitempty"`
			AllowedTo []string `json:"allowedTo"`
		}{Name: args[1]}
		for i := 2; i < len(args); i++ {
			if i+1 >= len(args) || (args[i] != "--user" && args[i] != "--to") {
				fmt.Fprintln(stderr, channelUsage)
				return 2
			}
			if args[i] == "--user" {
				req.User = args[i+1]
			} else {
				req.AllowedTo = append(req.AllowedTo, args[i+1])
			}
			i++
		}
		if len(req.AllowedTo) == 0 {
			req.AllowedTo = []string{"broker"}
		}
		method, body = http.MethodPost, req
	case "revoke":
		if len(args) != 2 {
			fmt.Fprintln(stderr, channelUsage)
			return 2
		}
		method, query = http.MethodDelete, "?name="+url.QueryEscape(args[1])
	default:
		fmt.Fprintln(stderr, channelUsage)
		return 2
	}
	raw, err := callDaemon(method, messaging.ChannelAdminPath+query, body)
	if err != nil {
		fmt.Fprintf(stderr, "channel %s: %v\n", args[0], err)
		return 1
	}
	switch args[0] {
	case "list":
		var resp struct {
			Channels []messaging.ChannelCredential `json:"channels"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			fmt.Fprintf(stderr, "channel list: %v\n", err)
			return 1
		}
		if len(resp.Channels) == 0 {
			fmt.Fprintln(stdout, "no channels")
		}
		for _, c := range resp.Channels {
			fmt.Fprintf(stdout, "%s\tuser=%s\tto=%s\tlast used=%s\n", c.Name, c.User, strings.Join(c.AllowedTo, ","), orNone(c.LastUsedAt))
		}
	case "add":
		var resp struct {
			Channel messaging.ChannelCredential `json:"channel"`
			Token   string                      `json:"token"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			fmt.Fprintf(stderr, "channel add: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "channel %s acts for %s and may message %s\n", resp.Channel.Name, resp.Channel.User, strings.Join(resp.Channel.AllowedTo, ", "))
		fmt.Fprintf(stdout, "token (shown once): %s\n", resp.Token)
	case "revoke":
		fmt.Fprintf(stdout, "channel %s revoked\n", args[1])
	}
	return 0
}

// callDaemon calls the local daemon's HTTP API with its bearer token.
func callDaemon(method, path string, body any) ([]byte, error) {
	return callDaemonWithTimeout(method, path, body, 15*time.Second)
}

func callDaemonWithTimeout(method, path string, body any, timeout time.Duration) ([]byte, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	token, err := os.ReadFile(cfg.TokenPath)
	if err != nil {
		return nil, fmt.Errorf("read daemon token (is Tandem set up?): %w", err)
	}
	host := cfg.Host
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://"+net.JoinHostPort(host, strconv.Itoa(cfg.Port))+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach the Tandem daemon: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return nil, fmt.Errorf("%s", e.Error)
		}
		return nil, fmt.Errorf("daemon answered %s", resp.Status)
	}
	return raw, nil
}
