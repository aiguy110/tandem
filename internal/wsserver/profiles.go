package wsserver

import (
	"log/slog"
)

var profileCommands = commands{
	"list_profiles":  {run: (*connection).listProfiles, parallelForward: true},
	"rename_profile": {run: (*connection).renameProfile},
	"forget_profile": {run: (*connection).forgetProfile},
	"delete_profile": {run: (*connection).deleteProfile},
}

type profileFields struct {
	Project string `json:"project"`
	All     bool   `json:"all"`
}

//wire:command list_profiles
type listProfilesCommand struct {
	Project string `json:"project,omitempty"`
	All     bool   `json:"all,omitempty"`
	hostCommand
}

//wire:command rename_profile
type renameProfileCommand struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
	anyCommand
}

//wire:command delete_profile
type deleteProfileCommand struct {
	ID      string `json:"id"`
	Project string `json:"project,omitempty"`
	anyCommand
}

//wire:command forget_profile
type forgetProfileCommand struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	hostCommand
}

func (c *connection) listProfiles(m clientMessage) {
	if m.All {
		// Older daemons ignore "all" and answer the per-project form
		// below; clients detect that by the missing recentByProject.
		if msg, err := c.server.allProfilesMessage(); err == nil {
			msg.CorrID = m.CorrID
			c.send(msg)
			return
		} else {
			slog.Warn("batch profile listing failed; answering per-project", "error", err)
		}
	}
	profiles, recent, err := c.server.opts.Registry.ListProfiles(m.Project)
	if err != nil {
		c.send(profilesMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	c.send(profilesMessage{reply: replyTo(m), Profiles: profiles, Recent: recent, Project: &m.Project})
}

func (c *connection) renameProfile(m clientMessage) {
	if err := c.server.opts.Registry.RenameProfile(m.ID, m.Name); err != nil {
		c.send(profilesMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	profiles, recent, _ := c.server.opts.Registry.ListProfiles(m.Project)
	c.send(profilesMessage{reply: replyTo(m), Profiles: profiles, Recent: recent, Project: &m.Project})
	c.server.broadcastProfiles("rename_profile")
}

func (c *connection) forgetProfile(m clientMessage) {
	if err := c.server.opts.Registry.ForgetProfile(m.ID, m.Project); err != nil {
		c.send(profilesMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	profiles, recent, _ := c.server.opts.Registry.ListProfiles(m.Project)
	c.send(profilesMessage{reply: replyTo(m), Profiles: profiles, Recent: recent, Project: &m.Project})
	c.server.broadcastProfiles("forget_profile")
}

func (c *connection) deleteProfile(m clientMessage) {
	if err := c.server.opts.Registry.DeleteProfile(m.ID); err != nil {
		c.send(profilesMessage{reply: replyTo(m), Error: err.Error()})
		return
	}
	profiles, recent, _ := c.server.opts.Registry.ListProfiles(m.Project)
	c.send(profilesMessage{reply: replyTo(m), Profiles: profiles, Recent: recent, Project: &m.Project})
	c.server.broadcastProfiles("delete_profile")
}
