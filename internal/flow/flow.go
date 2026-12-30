// Package flow drives one upstream configuration step at a time. Only a
// loaded registry entry is reported as a completed connection.
package flow

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

const path = "/api/config/config_entries/flow"

var identifier = regexp.MustCompile("^[A-Za-z0-9_-]{1,128}$")
var domainID = regexp.MustCompile("^[a-z][a-z0-9_]{0,80}$")

type session struct {
	FlowID        string   `json:"flow_id"`
	Domain        string   `json:"domain"`
	EntryID       string   `json:"entry_id,omitempty"`
	Completed     bool     `json:"completed,omitempty"`
	BrowserReauth bool     `json:"browser_reauth,omitempty"`
	Abandoned     bool     `json:"abandoned,omitempty"`
	AbortPending  bool     `json:"abort_pending,omitempty"`
	AbortAttempts int      `json:"abort_attempts,omitempty"`
	Before        []string `json:"before,omitempty"`
}
type sessions map[string]session

// RequestEntry reads the durable owner of a companion flow. Before stopping a
// service, verifyPending also resolves an upstream commit whose response was
// lost. This path never starts, submits or cancels an upstream form.
func RequestEntry(ctx context.Context, c *engine.Client, domain, key string, verifyPending func() (map[string]any, error)) (string, error) {
	c.FlowMu.Lock()
	defer c.FlowMu.Unlock()
	saved, err := registry(c.Root, nil)
	if err != nil {
		return "", err
	}
	name := "connect/" + domain + "/" + key
	s, exists := saved[name]
	if !exists {
		return "", nil
	}
	if !reserved(name) || s.Domain != domain || !identifier.MatchString(s.FlowID) {
		return "", config.NewError(3, "service_ownership_unconfirmed", "The companion configuration session does not identify its owner")
	}
	if s.Completed {
		if !identifier.MatchString(s.EntryID) {
			return "", config.NewError(3, "service_ownership_unconfirmed", "The completed companion session has no valid entry ID")
		}
		return s.EntryID, nil
	}
	if verifyPending == nil {
		return "", nil
	}
	want, err := verifyPending()
	if err != nil {
		return "", err
	}
	id, err := reconcileManaged(ctx, c, domain, s.Before, want)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", config.NewError(3, "service_ownership_unconfirmed", "No unique managed entry could be verified; resolve the pending activation before stopping this service")
	}
	s.EntryID = id
	s.Completed = true
	if err = saveFlow(ctx, c.Root, saved, name, &s); err != nil {
		return "", err
	}
	if err = removePrompt(c, s.FlowID); err != nil {
		return "", err
	}
	return id, nil
}

