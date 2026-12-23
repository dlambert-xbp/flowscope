package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/dlambert-xbp/flowscope/internal/alerteng"
	"github.com/dlambert-xbp/flowscope/internal/audit"
	"github.com/dlambert-xbp/flowscope/internal/authz"
	"github.com/dlambert-xbp/flowscope/internal/notifier"
	"github.com/dlambert-xbp/flowscope/internal/obs"
	"github.com/dlambert-xbp/flowscope/internal/services"
	"github.com/dlambert-xbp/flowscope/internal/settings"
	"github.com/dlambert-xbp/flowscope/internal/store"
)

// settingsDeps groups the collaborators every Settings/Services
// handler reaches for. Embedded into handlers via a separate field
// (h.settings) so the existing fields stay tidy.
type settingsDeps struct {
	store    *settings.Store
	resolver *services.Resolver
	audit    audit.Writer
	reader   audit.Reader
}

// recordAudit writes one audit event using the request context.
// Failures are logged via the structured logger but never fail the
// request — losing an audit row is preferable to losing the
// operator's mutation.
func (h *handlers) recordAudit(r *http.Request, action audit.Action, resource, target string, before, after any) {
	h.recordAuditCtx(r.Context(), r, action, resource, target, before, after)
}

// recordAuditCtx is recordAudit writing under ctx instead of the
// request's context, for work that outlives the client's wait
// (retention applied on a detached context).
func (h *handlers) recordAuditCtx(ctx context.Context, r *http.Request, action audit.Action, resource, target string, before, after any) {
	if h.settings.audit == nil {
		return
	}
	subj := authz.SubjectFrom(r.Context())
	actor := subj.Actor
	if actor == "" {
		actor = "anonymous"
	}
	_ = h.settings.audit.Record(ctx, audit.Event{
		Actor:     actor,
		Action:    action,
		Resource:  resource,
		Target:    target,
		Before:    before,
		After:     after,
		RequestID: middleware.GetReqID(r.Context()),
		SourceIP:  clientIP(r),
	})
}

func clientIP(r *http.Request) string {
	if v := r.Header.Get("X-Real-IP"); v != "" {
		return v
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		if i := strings.IndexByte(v, ','); i >= 0 {
			return strings.TrimSpace(v[:i])
		}
		return strings.TrimSpace(v)
	}
	host := r.RemoteAddr
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	return host
}

func (h *handlers) actor(r *http.Request) string {
	subj := authz.SubjectFrom(r.Context())
	if subj.Actor != "" {
		return subj.Actor
	}
	return "anonymous"
}

/* =============================================================================
   /api/services/lookup
   /api/services/library?proto=tcp&q=https&limit=100
   ============================================================================= */

// servicesLookup resolves a (proto, port) pair through the layered
// resolver (custom > built-in). Used by the UI for chip labels and
// for the live-tail row decoration. Designed to be cheap; the UI
// caches results client-side via TanStack Query.
func (h *handlers) servicesLookup(w http.ResponseWriter, r *http.Request) {
	proto := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("proto")))
	portStr := r.URL.Query().Get("port")
	if proto == "" || portStr == "" {
		writeError(w, http.StatusBadRequest, "proto and port are required")
		return
	}
	port64, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid port")
		return
	}
	res := h.settings.resolver.Resolve(proto, uint16(port64))
	writeJSON(w, http.StatusOK, res)
}

// servicesLibrary returns a paginated, filterable view of the built-in
// dataset. Used by the Services panel's "browse" tab. Custom entries
// are not folded in here — they live on /api/services/custom.
func (h *handlers) servicesLibrary(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	proto := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("proto")))
	limit := parseInt(r.URL.Query().Get("limit"), 200)
	if limit > 1000 {
		limit = 1000
	}
	offset := parseInt(r.URL.Query().Get("offset"), 0)

	type row struct {
		Name        string         `json:"name"`
		Proto       string         `json:"proto"`
		Port        uint16         `json:"port"`
		Description string         `json:"description,omitempty"`
		Source      services.Source `json:"source"`
		Multi       bool           `json:"multi"`
		Frequency   float64        `json:"frequency,omitempty"`
	}

	// Non-nil so a search with no matches encodes as [] rather than
	// null, which the Library view (and any client) can iterate.
	rows := make([]row, 0)
	// Walk the well-known port space. We filter aggressively so a
	// query like "?q=vxlan&proto=udp" returns fast even though the
	// underlying dataset is ~22k rows.
	for port := 1; port <= 65535; port++ {
		for _, p := range []string{"tcp", "udp", "sctp", "dccp"} {
			if proto != "" && proto != p {
				continue
			}
			res := services.Lookup(p, uint16(port))
			if !res.Found {
				continue
			}
			match := func(name string) bool { return q == "" || strings.Contains(strings.ToLower(name), q) }
			if !match(res.Primary.Name) {
				skip := true
				for _, alt := range res.Alternatives {
					if match(alt.Name) {
						skip = false
						break
					}
				}
				if skip {
					continue
				}
			}
			rows = append(rows, row{
				Name:        res.Primary.Name,
				Proto:       res.Primary.Proto,
				Port:        res.Primary.Port,
				Description: res.Primary.Description,
				Source:      res.Primary.Source,
				Multi:       res.Multi,
				Frequency:   res.Primary.Frequency,
			})
		}
	}

	total := len(rows)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total":   total,
		"limit":   limit,
		"offset":  offset,
		"rows":    rows[offset:end],
		"counts":  map[string]int{"built_in": services.BuiltInCount()},
	})
}

