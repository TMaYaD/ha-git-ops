package main

// Supervisor / Core API client. Runs with the add-on's SUPERVISOR_TOKEN.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

const supervisor = "http://supervisor"

type HA struct {
	token  string
	client *http.Client

	// NotifyService is an optional "domain.service" (e.g.
	// "notify.mobile_app_phone") that Notify additionally pushes
	// through; empty means persistent notifications only.
	NotifyService string

	// PanelPath is the frontend path of the add-on's web UI (e.g.
	// "/app/7cce3c8e_ha_git_ops"), set by ResolvePanel. Empty leaves
	// notifications without an "open" action.
	PanelPath string
}

func NewHA() *HA {
	return &HA{
		token:  containerEnv("SUPERVISOR_TOKEN"),
		client: &http.Client{Timeout: 90 * time.Second},
	}
}

// containerEnv reads a container environment variable. s6-overlay v3 (in
// the HA base images) strips the environment for the CMD process and
// exposes the container env as files instead.
func containerEnv(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	b, err := os.ReadFile("/run/s6/container_environment/" + name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (h *HA) req(method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, supervisor+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// CoreCheck runs `ha core check`; false means the config is invalid,
// with HA's reason when it gave one.
func (h *HA) CoreCheck() (bool, string, error) {
	status, raw, err := h.req("POST", "/core/check", nil)
	if err != nil {
		return false, "", fmt.Errorf("core check request: %w", err)
	}
	var body struct {
		Result  string `json:"result"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &body)
	ok := status == 200 && body.Result == "ok"
	if !ok {
		log.Printf("core config check failed: %s", raw)
	}
	return ok, strings.TrimSpace(body.Message), nil
}

func (h *HA) CoreRestart() {
	if _, raw, err := h.req("POST", "/core/restart", nil); err != nil {
		log.Printf("core restart failed: %v %s", err, raw)
	}
}

func (h *HA) CallService(domain, service string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	status, raw, err := h.req("POST",
		"/core/api/services/"+domain+"/"+service, data)
	if err != nil || status >= 400 {
		log.Printf("service %s.%s failed: %v %s", domain, service, err, raw)
	}
}

func (h *HA) SetState(entityID, state string, attributes map[string]any) {
	status, raw, err := h.req("POST", "/core/api/states/"+entityID,
		map[string]any{"state": state, "attributes": attributes})
	if err != nil || status >= 400 {
		log.Printf("set state %s failed: %v %s", entityID, err, raw)
	}
}

// ResolvePanel looks up the add-on's full slug (repository hash
// included) and Core's version to build PanelPath. Failures only log:
// notifications then go out without an action.
func (h *HA) ResolvePanel() {
	var addon, core struct {
		Data struct {
			Slug    string `json:"slug"`
			Version string `json:"version"`
		} `json:"data"`
	}
	for path, dst := range map[string]any{"/addons/self/info": &addon, "/core/info": &core} {
		status, raw, err := h.req("GET", path, nil)
		if err == nil && status < 400 {
			err = json.Unmarshal(raw, dst)
		}
		if err != nil || status >= 400 {
			log.Printf("%s failed: %v %s", path, err, raw)
		}
	}
	h.PanelPath = panelPath(addon.Data.Slug, core.Data.Version)
	log.Printf("notifications link to %q", h.PanelPath)
}

// panelPath is where the frontend shows an add-on's ingress UI: /app/<slug>
// since the Supervisor panel was folded into Settings in 2026.2, and
// /hassio/ingress/<slug> before. An unparsable version counts as current.
func panelPath(slug, coreVersion string) string {
	if slug == "" {
		return ""
	}
	var year, month int
	if n, _ := fmt.Sscanf(coreVersion, "%d.%d", &year, &month); n == 2 &&
		(year < 2026 || year == 2026 && month < 2) {
		return "/hassio/ingress/" + slug
	}
	return "/app/" + slug
}

// Persist creates or replaces the persistent notification keyed by title.
// A non-empty cta appends a link to the add-on's panel labelled with it.
func (h *HA) Persist(title, message, cta string) {
	if cta != "" && h.PanelPath != "" {
		message = strings.TrimRight(message, "\n") + "\n\n**[" + cta + " →](" + h.PanelPath + ")**"
	}
	h.CallService("persistent_notification", "create", map[string]any{
		"title":           title,
		"message":         message,
		"notification_id": "ha_gitops_" + sanitizeID(title),
	})
}

// Dismiss removes the persistent notification keyed by title.
func (h *HA) Dismiss(title string) {
	h.CallService("persistent_notification", "dismiss", map[string]any{
		"notification_id": "ha_gitops_" + sanitizeID(title),
	})
}

// Notify persists in the UI and, when a notify service is configured,
// pushes through it as well so alerts reach a phone. With a cta, tapping
// the push opens the add-on's panel (url for iOS and html5, clickAction
// for Android) and a button labelled cta does the same.
func (h *HA) Notify(title, message, cta string) {
	h.Persist(title, message, cta)
	if h.NotifyService == "" {
		return
	}
	domain, service, ok := strings.Cut(h.NotifyService, ".")
	if !ok {
		log.Printf("notify_service %q is not domain.service; skipping push", h.NotifyService)
		return
	}
	data := map[string]any{"title": title, "message": message}
	if cta != "" && h.PanelPath != "" {
		data["data"] = map[string]any{
			"url":         h.PanelPath,
			"clickAction": h.PanelPath,
			"actions": []map[string]any{
				{"action": "URI", "title": cta, "uri": h.PanelPath},
			},
		}
	}
	h.CallService(domain, service, data)
}

func sanitizeID(s string) string {
	out := make([]rune, 0, len(s))
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c+32)
		default:
			out = append(out, '_')
		}
	}
	return string(out)
}
