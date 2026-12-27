//go:build tincan_record

package relay

import (
	"strings"

	"github.com/mvanhorn/agent-tincan/internal/wake"
)

// Kinds of secret (contract/relay/record.md lists what each one is).
const (
	kindJoinCode     = "join-code"
	kindLoginCode    = "login-code"
	kindAuthCode     = "auth-code"
	kindToken        = "token"
	kindBearer       = "bearer"
	kindSigning      = "signing-secret"
	kindHMAC         = "hmac-secret"
	kindMailKey      = "mail-key"
	kindURL          = "url"
	kindPushEndpoint = "push-endpoint"
	kindPushKey      = "push-key"
	kindPushAuth     = "push-auth"
	kindChallenge    = "challenge"
	kindPKCE         = "pkce-challenge"
	kindVerifier     = "verifier"
	kindNodeKey      = "node-key"
	kindNonce        = "nonce"
	kindEmailTag     = "email-tag"
	kindRelayKey     = "relay-key"
	kindSession      = "session"
	kindState        = "state"
	kindPage         = "page"
	kindSignature    = "signature" // never introduced: see ruleSignature
)

// Rules for a listed field that is not simply plain or a secret.
const (
	rulePlain     = ""
	ruleURL       = "=url"       // the relay's own addresses are plain, any other is a secret
	ruleRedirect  = "=redirect"  // plain, unless it carries a query or user info
	ruleSchema    = "=schema"    // fixed text from the source, kept as a digest
	ruleSignature = "=signature" // made from a secret: only that it was there
	ruleLocation  = "=location"  // a redirect whose query follows the query list
	ruleBearer    = "=bearer"    // Authorization: the scheme is plain, the rest a token
	ruleHidden    = "=hidden"    // only that it was there, as an empty object
)

// fieldList is the names that may be written, in lower case, with the rule
// for each. A name that is not in the list is never written.
type fieldList map[string]string

func (l fieldList) rule(name string) (string, bool) {
	r, ok := l[strings.ToLower(name)]
	return r, ok
}

func listFields(plain string, special map[string]string) fieldList {
	l := fieldList{}
	for _, n := range strings.Fields(plain) {
		l[strings.ToLower(n)] = rulePlain
	}
	for n, r := range special {
		l[strings.ToLower(n)] = r
	}
	return l
}

