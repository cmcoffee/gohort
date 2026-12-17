package admin

import (
	"github.com/cmcoffee/gohort/core/ui"
)

// A knob lives beside what it tunes. Each entry here is an admin section, by
// title, and the knobs that sit in it: Plain ones are shown as they are, the
// ones a person is likely to change; Advanced ones fold under a closed header
// at the end of the section. A knob with a home here is on that page only:
// the Tuning tab keeps the deployment-wide internals that have no page of
// their own (see buildTunableSections), and an app's page keeps the knobs it
// claimed that have none either (appTuningForm).
//
// Only where a knob is SHOWN changes: every form here reads and writes the
// same keys through api/settings, as the Tuning tab always has.
type tuningHome struct {
	Plain    []string
	Advanced []string
	// AdvancedLabel names the folded header; default "Advanced settings".
	AdvancedLabel string
	// Fields are settings on the same record that are not tunables, shown
	// with the Advanced ones.
	Fields []ui.FormField
	// Panes are settings kept in a store of their own, under the form.
	Panes []ui.Component
}

var tuningHomes = map[string]tuningHome{
	"Request overrides": {Plain: []string{
		"tune_prompt_cache",
		"tune_sampling_temperature_think", "tune_sampling_top_k_think", "tune_sampling_top_p_think",
		"tune_sampling_temperature_nothink", "tune_sampling_top_k_nothink", "tune_sampling_top_p_nothink",
	}},
	"Worker LLM": {AdvancedLabel: "Advanced: every model call", Advanced: []string{
		"tune_llm_retries", "tune_llm_connect_timeout", "tune_llm_request_timeout", "tune_llm_vision_request_timeout",
		"tune_stream_idle_timeout", "tune_stream_guard_max_chars", "tune_stream_guard_repeat_seg_len", "tune_stream_guard_repeat_threshold",
		"tune_vision_max_dim", "tune_vision_jpeg_quality",
	}},
	"Decision Offloading": {Advanced: []string{"tune_judge_prompt_max"}},
	"Embeddings": {Advanced: []string{
		"tune_chunk_chars", "tune_document_extract_timeout", "tune_knowledge_ingest_timeout",
	}},
	"Media Generation": {Advanced: []string{
		"tune_image_always_detach", "tune_image_gen_hard_cap", "tune_image_poll_max_secs", "tune_image_edit_poll_max_secs",
		"tune_image_poll_interval_secs", "tune_image_face_steps", "tune_image_chain_passes",
	}},
	"Page Rendering (Browser)": {Plain: []string{"browser_windowed"}},
	"Research Sources":         {Panes: []ui.Component{networkTimeoutsPane}},
	"API Credentials": {Advanced: []string{
		"tune_secure_api_request_timeout", "tune_secure_api_upload_timeout", "tune_secure_api_max_response_bytes",
		"tune_secure_api_max_response_bytes_pipe", "tune_secure_api_max_save_bytes", "tune_secure_api_audit_ring_size",
	}},
	"MCP Servers": {Advanced: []string{"tune_mcp_handshake_timeout", "tune_mcp_call_timeout"}},
	"MCP Tools (exposed to external clients)": {Plain: []string{"mcp_oauth_signin"}},
	"Bridges": {Advanced: []string{
		"tune_bridge_sender_wakes_per_min", "tune_bridge_connector_wakes_per_min",
		"tune_bridge_reply_budget", "tune_bridge_person_reply_budget", "tune_bridge_self_thread_budget",
		"tune_bridge_reply_window_min", "tune_bridge_loop_cooldown_min",
	}},
	"External contacts":                    {Plain: []string{"tune_outside_all_per_day", "tune_outside_all_spend_usd"}},
	"Drafted tools waiting for review":     {Advanced: []string{"tune_lend_review_low_lines"}},
	"Rules":                                {Advanced: []string{"tune_guardrail_action_arg_chars"}},
	"Agent security across the deployment": {Plain: []string{"tune_shell_network_closed", "tune_mac_sandbox_personal_reads_closed"}},
	"Scheduled Tasks":                      {Advanced: []string{"tune_cron_min_gap", "tune_watch_idle_days"}},
	"Reclaim space": {
		Plain: []string{"tune_disk_floor_gb", "tune_disk_floor_pct", "tune_image_reap"},
		Advanced: []string{
			"tune_image_reap_ring_days", "tune_image_reap_delivered_days", "tune_image_reap_orphan_hours",
			"tune_managed_workspace_idle_limit", "tune_max_runs_per_owner", "tune_run_max_events", "tune_run_cleanup_age",
		},
		Fields: []ui.FormField{
			{Field: "fetch_cache_quota_mb", Label: "Fetch cache quota (MB)", Type: "number",
				Min: 0, Max: 10240, Help: "Disk budget for the URL fetch cache. 0 disables caching."},
		},
	},
	"Vector Index": {Advanced: []string{"tune_vector_upkeep", "tune_vector_upkeep_hour"}},
}

// homedTunables is every knob shown somewhere other than the Tuning tab: the
// ones with a home above, and the Sign-in ones, which that section lists in
// its own form.
func homedTunables() map[string]bool {
	out := map[string]bool{}
	for _, h := range tuningHomes {
		for _, k := range append(append([]string{}, h.Plain...), h.Advanced...) {
			out[k] = true
		}
	}
	for _, k := range signInTunables {
		out[k] = true
	}
	return out
}

// TuningHomeKeys is every knob a home names, so a check run with every app
// loaded (the root package's tests) can confirm each is a registered knob:
// one that is not would leave the Tuning tab and show nowhere.
func TuningHomeKeys() []string {
	var out []string
	for k := range homedTunables() {
		out = append(out, k)
	}
	return out
}

// form is the home's knobs as one form: the plain ones, then the rest under a
// closed header. Nil when none of its knobs is registered here.
func (h tuningHome) form() *ui.FormPanel {
	plain := tunableFieldsFor(h.Plain...)
	adv := append(tunableFieldsFor(h.Advanced...), h.Fields...)
	if len(plain)+len(adv) == 0 {
		return nil
	}
	fields := plain
	if len(adv) > 0 {
		label := h.AdvancedLabel
		if label == "" {
			label = "Advanced settings"
		}
		fields = append(fields, ui.FormField{Type: "header", Label: label, Collapsed: true})
		fields = append(fields, adv...)
	}
	return &ui.FormPanel{Source: "api/settings", Method: settingsSaveMethod, Fields: fields}
}

// attach puts the home's settings at the end of a section's body.
func (h tuningHome) attach(body ui.Component) ui.Component {
	var parts []ui.Component
	if body != nil {
		parts = append(parts, body)
	}
	if f := h.form(); f != nil {
		parts = append(parts, *f)
	}
	parts = append(parts, h.Panes...)
	if len(parts) == 1 {
		return parts[0]
	}
	return ui.Stack{Children: parts}
}
