package wsserver

// The commands the browser sends, each with the fields it may carry. The UI's
// ClientMsg type is generated from them (see internal/wire), and the generator
// checks every field against clientMessage, which decodes them all. This file
// has what several features share; the other commands are with their feature.
// Commands that only other hosts send are not listed.

// anyCommand is part of every command. A reply repeats corrId.
type anyCommand struct {
	CorrID string `json:"corrId,omitempty"`
}

// Runs on the host hostId names; without it, on this one. hostId means the
// same in every command below that has one.
//
//wire:command list_agent_distributions list_snapshots new_repo_session_targets list_paddlers held_messages host_links list_orchestration list_dirs list_agent_catalog list_sessions embedding_status inference_settings get_messaging_state
type hostCommand struct {
	HostID string `json:"hostId,omitempty"`
	anyCommand
}

//wire:command list_attention list_mcp_servers get_quick_send list_agents list_hosts
type plainCommand struct {
	anyCommand
}

// The session may belong to another host, which the daemon works out.
//
//wire:command clear_prompt_queue clear_annotations interrupt_and_clear_queue interrupt generate_agent_name get_close_preview get_diff merge_back restart_harness leave_terminal shell_close
type sessionCommand struct {
	SessionID string `json:"sessionId"`
	anyCommand
}

//wire:command paddler_promote session_lineage list_agent_links
type hostSessionCommand struct {
	SessionID string `json:"sessionId"`
	hostCommand
}

//wire:command held_remove timer_cancel intent_cancel
type hostItemCommand struct {
	ID string `json:"id"`
	hostCommand
}

//wire:command sign_out_mcp_server recheck_mcp_server delete_snapshot
type itemCommand struct {
	ID string `json:"id"`
	anyCommand
}