// jsonFields are the JSON names the relay, the gateway, AgentMail and the
// relay's webhooks use.
var jsonFields = listFields(`
	about ack acks action actions active actor addrs address admin after age_seconds agent agent_assigns agent_id agentid
	agentmail_inbox agents already_decided also announce answer answered answer_bytes approved arguments artifact artifactid
	artifacts as ascending ask ask_status asks assign_error assignee at attach attachment_id attachment_names attachments attempt
	attempts author authorization_endpoint authorization_servers before blocked blocked_on body busy busy_for busy_since by
	bytes callback cancelled capabilities cards chain changed channel check_every_seconds checked claimed claimed_at claims claims_truncated client client_id
	client_name clientinfo closed code_challenge_methods_supported configuration consecutive_failures content
	contextid contributors conversation_id count created_at current_request cursor cwd data decided_at decided_by decision
	defaultinputmodes defaultoutputmodes deliver delivery delivery_mode deliverymode deliverymodes description detail details device dist domain done drop
	dropped due due_at due_change due_day email_to ended error error_description errors event event_id event_name eventid events every
	every_seconds exchanges exclude exclude_pings existing expect_reply_seconds expired expires_at expires_in
	extracted_text failed failover_grace failovers fallback filed_at filename filer files filters final follow_on follow_on_of for for_agent for_owner for_seconds force format
	framing from from_agent from_github from_guest gateway_guests generation good_at grant_types_supported group groups guest
	guest_approved guest_asks guest_until guests handback has_gap hash healthy heartbeatms held held_ack held_id hidden hidden_ids hold_alerts
	holder hop host host_refused host_retries host_status hosts id idempotency_key ids include_quiet include_requests
	initialized input instructions io.modelcontextprotocol/clientinfo iserror issuer join join_request joined_at jsonrpc kept_open
	key keys kind kinds labels last_active last_error last_ok_age_seconds last_poll last_post last_request leases lease_until limit limited_until list
	listchanged listening logging mark max_attachment_bytes max_attachments max_per_hour maxagems maxevents median_reply_ms members
	mentions message message_id messageid messages meta method methods mime mimetype mine missed_request mode moved_from name needs_input new
	new_node new_node_name new_only next next_after next_at next_poll next_via no_hold node node_admin node_agents node_id node_live_name
	node_live_user node_name node_tags node_user note note_bytes notes notice_for notice_ids notices notification_id notify notify_set observed_at offset
	ok old old_node old_node_name oldest_queued_age_seconds oldest_queued_at on online open operator outcome owner owner_wake_notice_for owner_words
	params parent parent_id parts pass pass_error passes path peers pending pid pings pkcerequired post posts
	prev_hash previous_request prior probe_ms problems progress project project_match prompts proof protocolbinding
	protocolversion protocolversions preferredtransport provider public_key pushnotifications query question question_bytes question_snippet queue queued quiet reason receipt
	refused registration_endpoint relay relay_info_at relay_note relay_version removed renewed repeat_every_seconds repeat_schedule repeat_to replace
	replace_auth replied replies replies_remaining reply reply_snippet reply_to request request_id request_ids requestid requests resend resource
	resources response_types_supported restart result result_request results resulttype resumed returnimmediately rev role room room_post_id rooms round schedule
	schedule_id schedules schemes scope scopes scopes_supported search section security securityrequirements securityschemes self seq seqs serverinfo service session sessions sessionkey setup sha256
	shared_in signed_out_since signed_out_site site size size_bytes skill skills snippet source stall_after_seconds started state statetransitionhistory stats status
	status_reason steps store streaming strict_new structuredcontent subject subscription subscription_id subscriptionid subscriptions
	suggested_assignee supportedinterfaces supported_versions supportedversions sweep tags target task task_briefings task_fallback task_host task_host_cleared task_host_decisions task_host_delegation
	task_host_suspended task_hosts task_id task_notice_id task_notice_kind task_notice_receipt task_notice_resend task_notice_status
	task_zone taskid tasks teammate teammates text then thread_id timestamp title to to_kind token_endpoint token_endpoint_auth_methods_supported token_type tool_calls tools
	tools_listed topic trace_id traces truncated ttl ttl_seconds ttlseconds type unanswered unpublished until updated_at
	upgrade_available uptime_seconds urgent user version versions via wait wait_seconds waiting wake wake_failed_agents wake_format wake_notice_for wake_result
	wake_via wakemode wakes warning warnings watch watcher watches web_host web_limits web_status web_status_observed_at when window withheld woken_at
	work_id working_on working_on_others _meta bearer_methods_supported delegated resolved
	admin_tag overdue since follow_of short_name start_url display icons background_color theme_color sizes purpose src
	@type blob cachescope contents expiresat extensions grant_types hasmore io.modelcontextprotocol/clientcapabilities io.modelcontextprotocol/protocolversion
	io.modelcontextprotocol/serverinfo mediatype metadata nextcursor nextpollms oauth2 queued_at queued_count raw referencetaskids refreshbefore replied_at
	response_types token_endpoint_auth_method ttlms unsubscribed urgent_only
	io.modelcontextprotocol/subscriptionid destructivehint idempotenthint openworldhint readonlyhint annotations
	sub sent requeued needs_input_at answered_at open_requests all_day zone listed active_until admins failover stale missing hint verified
	unseen_replies reply_request_ids next_request woke wake_failed flows authorizationcode oauth2securityscheme roots sampling elicitation io.modelcontextprotocol/events
`, map[string]string{
	"code":                       kindJoinCode,
	"access_token":               kindToken,
	"refresh_token":              kindToken,
	"token":                      kindBearer,
	"bearer_token":               kindBearer,
	"secret":                     kindSigning,
	"signing_secret":             kindSigning,
	"signingsecret":              kindSigning,
	"hmac_secret":                kindHMAC,
	"agentmail_key":              kindMailKey,
	"webhook":                    kindURL,
	"callback_url":               kindURL,
	"callbackurl":                kindURL,
	"url":                        ruleURL,
	"uri":                        ruleURL,
	"relay_urls":                 ruleURL,
	"authorizationurl":           ruleURL,
	"tokenurl":                   ruleURL,
	"refreshurl":                 ruleURL,
	"oauth2metadataurl":          ruleURL,
	"redirect_uris":              ruleRedirect,
	"endpoint":                   kindPushEndpoint,
	"p256dh":                     kindPushKey,
	"auth":                       kindPushAuth,
	"challenge":                  kindChallenge,
	"node_key":                   kindNodeKey,
	"nonce":                      kindNonce,
	"approve_nonce":              kindNonce,
	"deny_nonce":                 kindNonce,
	"done_nonce":                 kindNonce,
	"drop_nonce":                 kindNonce,
	"reopen_nonce":               kindNonce,
	"reset_nonce":                kindNonce,
	"nonce_expires_at":           rulePlain,
	"relay_key":                  kindRelayKey,
	"next_page_token":            kindPage,
	"inputschema":                ruleSchema,
	"outputschema":               ruleSchema,
	"payloadschema":              ruleSchema,
	"configurationschema":        ruleSchema,
	"taskpushnotificationconfig": ruleHidden,
})