/* =============================================================================
   /api/services/custom (list, create, update, delete) + cache refresh
   ============================================================================= */

func (h *handlers) listCustomServices(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	rows, err := h.settings.store.CustomServices.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count": len(rows),
		"rows":  rows,
	})
}

func (h *handlers) putCustomService(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	var c settings.CustomService
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if id := chi.URLParam(r, "id"); id != "" {
		// Path-bound id wins — protects against client/server drift.
		if uid, err := uuid.Parse(id); err == nil {
			c.ID = uid
		}
	}
	var before *settings.CustomService
	if c.ID != uuid.Nil {
		if cur, err := h.settings.store.CustomServices.Get(r.Context(), c.ID.String()); err == nil {
			before = cur
		}
	}
	saved, err := h.settings.store.CustomServices.Upsert(r.Context(), c, h.actor(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action := audit.ActionCreate
	if before != nil {
		action = audit.ActionUpdate
	}
	h.recordAudit(r, action, audit.ResourceCustomService, saved.ID.String(), before, saved)
	h.refreshResolver(r.Context())
	writeJSON(w, http.StatusOK, saved)
}

func (h *handlers) deleteCustomService(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	id := chi.URLParam(r, "id")
	before, _ := h.settings.store.CustomServices.Get(r.Context(), id)
	if err := h.settings.store.CustomServices.Delete(r.Context(), id, h.actor(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.recordAudit(r, audit.ActionDelete, audit.ResourceCustomService, id, before, nil)
	h.refreshResolver(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// refreshResolver re-reads the custom services table and pushes the
// snapshot into the in-process Resolver. Cheap operation (one
// SELECT FINAL) and it ensures lookups served by /api/services/lookup
// reflect the most-recent edit immediately. The resolver is also
// refreshed periodically by main() in case multiple api replicas
// share the table.
func (h *handlers) refreshResolver(ctx context.Context) {
	if h.settings.store == nil || h.settings.resolver == nil {
		return
	}
	rows, err := h.settings.store.CustomServices.List(ctx)
	if err != nil {
		return
	}
	cs := make([]services.CustomEntry, 0, len(rows))
	for _, r := range rows {
		cs = append(cs, services.CustomEntry{
			Proto:       r.Proto,
			PortLo:      r.PortLo,
			PortHi:      r.PortHi,
			Name:        r.Name,
			Description: r.Description,
			Group:       r.Group,
			Owner:       r.Owner,
			UpdatedAt:   r.UpdatedAt,
		})
	}
	h.settings.resolver.SetCustoms(cs)
}

/* =============================================================================
   /api/settings/general (KV)
   ============================================================================= */

func (h *handlers) listGeneralSettings(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"rows": []any{}})
		return
	}
	rows, err := h.settings.store.AppSettings.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows})
}

func (h *handlers) putGeneralSetting(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	name := chi.URLParam(r, "name")
	if !validGeneralKey(name) {
		writeError(w, http.StatusBadRequest, "unknown general setting key")
		return
	}
	var body struct {
		Value any `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	before, _ := h.settings.store.AppSettings.Get(r.Context(), name)
	v := settings.AppSettingValue{Name: name, Value: body.Value}
	if name == store.NewDevicesSettingKey {
		h.putNewDevicesMode(w, r, before, v)
		return
	}
	if name == temperatureUnitKey {
		if u, ok := body.Value.(string); !ok || !validTemperatureUnit(u) {
			writeError(w, http.StatusBadRequest, `temperature_unit must be "F" or "C"`)
			return
		}
	}
	retention := store.IsRetentionSetting(name)
	if retention {
		days, err := store.RetentionDays(body.Value)
		if err != nil {
			writeError(w, http.StatusBadRequest, name+": "+err.Error())
			return
		}
		// Stored as a JSON integer, whatever form the number came in.
		v.Value = days
	}
	if err := h.settings.store.AppSettings.Set(r.Context(), v, h.actor(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.recordAudit(r, audit.ActionUpdate, audit.ResourceAppSetting, name, before, v)
	if retention {
		h.applyRetentionSetting(w, r, v)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// putNewDevicesMode stores the "new devices" mode, "auto" or
// "approval". Unlike the other general settings its value is checked,
// because readers compare the stored value in SQL
// (store.SQLHiddenExporters), and the write goes through
// store.SetNewDevicesMode: switching to approval first records every
// sender that is listed now as added, in this request, so turning the
// setting on hides nothing.
func (h *handlers) putNewDevicesMode(w http.ResponseWriter, r *http.Request, before *settings.AppSettingValue, v settings.AppSettingValue) {
	mode, ok := v.Value.(string)
	if !ok || (mode != store.NewDevicesAuto && mode != store.NewDevicesApproval) {
		writeError(w, http.StatusBadRequest, `new_devices must be "auto" or "approval"`)
		return
	}
	grandfathered, err := store.SetNewDevicesMode(r.Context(), h.conn, mode, h.actor(r))
	if err != nil {
		obs.DeviceDecisionWriteFailuresTotal.Inc()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.recordAudit(r, audit.ActionUpdate, audit.ResourceAppSetting, v.Name, before, v)
	if grandfathered > 0 {
		h.recordAudit(r, audit.ActionUpdate, audit.ResourceDeviceDecision,
			fmt.Sprintf("%s %d", store.DecisionAdded, grandfathered), nil,
			map[string]any{"decision": store.DecisionAdded, "reason": "listed when new_devices became approval", "count": grandfathered})
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": v.Name, "value": mode, "added": grandfathered})
}

// effectiveConfig returns the runtime-effective values for the
// display-side keys in app_settings, merged on top of hard-coded
// defaults. Used by the SPA on boot to seed theme / time range
// without each component re-fetching.
//
// Retention values are omitted: Settings → General reads them, with
// the TTL each table has now, from GET /api/settings/retention.
//
//	GET /api/config/effective
func (h *handlers) effectiveConfig(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"default_theme":      "system",
		"default_time_range": "5m",
		"timezone":           "UTC",
		// Not display-side, but the SPA needs it before its first
		// Devices render to know whether to offer the Discovered inbox.
		store.NewDevicesSettingKey: store.NewDevicesAuto,
		temperatureUnitKey:         temperatureFahrenheit,
	}
	if h.settings.store != nil {
		rows, err := h.settings.store.AppSettings.List(r.Context())
		if err == nil {
			for _, row := range rows {
				switch row.Name {
				case "default_theme", "default_time_range", "timezone", store.NewDevicesSettingKey:
					out[row.Name] = row.Value
				case temperatureUnitKey:
					// Only a value the SPA knows; anything else keeps
					// the default.
					if u, ok := row.Value.(string); ok && validTemperatureUnit(u) {
						out[row.Name] = u
					}
				}
			}
		}
	}
	// Set after the app_settings loop so a stored row can never
	// override them. auth_mode is FLOWSCOPE_AUTH_MODE as configured;
	// auth_open is whether a request without a credential is let
	// through right now (open mode AND no credential configured) —
	// the SPA shows its "API open" marker on that.
	out["auth_mode"] = string(h.authz.EffectiveMode())
	out["auth_open"] = h.authz.Open(r.Context())
	// oidc_enabled is whether GET /auth/login would start a sign-in
	// right now. The SPA's sign-in page offers "Sign in with SSO" on it.
	out["oidc_enabled"] = h.oidcLoginEnabled(r.Context())
	writeJSON(w, http.StatusOK, out)
}

// oidcLoginEnabled reports whether OIDC sign-in is usable: the session
// signer is wired (FLOWSCOPE_SESSION_KEY_REF) and the stored OIDC
// config is enabled, the same two conditions authLogin checks before
// it redirects. A config that cannot be read counts as not enabled
// (logged, and counted in flowscope_api_oidc_config_read_failures_total):
// the sign-in page then offers the token form only, which is better
// than a button that leads to an error page.
func (h *handlers) oidcLoginEnabled(ctx context.Context) bool {
	if h.auth.signer == nil || h.auth.store == nil {
		return false
	}
	c, err := h.auth.store.Get(ctx)
	if err != nil {
		obs.OIDCConfigReadFailuresTotal.Inc()
		slog.Warn("effective config: read oidc config", "err", err)
		return false
	}
	return c != nil && c.Enabled
}

// validGeneralKey closes the set of allowed keys. New keys land here
// in the same PR that makes them — keeping the set explicit means a
// typo in the UI can't silently create a junk row.
func validGeneralKey(name string) bool {
	switch name {
	case "default_time_range",
		"default_theme",
		"timezone",
		"flow_retention_days",
		"counter_retention_days",
		"log_retention_days",
		temperatureUnitKey,
		store.NewDevicesSettingKey:
		return true
	}
	return false
}

// temperature_unit is the site setting for how temperatures are shown:
// Fahrenheit unless an operator chose Celsius. It is display only.
// Sensors are stored in degrees Celsius, as devices report them, and
// the SPA converts (web/src/lib/temperature.ts).
const (
	temperatureUnitKey    = "temperature_unit"
	temperatureFahrenheit = "F"
	temperatureCelsius    = "C"
)

func validTemperatureUnit(u string) bool {
	return u == temperatureFahrenheit || u == temperatureCelsius
}

/* =============================================================================
   /api/settings/exporters/allowlist
   ============================================================================= */

func (h *handlers) listAllowlist(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"rows": []any{}})
		return
	}
	rows, err := h.settings.store.Allowlist.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "count": len(rows)})
}

func (h *handlers) putAllowlist(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	var e settings.ExporterEntry
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if v := chi.URLParam(r, "exporter"); v != "" {
		e.Exporter = v
	}
	before, _ := h.settings.store.Allowlist.Get(r.Context(), e.Exporter)
	if err := h.settings.store.Allowlist.Upsert(r.Context(), e, h.actor(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action := audit.ActionCreate
	if before != nil {
		action = audit.ActionUpdate
	}
	h.recordAudit(r, action, audit.ResourceExporterAllowlist, e.Exporter, before, e)
	writeJSON(w, http.StatusOK, e)
}

func (h *handlers) deleteAllowlist(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	exporter := chi.URLParam(r, "exporter")
	before, _ := h.settings.store.Allowlist.Get(r.Context(), exporter)
	if err := h.settings.store.Allowlist.Delete(r.Context(), exporter, h.actor(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.recordAudit(r, audit.ActionDelete, audit.ResourceExporterAllowlist, exporter, before, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

/* =============================================================================
   /api/settings/tokens
   ============================================================================= */

func (h *handlers) listTokens(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"rows": []any{}})
		return
	}
	rows, err := h.settings.store.APITokens.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "count": len(rows)})
}

func (h *handlers) createToken(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	var body struct {
		Name  string `json:"name"`
		Scope string `json:"scope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	tok, err := h.settings.store.APITokens.Create(r.Context(), body.Name, body.Scope, h.actor(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Audit AFTER mint so we have an id; redact plaintext from the
	// after-image (never persist plaintext anywhere except the response
	// to the operator that created it).
	redacted := *tok
	redacted.Plaintext = ""
	h.recordAudit(r, audit.ActionCreate, audit.ResourceAPIToken, tok.ID.String(), nil, redacted)
	writeJSON(w, http.StatusCreated, tok)
}

func (h *handlers) revokeToken(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	id := chi.URLParam(r, "id")
	before, _ := h.settings.store.APITokens.Get(r.Context(), id)
	if err := h.settings.store.APITokens.Revoke(r.Context(), id, h.actor(r)); err != nil {
		if errors.Is(err, settings.ErrNotFound) {
			writeError(w, http.StatusNotFound, "token not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.recordAudit(r, audit.ActionDelete, audit.ResourceAPIToken, id, before, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

/* =============================================================================
   /api/settings/audit (read-only)
   ============================================================================= */

func (h *handlers) listAudit(w http.ResponseWriter, r *http.Request) {
	if h.settings.reader == nil {
		writeJSON(w, http.StatusOK, map[string]any{"rows": []any{}})
		return
	}
	q := audit.ListQuery{
		Resource: r.URL.Query().Get("resource"),
		Actor:    r.URL.Query().Get("actor"),
		Action:   r.URL.Query().Get("action"),
		Limit:    parseInt(r.URL.Query().Get("limit"), 100),
		Offset:   parseInt(r.URL.Query().Get("offset"), 0),
	}
	if v := r.URL.Query().Get("since"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			q.Since = t
		}
	}
	if v := r.URL.Query().Get("until"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			q.Until = t
		}
	}
	rows, err := h.settings.reader.List(r.Context(), q)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "count": len(rows)})
}

/* =============================================================================
   /api/settings/alert-rules
   ============================================================================= */

func (h *handlers) listAlertRules(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"rows": []any{}})
		return
	}
	rows, err := h.settings.store.AlertRules.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	effective, err := alerteng.Effective(r.Context(), h.settings.store.AlertRules)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rows":      rows,
		"count":     len(rows),
		"available": availableRules(),
		"effective": effective,
	})
}