func str(m map[string]any, k string) string { v, _ := m[k].(string); return v }
func obj(v any) map[string]any              { m, _ := v.(map[string]any); return m }
func required(message string) error         { return config.NewError(2, "invalid_flow_arguments", message) }
func needInput() error {
	return config.NewError(3, "flow_input_required", "Continue this configuration session with the requested input")
}
func trimEntry(m map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"entry_id", "domain", "title", "source", "state", "disabled_by", "supports_reconfigure", "supports_unload"} {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}
func List(ctx context.Context, c *engine.Client) ([]map[string]any, error) {
	raw, err := c.WS(ctx, "config_entries/get", nil)
	if err != nil {
		return nil, err
	}
	rows, ok := raw.([]any)
	if !ok {
		return nil, errors.New("invalid config entry registry")
	}
	out := make([]map[string]any, 0, len(rows))
	for _, v := range rows {
		out = append(out, trimEntry(obj(v)))
	}
	return out, nil
}
func Find(ctx context.Context, c *engine.Client, id string) (map[string]any, error) {
	rows, err := List(ctx, c)
	if err != nil {
		return nil, err
	}
	for _, m := range rows {
		if str(m, "entry_id") == id {
			return m, nil
		}
	}
	return nil, nil
}
func WaitLoaded(ctx context.Context, c *engine.Client, id string) (any, error) {
	if !identifier.MatchString(id) {
		return nil, errors.New("engine did not return a config entry ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		m, err := Find(ctx, c, id)
		if err != nil {
			return nil, err
		}
		if m != nil && m["disabled_by"] != nil {
			return m, config.NewError(4, "entry_disabled", "The configuration entry is disabled")
		}
		switch str(m, "state") {
		case "loaded":
			return m, nil
		case "setup_error", "migration_error", "failed_unload":
			return m, config.NewError(4, "entry_unhealthy", "Engine configuration entry failed to load")
		}
		if IsProgressCheck(ctx) {
			return m, config.NewError(4, "entry_pending", "The entry has not finished loading")
		}
		select {
		case <-ctx.Done():
			return m, config.NewError(4, "entry_timeout", "Timed out waiting for the configuration entry to load")
		case <-ticker.C:
		}
	}
}

func Run(ctx context.Context, c *engine.Client, action string, args map[string]any) (any, error) {
	return run(ctx, c, action, args, false, nil)
}

// RunWithTrialCheck keeps the catalog dependency outside flow (catalog
// itself uses the companion service package, which depends on flow).
func RunWithTrialCheck(ctx context.Context, c *engine.Client, action string, args map[string]any, verify func(context.Context, string) error) (any, error) {
	return run(ctx, c, action, args, false, verify)
}

func CheckTrialEntries(ctx context.Context, c *engine.Client) error {
	rows, err := List(ctx, c)
	if err != nil {
		return err
	}
	for _, r := range rows {
		switch str(r, "domain") {
		case "", availability.TrialDomain, "xiaomi_miio":
			return config.NewError(2, availability.Code, "Internal trial requires a clean gateway with no Xiaomi accounts.")
		}
	}
	return nil
}

// ManagedConnect keeps its retry key separate from user-initiated sessions.
func ManagedConnect(ctx context.Context, c *engine.Client, service, domain, step string, data map[string]any) (any, error) {
	return run(ctx, c, "connect", map[string]any{"domain": domain, "step": step, "data": data, "request_id": "service-" + service}, true, nil)
}

// RemovalPlan separates local-only decisions from durable confirmation.
type RemovalPlan struct {
	Reason  string
	Confirm func() (bool, error)
}

// Remove serializes local intent, engine call and confirmation with other
// configuration flows. Only the daemon's explicit remove path supplies prepare.
func Remove(ctx context.Context, c *engine.Client, args map[string]any, prepare func(string) (RemovalPlan, error)) (any, error) {
	c.FlowMu.Lock()
	defer c.FlowMu.Unlock()
	id := str(args, "id")
	if id == "" {
		id = str(args, "entry_id")
	}
	if !identifier.MatchString(id) {
		return nil, required("Supply a valid configuration entry ID")
	}
	if args["dry_run"] == true {
		return map[string]any{"action": "remove", "dry_run": true}, nil
	}
	if args["yes"] != true {
		return nil, config.NewError(3, "confirmation_required", "Confirm integration removal with --yes")
	}
	plan := RemovalPlan{Reason: "unbound"}
	if prepare != nil {
		var err error
		plan, err = prepare(id)
		if err != nil {
			return nil, err
		}
	}
	out := map[string]any{"removed": id, "removal_sync": "local_only"}
	if err := c.DeleteEntry(ctx, id); err != nil {
		// Keep local idempotence. A bare 404 cannot prove this operation
		// removed the devices in our pre-call snapshot.
		if engine.StatusIs(err, 404) {
			out["removal_reason"] = "already_absent"
			return out, nil
		}
		return nil, err
	}
	if plan.Confirm != nil {
		queued, err := plan.Confirm()
		if err != nil {
			// The engine already confirmed the DELETE. A failed directory
			// sync can still leave the queue record visible after restart.
			out["removal_sync"] = "unknown"
			out["removal_reason"] = "confirmation_failed"
			return out, nil
		}
		if queued {
			out["removal_sync"] = "queued"
			return out, nil
		}
		plan.Reason = "intent_invalidated"
	}
	if plan.Reason == "ownership_unproven" {
		out["removal_sync"] = plan.Reason
	} // legacy clients
	out["removal_reason"] = plan.Reason
	return out, nil
}

// Only writes may create an entry. Keep polls, dry runs and validation local
// even when a catalog operation cannot be resolved.
func beforeWrite(ctx context.Context, c *engine.Client) (func(), error) {
	if c.BeforeFlowWrite != nil {
		return c.BeforeFlowWrite(ctx)
	}
	return func() {}, nil
}

func run(ctx context.Context, c *engine.Client, action string, args map[string]any, managed bool, verify func(context.Context, string) error) (any, error) {
	if action == "list" {
		return List(ctx, c)
	}
	if action == "remove" {
		return Remove(ctx, c, args, nil)
	}
	if action != "connect" && action != "reauth" {
		return nil, required("Unknown integration action")
	}
	c.FlowMu.Lock()
	defer c.FlowMu.Unlock()
	id := str(args, "id")
	if id == "" {
		id = str(args, "entry_id")
	}
	if action == "reauth" && !identifier.MatchString(id) {
		return nil, required("Supply a valid configuration entry ID")
	}
	if args["dry_run"] == true && action != "connect" {
		return map[string]any{"action": action, "dry_run": true}, nil
	}
	state, err := registry(c.Root, nil)
	if err != nil {
		return nil, err
	}
	domain := str(args, "domain")
	if action == "connect" {
		domain, err = availability.Target(args)
		if err != nil {
			return nil, err
		}
	}
	requestKey := str(args, "request_id")
	if requestKey != "" && !identifier.MatchString(requestKey) {
		return nil, required("Invalid request ID")
	}
	flowID := str(args, "flow_id")
	if flowID != "" && !identifier.MatchString(flowID) {
		return nil, required("Invalid flow ID")
	}
	key := strings.Join([]string{action, domain, requestKey}, "/")
	if action == "reauth" {
		key = "reauth/" + id
		if requestKey != "" {
			key += "/" + requestKey
		}
	}
	saved := state[key]
	confirmationID, confirming := ctx.Value(confirmationKey{}).(string)
	if confirming && (confirmationID == "" || confirmationID != flowID || saved.FlowID != confirmationID || saved.Completed) {
		return nil, required("Confirmation requires the originating configuration flow")
	}
	if IsProgressCheck(ctx) && (requestKey == "" || flowID == "" || saved.FlowID != flowID || args["data"] != nil) {
		return nil, required("Progress checks require the originating configuration request")
	}
	if saved.Abandoned {
		return nil, config.NewError(3, "flow_expired", "This authorization request is no longer active")
	}
	if flowID != "" {
		found := false
		for k, s := range state {
			if !s.Abandoned && s.FlowID == flowID && strings.HasPrefix(k, action+"/") && (domain == "" || s.Domain == domain) && (requestKey == "" && action != "reauth" && !IsProgressCheck(ctx) || k == key) {
				key = k
				saved = s
				domain = s.Domain
				found = true
				break
			}
		}
		if !found {
			return nil, required("Unknown local configuration session")
		}
	}
	// The domain can also come from the saved flow. Reauthorization and
	// removal of existing entries stay available.
	if action == "connect" {
		if err := availability.Check(c.Root, domain); err != nil {
			return nil, err
		}
		if availability.TrialRequested() && domain == availability.TrialDomain {
			if verify == nil {
				return nil, required("Missing internal trial package verification")
			}
			if err := verify(ctx, c.Root); err != nil {
				return nil, err
			}
		}
	}
	if action == "connect" && args["dry_run"] == true {
		if !domainID.MatchString(domain) {
			return nil, required("Supply a valid integration domain")
		}
		if availability.TrialRequested() && domain == availability.TrialDomain && !saved.Completed {
			if err := CheckTrialEntries(ctx, c); err != nil {
				return nil, err
			}
		}
		return map[string]any{"group": "integration", "action": action, "dry_run": true}, nil
	}
	if saved.Completed && (flowID != "" || requestKey != "") {
		if !managed && reserved(key) {
			return nil, required("This configuration session belongs to a companion service")
		}
		if IsProgressCheck(ctx) {
			return WaitLoaded(ctx, c, saved.EntryID)
		}
		m, err := Find(ctx, c, saved.EntryID)
		if err != nil {
			return nil, err
		}
		if m != nil {
			return WaitLoaded(ctx, c, saved.EntryID)
		}
		saved = session{}
	}
	// Also guard a saved flow resumed by ID after another account appeared.
	// Read-only completion polls may see their own new entry.
	if action == "connect" && availability.TrialRequested() && domain == availability.TrialDomain && !IsProgressCheck(ctx) {
		if err := CheckTrialEntries(ctx, c); err != nil {
			return nil, err
		}
	}
	if action == "connect" && !domainID.MatchString(domain) {
		return nil, required("Supply a valid integration domain")
	}
	var current any
	if !managed && reserved(key) {
		return nil, required("This configuration session belongs to a companion service")
	}
	// Reauth can be requested with only an entry ID. Recover its domain
	// from a pending owner before asking the engine for the current flow.
	if action == "reauth" && domain == "" && saved.FlowID == "" {
		for _, previous := range state {
			if previous.AbortPending && previous.EntryID == id && domainID.MatchString(previous.Domain) {
				domain = previous.Domain
				break
			}
		}
	}
	var retiring map[string]bool
	if !managed && saved.FlowID == "" && domain != "" {
		retiring = retryPending(ctx, c, state, domain)
	}
	start := func() (any, error) {
		if managed {
			live, e := List(ctx, c)
			if e != nil {
				return nil, e
			}
			saved.Before = domainEntries(live, domain)
		}
		body := map[string]any{"handler": domain, "show_advanced_options": false}
		release, err := beforeWrite(ctx, c)
		if err != nil {
			return nil, err
		}
		if detach, ok := ctx.Value(remoteCreateKey{}).(func()); ok && !managed && requestKey != "" {
			return remoteCreate(ctx, c, key, domain, body, retiring, detach, release)
		}
		defer release()
		return c.REST(ctx, "POST", path, body)
	}
	if !saved.Completed && saved.FlowID != "" {
		flowID = saved.FlowID
		current, err = c.REST(ctx, "GET", path+"/"+flowID, nil)
		if engine.StatusIs(err, 404) && managed {
			fields, _ := args["data"].(map[string]any)
			entry, e := reconcileManaged(ctx, c, domain, saved.Before, fields)
			if e != nil {
				return nil, e
			}
			if entry != "" {
				saved.EntryID = entry
				saved.Completed = true
				if e = saveFlow(ctx, c.Root, state, key, &saved); e != nil {
					return nil, e
				}
				if e = removePrompt(c, flowID); e != nil {
					return nil, e
				}
				return WaitLoaded(ctx, c, entry)
			}
			current, err = start()
		} else if engine.StatusIs(err, 404) {
			// A lost final response may have already created the entry.
			// Never repeat a keyed submission when its outcome is ambiguous.
			if action == "reauth" && requestKey == "" || strings.HasSuffix(key, "/") {
				if err = saveFlow(ctx, c.Root, state, key, nil); err != nil {
					return nil, err
				}
			}
			if e := removePrompt(c, flowID); e != nil {
				return nil, e
			}
			return nil, config.NewError(3, "flow_expired", "Review the integration list before starting a new configuration request")
		}
	} else if action == "reauth" {
		requestedDomain := domain
		rows, e := c.WS(ctx, "config_entries/flow/progress", nil)
		if e != nil {
			return nil, e
		}
		list, _ := rows.([]any)
		for _, v := range list {
			m := obj(v)
			context := obj(m["context"])
			if str(context, "source") == "reauth" && str(context, "entry_id") == id {
				if flowID != "" && flowID != str(m, "flow_id") {
					return nil, config.NewError(3, "reauth_busy", "Multiple reauthentication flows are pending for this entry")
				}
				flowID = str(m, "flow_id")
				domain = str(m, "handler")
			}
		}
		if !identifier.MatchString(flowID) {
			return nil, config.NewError(3, "reauth_not_pending", "This entry has no pending reauthentication flow")
		}
		// If only discovery identified the domain, clean up before claiming.
		// Its response may still list the very flow we just deleted.
		if requestedDomain == "" {
			retiring = retryPending(ctx, c, state, domain)
		}
		if retiring[flowID] {
			return nil, config.NewError(3, "reauth_busy", "Previous authorization is no longer active")
		}
		if e := claimReauth(ctx, state, key, id, flowID); e != nil {
			return nil, e
		}
		current, err = c.REST(ctx, "GET", path+"/"+flowID, nil)
	} else {
		current, err = start()
	}
	if err != nil {
		return nil, err
	}
	m := obj(current)
	if m == nil {
		return nil, errors.New("invalid flow response")
	}
	// Reject a switched flow before adopting or persisting the response ID.
	if (confirming || IsProgressCheck(ctx)) && m["flow_id"] != saved.FlowID {
		return nil, config.NewError(3, "flow_expired", "The engine returned a different configuration flow")
	}
	if v := str(m, "flow_id"); v != "" {
		flowID = v
	}
	if flowID == "" && str(m, "type") == "abort" {
		return map[string]any{"type": "abort", "reason": code(str(m, "reason"))}, config.NewError(1, "flow_aborted", "The engine ended this configuration flow")
	}
	if !identifier.MatchString(flowID) {
		return nil, errors.New("engine did not return a valid flow ID")
	}
	if retiring[flowID] {
		return nil, config.NewError(3, "flow_expired", "This authorization request is no longer active")
	}
	saved = session{FlowID: flowID, Domain: domain, EntryID: id, Before: saved.Before, BrowserReauth: saved.BrowserReauth || action == "reauth" && browserReauth(ctx, id, requestKey)}
	if !IsProgressCheck(ctx) {
		if err = saveFlow(ctx, c.Root, state, key, &saved); err != nil {
			return nil, err
		}
	}
	// If receipt won a race with cancellation, the ordinary owner can now
	// abort by request ID. Do not advance the flow or project a prompt.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if data, provided := args["data"]; provided {
		fields, ok := data.(map[string]any)
		if !ok {
			return nil, required("Flow data must be a JSON object")
		}
		if step := str(args, "step"); !matchesExpected(ctx, m) || (str(m, "type") == "form" || str(m, "type") == "menu") && step != "" && step != str(m, "step_id") {
			view, e := describe(ctx, c, m, flowID)
			if e != nil {
				return nil, e
			}
			return view, config.NewError(3, "flow_step_changed", "Configuration step changed; review the current form before resubmitting")
		}
		switch str(m, "type") {
		case "form", "menu":
			release, e := beforeWrite(ctx, c)
			if e != nil {
				return nil, e
			}
			current, err = c.REST(ctx, "POST", path+"/"+flowID, fields)
			release()
			if engine.StatusIs(err, 400) {
				view, e := describe(ctx, c, m, flowID)
				if e != nil {
					return nil, e
				}
				return view, required("The engine rejected the input; check the current form fields")
			}
			if err != nil {
				return nil, err
			}
			m = obj(current)
		}
	}
	// Background work and completed redirects need no operator input. Read
	// until the engine presents a form, an external URL or a final result.
	pollCtx, done := context.WithTimeout(ctx, 30*time.Second)
	defer done()
	for str(m, "type") == "progress" || str(m, "type") == "progress_done" || str(m, "type") == "external_done" {
		if domain == "xiaomi_home" && str(m, "type") == "progress" && str(m, "step_id") == "oauth" {
			if address := xiaomi.ProgressURL(str(obj(m["description_placeholders"]), "link_left")); address != "" {
				view, e := describe(ctx, c, map[string]any{"type": "external", "step_id": "oauth", "url": address}, flowID)
				if e != nil {
					return nil, e
				}
				return view, needInput()
			}
		}
		if IsProgressCheck(ctx) {
			return map[string]any{"type": str(m, "type"), "flow_id": flowID}, config.NewError(4, "flow_pending", "Configuration work is still pending")
		}
		select {
		case <-pollCtx.Done():
			return map[string]any{"type": str(m, "type"), "flow_id": flowID}, config.NewError(4, "flow_pending", "Configuration work is still pending; resume with the same flow ID")
		case <-time.After(300 * time.Millisecond):
		}
		current, err = c.REST(pollCtx, "GET", path+"/"+flowID, nil)
		if err != nil {
			return nil, err
		}
		m = obj(current)
	}
	switch str(m, "type") {
	case "create_entry":
		saved.EntryID = str(obj(m["result"]), "entry_id")
		saved.Completed = true
	case "abort":
		if err = removePrompt(c, flowID); err != nil {
			return nil, err
		}
		if action == "reauth" && str(m, "reason") == "reauth_successful" {
			saved.EntryID = id
			saved.Completed = true
			break
		}
		var retired *session
		if requestKey != "" {
			saved.Abandoned = true
			retired = &saved
		}
		if e := saveFlow(ctx, c.Root, state, key, retired); e != nil {
			return nil, e
		}
		return map[string]any{"type": "abort", "reason": code(str(m, "reason"))}, config.NewError(1, "flow_aborted", "The engine ended this configuration flow")
	case "form", "menu", "external":
		view, err := describe(ctx, c, m, flowID)
		if err != nil {
			return nil, err
		}
		return view, needInput()
	default:
		return nil, errors.New("unknown configuration flow result")
	}
	if !identifier.MatchString(saved.EntryID) {
		return nil, errors.New("engine did not return a config entry ID")
	}
	if err = saveFlow(ctx, c.Root, state, key, &saved); err != nil {
		return nil, err
	}
	if err = removePrompt(c, flowID); err != nil {
		return nil, err
	}
	return WaitLoaded(ctx, c, saved.EntryID)
}
func removePrompt(c *engine.Client, id string) error {
	for _, prefix := range []string{"flow-auth-", "flow-form-"} {
		if err := os.Remove(filepath.Join(c.Root, "private", prefix+id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func code(s string) string {
	if identifier.MatchString(s) {
		return s
	}
	return ""
}
func publicFields(v any) []map[string]any {
	rows, _ := v.([]any)
	out := make([]map[string]any, 0, len(rows))
	for _, raw := range rows {
		m := obj(raw)
		name := code(str(m, "name"))
		if name == "" {
			continue
		}
		f := map[string]any{"name": name}
		for _, k := range []string{"type", "required", "multiple"} {
			switch x := m[k].(type) {
			case string:
				f[k] = code(x)
			case bool:
				f[k] = x
			}
		}
		if more := publicFields(m["schema"]); len(more) > 0 {
			f["fields"] = more
		}
		if selector := obj(m["selector"]); selector != nil {
			for k := range selector {
				if code(k) != "" {
					f["selector"] = k
				}
				break
			}
		}
		// Suggested/default field values can contain broker passwords or tokens.
		out = append(out, f)
	}
	return out
}
func describe(ctx context.Context, c *engine.Client, m map[string]any, id string) (map[string]any, error) {
	v := map[string]any{"type": str(m, "type"), "flow_id": id, "step_id": code(str(m, "step_id"))}
	prompt, _ := ctx.Value(promptKey{}).(*Prompt)
	if prompt != nil {
		prompt.Fields = m["data_schema"]
		prompt.BlocksConfirmation = ConfirmationBlocked(m["errors"])
	} else if fields := publicFields(m["data_schema"]); len(fields) > 0 {
		v["fields"] = fields
		// Selector choices and suggested values can identify accounts and
		// contain secrets. Full-fidelity forms stay in the private directory.
		name := "flow-form-" + id + ".json"
		if err := config.WritePrivate(c.Root, name, map[string]any{"fields": m["data_schema"]}); err != nil {
			return nil, err
		}
		v["schema_file"] = filepath.Join(c.Root, "private", name)
	}
	if opts, ok := m["menu_options"].([]any); ok {
		var safe []string
		for _, x := range opts {
			s, _ := x.(string)
			if code(s) != "" {
				safe = append(safe, s)
			}
		}
		v["menu_options"] = safe
		if prompt != nil {
			prompt.IncompleteMenu = len(safe) != len(opts)
		}
	}
	if messages := obj(m["errors"]); len(messages) > 0 {
		safe := map[string]string{}
		for k, val := range messages {
			s, isString := val.(string)
			if val == nil || isString && strings.TrimSpace(s) == "" {
				continue
			}
			// Even an error we cannot publish must stop automatic submission.
			if prompt != nil {
				prompt.HasErrors = true
			}
			if code(k) != "" && code(s) != "" {
				safe[k] = s
			}
		}
		v["errors"] = safe
	}
	if address := str(m, "url"); address != "" {
		u, err := url.Parse(address)
		if err != nil || !(u.Scheme == "https" || u.Scheme == "http") || u.Host == "" || u.User != nil {
			return nil, errors.New("invalid external authorization URL")
		}
		if prompt != nil {
			prompt.URL = address
			return v, nil
		}
		name := "flow-auth-" + id + ".json"
		if err = config.WritePrivate(c.Root, name, map[string]string{"url": address}); err != nil {
			return nil, err
		}
		v["authorization_file"] = filepath.Join(c.Root, "private", name)
	}
	return v, nil
}