// queryFields are the names in query strings, the relay's and AgentMail's.
var queryFields = listFields(`
	after agent all ascending before claims closed exclude_pings from host ids include_quiet labels limit name nonce peek q
	replies resource response_type client_id code_challenge_method scope since task_host until hold wait error error_description
`, map[string]string{
	"code":           kindAuthCode,
	"state":          kindState,
	"code_challenge": kindPKCE,
	"redirect_uri":   ruleRedirect,
	"page_token":     kindPage,
})

// formFields are the names in the gateway's forms.
var formFields = listFields(`client_id grant_type resource scope response_type code_challenge_method`, map[string]string{
	"login_code":     kindLoginCode,
	"code":           kindAuthCode,
	"state":          kindState,
	"code_challenge": kindPKCE,
	"code_verifier":  kindVerifier,
	"refresh_token":  kindToken,
	"redirect_uri":   ruleRedirect,
	"client_secret":  kindToken,
})

// headerFields are the request and answer headers, in both directions.
var headerFields = listFields(`
	Host User-Agent Accept Content-Type Content-Disposition Origin Sec-Fetch-Site Sec-Fetch-Mode Sec-Fetch-Dest
	X-Tincan-Agent X-Tincan-Held X-Tincan-Version X-Tincan-Session X-Tincan-Project X-Tincan-Features X-Tincan-Platform X-Tincan-SHA256
	Mcp-Name Mcp-Method MCP-Protocol-Version A2A-Version Cache-Control Retry-After Allow Idempotency-Key
	X-Frame-Options Content-Security-Policy Referrer-Policy X-Content-Type-Options X-Accel-Buffering
	Accept-Ranges Last-Modified
	TTL Topic Urgency Content-Encoding webhook-id webhook-timestamp X-MCP-Subscription-Id
`, map[string]string{
	"Authorization":       ruleBearer,
	"Mcp-Session-Id":      kindSession,
	"X-Hub-Signature-256": ruleSignature,
	"Webhook-Signature":   ruleSignature,
	"WWW-Authenticate":    rulePlain,
	"Location":            ruleLocation,
})

// connectionHeaders say how the bytes traveled and are left out uncounted.
var connectionHeaders = map[string]bool{"accept-encoding": true, "accept-language": true, "connection": true, "content-length": true, "date": true,
	"keep-alive": true, "priority": true, "transfer-encoding": true, "upgrade-insecure-requests": true, "vary": true}