func (h *handlers) putAlertRule(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	var s settings.AlertRuleSetting
	if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if id := chi.URLParam(r, "id"); id != "" {
		s.RuleID = id
	}
	if !knownRule(s.RuleID) {
		writeError(w, http.StatusBadRequest, "unknown rule_id")
		return
	}
	before, _ := h.settings.store.AlertRules.Get(r.Context(), s.RuleID)
	if err := h.settings.store.AlertRules.Upsert(r.Context(), s, h.actor(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Dual-write: keep the legacy alert_rule_settings row and the
	// per-template seed instance in sync so the existing AlertsTuning
	// UI remains functional during the migration window. Without this
	// the engine (which now reads alert_rule_instances) would ignore
	// edits made via the legacy editor. Dropped together with the
	// legacy table in phase 7.
	if seed, err := h.settings.store.AlertInstances.EnsureSeed(r.Context(),
		s.RuleID, "Default · "+s.RuleID, paramsAsMap(s.Params), s.Severity,
	); err == nil {
		seed.Enabled = s.Enabled
		seed.Severity = s.Severity
		seed.Params = paramsAsMap(s.Params)
		seed.Runbook = s.Runbook
		seed.Channels = s.Channels
		_, _ = h.settings.store.AlertInstances.Update(r.Context(), *seed, h.actor(r))
	}
	action := audit.ActionCreate
	if before != nil {
		action = audit.ActionUpdate
	}
	h.recordAudit(r, action, audit.ResourceAlertRuleSetting, s.RuleID, before, s)
	writeJSON(w, http.StatusOK, s)
}

// paramsAsMap normalizes the Params field of an AlertRuleSetting
// (which can be any JSON shape) to the map[string]any the instance
// store expects. Anything else becomes an empty map.
func paramsAsMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// availableRules describes the Go-coded rules in internal/alerteng so
// the UI can render the editor (label + parameter spec). Static for
// v1; future rules add an entry here as they ship. Keep the entries in
// the same order as DefaultRules() so the Settings panel reads top-to-
// bottom in the order an operator would learn about them: flow-level,
// then interface-level (SNMP), then chassis-level (SNMP).
func availableRules() any {
	return []map[string]any{
		{
			"rule_id":     "exporter_silent",
			"label":       "Exporter silent",
			"description": "Fires when an exporter heard from in the last active_seconds sends nothing (flows, sFlow counter samples or NetFlow/IPFIX datagrams) for silent_seconds. Exporters muted on the Exporters page, by the address the alert names, are skipped.",
			"params": []map[string]any{
				{"name": "silent_seconds", "kind": "int", "default": 60, "min": 10, "max": 3600},
				// How long a silent exporter is remembered, and so how long
				// its alert stays open. The max is exporter_last_seen's TTL.
				{"name": "active_seconds", "kind": "int", "default": 604800, "min": 60, "max": 2592000},
			},
			"default_severity": "critical",
		},
		{
			"rule_id":     "heavy_talker",
			"label":       "Heavy talker",
			"description": "Fires when a (src, dst) pair moves more than threshold bytes in the trailing window.",
			"params": []map[string]any{
				{"name": "window_seconds", "kind": "int", "default": 300, "min": 60, "max": 3600},
				{"name": "bytes_threshold", "kind": "int", "default": 107374182400, "min": 1048576, "max": 109951162777600},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "interface_oper_status_change",
			"label":       "Interface oper-status change",
			"description": "Fires (critical) while an admin-up interface is down or lowerLayerDown in its device's newest walk after a walk saw it up within the last max_down_days, once it has been down for debounce_seconds (counted from the first walk after its last up walk). Stays open until a walk sees it up or admin down, or until max_down_days have passed since it was last up (a link down longer is treated as retired); a port never up (an unused access port) does not fire. lookback_hours is how old the device's newest walk may be before its interfaces drop out.",
			"params": []map[string]any{
				{"name": "debounce_seconds", "kind": "int", "default": 60, "min": 10, "max": 3600},
				{"name": "lookback_hours", "kind": "int", "default": 24, "min": 1, "max": 168},
				// A link down longer than this since it was last up is treated as
				// retired. The max is iface_last_up's TTL.
				{"name": "max_down_days", "kind": "int", "default": 7, "min": 1, "max": 90},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "interface_utilization_high",
			"label":       "Interface utilization high",
			"description": "Fires when an interface's throughput in either direction, averaged over window_seconds, reaches threshold_pct of its speed. Inbound and outbound are judged separately, each against the full speed; the alert names the busier one. Critical at threshold_pct + critical_bump_pct; critical_bump_pct 0 keeps it at warning. Interfaces with no known speed are skipped and counted.",
			"params": []map[string]any{
				{"name": "threshold_pct", "kind": "int", "default": 80, "min": 1, "max": 100},
				{"name": "critical_bump_pct", "kind": "int", "default": 15, "min": 0, "max": 50},
				{"name": "window_seconds", "kind": "int", "default": 300, "min": 60, "max": 3600},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "interface_errors_rate",
			"label":       "Interface errors/discards rate",
			"description": "Fires when combined errors+discards per minute on an interface exceeds the threshold.",
			"params": []map[string]any{
				{"name": "window_seconds", "kind": "int", "default": 300, "min": 60, "max": 3600},
				{"name": "errors_per_min", "kind": "int", "default": 10, "min": 1, "max": 100000},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "top_talker_baseline_anomaly",
			"label":       "Top-talker baseline anomaly",
			"description": "Fires when a (src, dst) pair's bytes this hour exceed the multiplier of its baseline: the same hour on the previous weekdays of the last 7 days for a weekday hour, on the previous weekend days for a weekend hour, in the site timezone. A pair is judged only once it was seen at this hour on min_baseline_weekdays of the 5 previous weekdays (one working week by default) or min_baseline_weekend_days of the 2 previous weekend days.",
			"params": []map[string]any{
				{"name": "multiplier", "kind": "float", "default": 3.0, "min": 1.5, "max": 100.0},
				{"name": "min_baseline_bytes", "kind": "int", "default": 1000000000, "min": 1048576, "max": 1099511627776},
				{"name": "min_baseline_weekdays", "kind": "int", "default": 5, "min": 1, "max": 5},
				{"name": "min_baseline_weekend_days", "kind": "int", "default": 2, "min": 1, "max": 2},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "anomaly_burst",
			"label":       "Anomaly burst",
			"description": "Fires for a device when at least min_anomalies distinct anomalies opened on it within window_seconds. Only anomalies that name a device count; a single anomaly still notifies nobody.",
			"params": []map[string]any{
				{"name": "min_anomalies", "kind": "int", "default": 10, "min": 2, "max": 1000},
				{"name": "window_seconds", "kind": "int", "default": 3600, "min": 300, "max": 86400},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "device_cpu_high",
			"label":       "Device CPU high",
			"description": "Fires when an SNMP-polled CPU is at or above the configured percentage. Critical at threshold_pct + critical_bump_pct; critical_bump_pct 0 keeps it at warning.",
			"params": []map[string]any{
				{"name": "threshold_pct", "kind": "int", "default": 80, "min": 1, "max": 100},
				{"name": "critical_bump_pct", "kind": "int", "default": 15, "min": 0, "max": 50},
				{"name": "lookback_seconds", "kind": "int", "default": 1800, "min": 60, "max": 86400},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "device_memory_high",
			"label":       "Device memory high",
			"description": "Fires when an SNMP-polled memory pool exceeds the configured percentage of its capacity. Cache and buffers are not counted on devices that report them separately (Arista EOS). Critical at threshold_pct + critical_bump_pct; critical_bump_pct 0 keeps it at warning.",
			"params": []map[string]any{
				{"name": "threshold_pct", "kind": "int", "default": 85, "min": 1, "max": 100},
				{"name": "critical_bump_pct", "kind": "int", "default": 10, "min": 0, "max": 50},
				{"name": "lookback_seconds", "kind": "int", "default": 1800, "min": 60, "max": 86400},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "device_storage_high",
			"label":       "Device storage high",
			"description": "Fires per-filesystem when used bytes cross the configured percentage of total capacity. Critical at threshold_pct + critical_bump_pct; critical_bump_pct 0 keeps it at warning.",
			"params": []map[string]any{
				{"name": "threshold_pct", "kind": "int", "default": 85, "min": 1, "max": 100},
				{"name": "critical_bump_pct", "kind": "int", "default": 10, "min": 0, "max": 50},
				{"name": "lookback_seconds", "kind": "int", "default": 3600, "min": 60, "max": 86400},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "device_unreachable",
			"label":       "Device unreachable",
			"description": "Fires when SNMP polling for a previously-seen device is failing or has gone stale: no walk for stale_seconds or three of the device's walk intervals, whichever is longer (its SNMP binding's interval, else the snmp service default).",
			"params": []map[string]any{
				{"name": "stale_seconds", "kind": "int", "default": 2700, "min": 60, "max": 86400},
				{"name": "lookback_hours", "kind": "int", "default": 24, "min": 1, "max": 168},
			},
			"default_severity": "critical",
		},
		{
			"rule_id":     "device_hardware_fault",
			"label":       "Device hardware fault",
			"description": "Fires when the newest SNMP walk of a device reports a power supply in FAULT (critical) or a fan, temperature, voltage or current sensor that reports itself broken (warning). Only real power supplies count, not measured power such as an optic's light, and optics' own sensors are left out. temperature_c_max, in °C whatever unit the site shows, also fires at or above that temperature; 0 is off. A device that is not walked keeps its last state for lookback_hours (device_unreachable says it is down).",
			"params": []map[string]any{
				{"name": "lookback_hours", "kind": "int", "default": 24, "min": 1, "max": 168},
				{"name": "temperature_c_max", "kind": "int", "default": 0, "min": 0, "max": 150},
			},
			"default_severity": "warning",
		},
		{
			"rule_id":     "bgp_neighbor_down",
			"label":       "BGP neighbor down",
			"description": "Fires when an SNMP-polled BGP peer is in any state other than 'established' for at least the dwell window.",
			"params": []map[string]any{
				{"name": "established_min_seconds", "kind": "int", "default": 60, "min": 10, "max": 86400},
				{"name": "lookback_seconds", "kind": "int", "default": 3600, "min": 60, "max": 86400},
			},
			"default_severity": "critical",
		},
	}
}

func knownRule(id string) bool {
	switch id {
	case "exporter_silent", "heavy_talker",
		"interface_oper_status_change", "interface_utilization_high",
		"interface_errors_rate", "top_talker_baseline_anomaly", "anomaly_burst",
		"device_cpu_high", "device_memory_high", "device_storage_high",
		"device_unreachable", "device_hardware_fault", "bgp_neighbor_down":
		return true
	}
	return false
}

/* =============================================================================
   /api/settings/integrations/webhooks
   ============================================================================= */

func (h *handlers) listWebhooks(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeJSON(w, http.StatusOK, map[string]any{"rows": []any{}})
		return
	}
	rows, err := h.settings.store.Webhooks.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "count": len(rows)})
}

func (h *handlers) putWebhook(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	var wh settings.Webhook
	if err := json.NewDecoder(r.Body).Decode(&wh); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if id := chi.URLParam(r, "id"); id != "" {
		if uid, err := uuid.Parse(id); err == nil {
			wh.ID = uid
		}
	}
	var before *settings.Webhook
	if wh.ID != uuid.Nil {
		if cur, err := h.settings.store.Webhooks.Get(r.Context(), wh.ID.String()); err == nil {
			before = cur
		}
	}
	saved, err := h.settings.store.Webhooks.Upsert(r.Context(), wh, h.actor(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action := audit.ActionCreate
	if before != nil {
		action = audit.ActionUpdate
	}
	h.recordAudit(r, action, audit.ResourceWebhook, saved.ID.String(), before, saved)
	writeJSON(w, http.StatusOK, saved)
}

func (h *handlers) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	id := chi.URLParam(r, "id")
	before, _ := h.settings.store.Webhooks.Get(r.Context(), id)
	if err := h.settings.store.Webhooks.Delete(r.Context(), id, h.actor(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.recordAudit(r, audit.ActionDelete, audit.ResourceWebhook, id, before, nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// testWebhook fires a synthetic alert through the dispatcher path so
// the operator can verify a freshly-configured endpoint before
// enabling it for real alerts. Requires h.testDispatcher (Dispatcher)
// to have been wired in cmd/api/main.go; returns 503 otherwise so
// the UI can render a clear "test feature unavailable" instead of
// failing opaquely.
//
//	POST /api/settings/integrations/webhooks/{id}/test
func (h *handlers) testWebhook(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	if h.testDispatcher == nil {
		writeError(w, http.StatusServiceUnavailable,
			"webhook tester unavailable (FLOWSCOPE_SNMP_KEY required to decrypt endpoint secrets)")
		return
	}
	id := chi.URLParam(r, "id")
	rec, err := h.settings.store.Webhooks.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, settings.ErrNotFound) {
			writeError(w, http.StatusNotFound, "webhook not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// The list/get path returns has_secret but not the plaintext; we
	// reach directly into the underlying row to pull secret_ct and
	// decrypt it the same way the dispatcher would for production
	// traffic. Keeping that translation here (vs. in the store)
	// preserves the rule that secrets never leak through the public
	// store API.
	secret, err := h.resolveWebhookSecret(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "decrypt secret: "+err.Error())
		return
	}

	ep := notifier.Endpoint{
		ID:             rec.ID.String(),
		Name:           rec.Name,
		Kind:           rec.Kind,
		URL:            rec.URL,
		Secret:         secret,
		Headers:        rec.HeaderTemplate,
		SeverityFilter: rec.SeverityFilter,
	}
	res, dispErr := h.testDispatcher.SendTest(r.Context(), ep)

	// Audit the test attempt so an operator can later trace "who
	// pinged this endpoint when".
	h.recordAudit(r, audit.ActionUpdate, audit.ResourceWebhook, id, nil, map[string]any{
		"action":      "test",
		"http_status": res.HTTPStatus,
		"ok":          res.OK,
		"error":       res.Error,
	})

	status := http.StatusOK
	if dispErr != nil {
		status = http.StatusBadGateway
	}
	writeJSON(w, status, res)
}

// resolveWebhookSecret reaches into webhook_endpoints to pull and
// decrypt the secret. Kept in cmd/api (not settings.Store) to
// guarantee that the public store API never returns plaintext —
// callers that need plaintext must go through this dedicated path
// and only the test handler does.
func (h *handlers) resolveWebhookSecret(ctx context.Context, id string) (string, error) {
	if h.crypter == nil {
		return "", nil
	}
	uid, err := uuid.Parse(id)
	if err != nil {
		return "", err
	}
	const q = `SELECT secret_ct FROM webhook_endpoints FINAL WHERE id = ?`
	var secretCT string
	if err := h.conn.QueryRow(ctx, q, uid).Scan(&secretCT); err != nil {
		if err.Error() == "sql: no rows in result set" {
			return "", nil
		}
		return "", err
	}
	if secretCT == "" {
		return "", nil
	}
	return h.crypter.Decrypt(secretCT)
}

/* =============================================================================
   /api/settings/oidc
   ============================================================================= */

func (h *handlers) getOIDC(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeJSON(w, http.StatusOK, settings.DefaultOIDCConfig())
		return
	}
	c, err := h.settings.store.OIDC.Get(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *handlers) putOIDC(w http.ResponseWriter, r *http.Request) {
	if h.settings.store == nil {
		writeError(w, http.StatusServiceUnavailable, "settings store unavailable")
		return
	}
	var c settings.OIDCConfig
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	// Validate first, so a refused config is a 400 that names the
	// field, and so the answer and the audit row carry the stored form
	// (domains and emails lower-cased and de-duplicated).
	if err := settings.NormalizeOIDC(&c); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	before, _ := h.settings.store.OIDC.Get(r.Context())
	if err := h.settings.store.OIDC.Set(r.Context(), c, h.actor(r)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	c.LoginFlowStatus = settings.LoginFlowStatusPhase2
	c.ClientSecret = ""
	h.recordAudit(r, audit.ActionUpdate, audit.ResourceOIDCConfig, "singleton", before, c)
	writeJSON(w, http.StatusOK, c)
}

/* =============================================================================
   /api/settings/advanced — read-only metadata about tunables
   ============================================================================= */

// AdvancedField describes one tunable for the UI to render. Reload
// is "live" when the owning service re-reads on a refresh tick, or
// "restart" when the value is read once at boot. v1 is honest:
// nothing in the codebase reloads at runtime today, so every field
// is "restart". Adding a live-reloadable field means flipping that
// here and wiring the reload in the service.
type AdvancedField struct {
	Name        string `json:"name"`
	Service     string `json:"service"`
	EnvVar      string `json:"env_var,omitempty"`
	Description string `json:"description"`
	Reload      string `json:"reload"` // 'live' | 'restart'
	DefaultText string `json:"default_text,omitempty"`
}

func (h *handlers) listAdvanced(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"fields": advancedFields()})
}

func advancedFields() []AdvancedField {
	return []AdvancedField{
		{
			Name: "FLOWSCOPE_NETFLOW_ADDR", Service: "ingest", EnvVar: "FLOWSCOPE_NETFLOW_ADDR",
			Description: "UDP listen address for NetFlow v5/v9 (IPFIX is accepted here too).", Reload: "restart", DefaultText: ":2055",
		},
		{
			Name: "FLOWSCOPE_SFLOW_ADDR", Service: "ingest", EnvVar: "FLOWSCOPE_SFLOW_ADDR",
			Description: "UDP listen address for sFlow v5.", Reload: "restart", DefaultText: ":6343",
		},
		{
			Name: "FLOWSCOPE_IPFIX_ADDR", Service: "ingest", EnvVar: "FLOWSCOPE_IPFIX_ADDR",
			Description: "UDP listen address for IPFIX on its standard port. 'off' disables it.", Reload: "restart", DefaultText: ":4739",
		},
		{
			Name: "FLOWSCOPE_SYSLOG_ADDR", Service: "ingest", EnvVar: "FLOWSCOPE_SYSLOG_ADDR",
			Description: "Devices send syslog to UDP port 514. This is the port ingest listens on inside its container (it does not run as root, so it cannot open 514 itself); the deployment forwards 514 to it. 'off' disables it.", Reload: "restart", DefaultText: ":5514 (devices use 514)",
		},
		{
			Name: "FLOWSCOPE_SYSLOG_RATE_PER_SENDER", Service: "ingest", EnvVar: "FLOWSCOPE_SYSLOG_RATE_PER_SENDER",
			Description: "Syslog messages per second accepted from one sender (bursts of ten times that); the rest are dropped and counted. 0 = no limit.", Reload: "restart", DefaultText: "20",
		},
		{
			Name: "FLOWSCOPE_UDP_RCVBUF_BYTES", Service: "ingest", EnvVar: "FLOWSCOPE_UDP_RCVBUF_BYTES",
			Description: "Kernel receive buffer requested per listener (flows and syslog); absorbs bursts. Capped by the host's net.core.rmem_max.", Reload: "restart", DefaultText: "8388608",
		},
		{
			Name: "FLOWSCOPE_FLOW_BUFFER_MAX_ROWS", Service: "ingest", EnvVar: "FLOWSCOPE_FLOW_BUFFER_MAX_ROWS",
			Description: "Flow rows held in memory while ClickHouse is slow; beyond this new rows are dropped and counted.", Reload: "restart", DefaultText: "250000",
		},
		{
			Name: "FLOWSCOPE_HTTP_ADDR", Service: "api", EnvVar: "FLOWSCOPE_HTTP_ADDR",
			Description: "Listen address for the api service.", Reload: "restart", DefaultText: ":8080",
		},
		{
			Name: "FLOWSCOPE_LOG_LEVEL", Service: "all", EnvVar: "FLOWSCOPE_LOG_LEVEL",
			Description: "Structured log level: debug | info | warn | error.", Reload: "restart", DefaultText: "info",
		},
		{
			Name: "FLOWSCOPE_SNMP_WORKERS", Service: "snmp", EnvVar: "FLOWSCOPE_SNMP_WORKERS",
			Description: "Worker pool size for SNMP walks.", Reload: "restart", DefaultText: "8",
		},
		{
			Name: "FLOWSCOPE_SNMP_KEY", Service: "snmp + api", EnvVar: "FLOWSCOPE_SNMP_KEY",
			Description: "Master key for v3 credential sealing. MUST stay constant — rotating invalidates every stored credential.",
			Reload:      "restart",
		},
	}
}

