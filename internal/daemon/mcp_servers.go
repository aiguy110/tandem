package daemon

import (
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/aiguy110/tandem/internal/browser"
	"github.com/aiguy110/tandem/internal/config"
	"github.com/aiguy110/tandem/internal/mcpauth"
)

// wireMCPServers prepares the launch settings of Tandem's own MCP servers.
func (d *server) wireMCPServers(ctx context.Context) error {
	var err error
	d.exe, err = os.Executable()
	if err != nil {
		return err
	}
	d.wiring = browser.MCPWiring{Broker: d.broker, JSRuntime: d.cfg.Browser.JSRuntime, PlaywrightCLI: d.cfg.Browser.PlaywrightMCPCLI, TandemExecutable: d.exe, ControlURL: d.origin, Token: d.token, BrowserEnabled: d.cfg.Browser.MCPEnabled}
	return nil
}

// openMCPAuth sets up sign-in to remote MCP servers.
func (d *server) openMCPAuth(ctx context.Context) error {
	var err error
	d.mcpAuth, err = mcpauth.New(mcpauth.Options{
		Home: d.cfg.Home, Token: d.token, ProxyOrigin: d.origin, Center: d.notificationCenter,
		Servers: func() (map[string]config.MCPServer, error) { return config.LoadMCPServers(d.cfg.Home, "") },
		OnChange: func() {
			if h := d.wsHandler.Load(); h != nil {
				h.BroadcastMCPServers()
			}
		},
	})
	if err != nil {
		return fmt.Errorf("configure MCP authorization: %w", err)
	}
	d.routes.prefix(mcpauth.ProxyPrefix, d.mcpAuth.ServeProxy)
	d.routes.exact(mcpauth.CallbackPath, d.mcpAuth.ServeCallback)
	d.onNotificationAction(idPrefix(mcpauth.NotificationPrefix), d.mcpAuth.HandleAction)
	d.clientOptions.MCPAuth = d.mcpAuth
	return nil
}

// startMCPAuth starts refreshing MCP sign-ins.
func (d *server) startMCPAuth(ctx context.Context) error {
	d.mcpAuth.Start(ctx)
	return nil
}

// configuredMCPServers combines Tandem's built-ins with the live global and
// project-local server configuration. This is intentionally evaluated per
// session creation, so changes made by `tandem mcp add` are available to new
// agents immediately without restarting the daemon.
//
// HTTP servers pass through mcpAuth: one Tandem holds an OAuth authorization
// for is rewritten to the daemon's authenticating proxy, and one that needs
// sign-in Tandem lacks is marked AuthRequired so callers withhold it.
func configuredMCPServers(wiring browser.MCPWiring, mcpAuth *mcpauth.Service, home, sessionID, cwd string) ([]browser.MCPServer, error) {
	servers := browser.BuildMCPServers(wiring, sessionID, cwd)
	used := make(map[string]bool, len(servers))
	for _, server := range servers {
		used[server.Name] = true
	}
	configured, err := config.LoadMCPServers(home, cwd)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(configured))
	for name := range configured {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if used[name] {
			return nil, fmt.Errorf("mcp server %q conflicts with a Tandem-provided server", name)
		}
		definition := configured[name]
		authRequired, authKey := false, ""
		if mcpAuth != nil {
			resolved := mcpAuth.Resolve(context.Background(), name, definition, sessionID)
			definition.URL, definition.Headers = resolved.URL, resolved.Headers
			authRequired, authKey = resolved.AuthRequired, resolved.Key
		}
		keys := make([]string, 0, len(definition.Env))
		for key := range definition.Env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		env := make([]browser.MCPEnvVariable, 0, len(keys))
		for _, key := range keys {
			env = append(env, browser.MCPEnvVariable{Name: key, Value: definition.Env[key]})
		}
		headerKeys := make([]string, 0, len(definition.Headers))
		for key := range definition.Headers {
			headerKeys = append(headerKeys, key)
		}
		sort.Strings(headerKeys)
		headers := make([]browser.MCPEnvVariable, 0, len(headerKeys))
		for _, key := range headerKeys {
			headers = append(headers, browser.MCPEnvVariable{Name: key, Value: definition.Headers[key]})
		}
		servers = append(servers, browser.MCPServer{Name: name, Type: definition.Type, Command: definition.Command, Args: definition.Args, Env: env, URL: definition.URL, Headers: headers, AuthRequired: authRequired, AuthKey: authKey})
		used[name] = true
	}
	return servers, nil
}