// wakeMethods are the values of the wake settings listing, whose keys are
// agent names.
var wakeMethods = map[string]bool{"": true, wake.Webhook: true, wake.Email: true, wake.None: true, wake.Schedule: true}

// knownPaths are the paths of every route, with {} for a part that varies.
// Any other path is written as /tincan-unlisted.
var knownPaths = strings.Fields(`
	/v1/send /v1/poll /v1/replies/ack /v1/requests/{} /v1/requests/{}/claim /v1/requests/{}/progress /v1/requests/{}/reply
	/v1/requests/{}/answer /v1/requests/{}/handback /v1/requests/{}/cancel /v1/groups/{} /v1/agents /v1/agents/self/web-status
	/v1/agents/self/working-on /v1/agents/self/status /v1/agents/{}/kind /v1/agents/{}/good-at /v1/agents/{}/fallback
	/v1/agents/{}/task-host /v1/watches /v1/leases /v1/schedules /v1/schedules/{} /v1/rooms /v1/rooms/{}/posts /v1/tasks
	/v1/tasks/told /v1/tasks/{} /v1/tasks/{}/assign /v1/tasks/{}/comment /v1/tasks/{}/drop /v1/tasks/{}/due /v1/tasks/{}/decide
	/v1/whoami /v1/hello /v1/join /v1/join-requests /v1/join-requests/{} /v1/join-requests/{}/claim /v1/dist /v1/dist/{}
	/v1/attachments /v1/attachments/{} /v1/capabilities /v1/trace /v1/trace/{} /v1/search /v1/stats /healthz /metrics
	/v1/admin/wake-config /v1/admin/wake-config/{} /v1/admin/kinds /v1/admin/peers /v1/admin/held /v1/admin/requests/{}/approve
	/v1/admin/requests/{}/deny /v1/admin/invite /v1/admin/join-requests /v1/admin/join-requests/{}/approve
	/v1/admin/join-requests/{}/deny /v1/admin/urls /v1/admin/remove /v1/admin/connect /v1/admin/gateway/events
	/v1/admin/audit/verify /v1/admin/wakes/{} /v1/admin/relay/upgrade /v1/admin/relay/notify /v1/admin/push/key
	/v1/admin/push/subscription /v1/admin/rooms /v1/admin/rooms/{}/members /v1/admin/tasks /v1/admin/tasks/briefing
	/v1/admin/tasks/{} /v1/admin/tasks/{}/due /v1/admin/tasks/{}/assign /v1/admin/tasks/{}/comment /v1/admin/tasks/{}/approve
	/v1/admin/tasks/{}/done /v1/admin/tasks/{}/reopen /v1/admin/tasks/{}/drop /v1/admin/tasks/{}/reset
	/ /phone /phone/ /phone/{} /phone/icons/{} /admin /admin/ /admin/{}
	/.well-known/oauth-protected-resource /.well-known/oauth-protected-resource/mcp /.well-known/oauth-authorization-server
	/register /authorize /token /mcp /.well-known/agent-card.json /a2a/{} /a2a/{}/.well-known/agent-card.json
`)

// knownPath is the route path belongs to.
func knownPath(path string) (string, bool) {
	parts := strings.Split(path, "/")
next:
	for _, p := range knownPaths {
		want := strings.Split(p, "/")
		if len(want) != len(parts) {
			continue
		}
		for i := range want {
			if want[i] != parts[i] && (want[i] != "{}" || parts[i] == "") {
				continue next
			}
		}
		return p, true
	}
	return "", false
}

// HeaderRecorded reports whether a recording holds the header name when a
// message has it, and otherwise whether the line's hidden count has it.
func HeaderRecorded(name string) (written, counted bool) {
	if connectionHeaders[strings.ToLower(name)] {
		return false, false
	}
	_, written = headerFields.rule(name)
	return written, !written
}
