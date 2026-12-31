package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// Server-wide reads for admins (docs/homelab.md). An app that keeps numbers
// about the box (outages, errors, alerts, backups) offers ScopeHomelab and
// serves HomelabPath; Core offers the same scope as target "core" for
// deployments and use. The scope is admin-only: Core issues it only for an
// admin, and the serving app checks the introspected role too.

// ScopeHomelab is the admin-only server-wide read.
const ScopeHomelab = "homelab:admin-read"

// HomelabPath is the route an app serves under ScopeHomelab.
const HomelabPath = "/api/v1/pocket/homelab"

// HomelabSchema is the contract version every answer carries.
const HomelabSchema = "1"

// HomelabReport is one app's (or Core's) answer.
type HomelabReport struct {
	SchemaVersion string            `json:"schema_version"`
	App           string            `json:"app"`
	Complete      bool              `json:"complete"`
	Since         string            `json:"since"`
	Until         string            `json:"until"`
	GeneratedAt   string            `json:"generated_at"`
	Metrics       map[string]string `json:"metrics"`
	Days          []HomelabDay      `json:"days"`
	Events        []HomelabEvent    `json:"events"`
	Apps          []HomelabApp      `json:"apps,omitempty"` // Core only: every registered app
}

// HomelabDay is one metric of one thing on one UTC day.
type HomelabDay struct {
	Day    string  `json:"day"`
	Target string  `json:"target"` // Pocket app slug, "box", or "" when unknown
	Name   string  `json:"name"`   // the serving app's own label (check, project, container, source)
	Metric string  `json:"metric"`
	Value  float64 `json:"value"`
}

// HomelabEvent is a dated happening (an outage, a new issue, a deployment).
type HomelabEvent struct {
	At     string  `json:"at"`
	Target string  `json:"target"`
	Name   string  `json:"name"`
	Kind   string  `json:"kind"`
	Value  float64 `json:"value"`
	Detail string  `json:"detail"`
	URL    string  `json:"url,omitempty"`
}

// HomelabApp is a registered app as Core knows it.
type HomelabApp struct {
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Version   string `json:"version"`
	URL       string `json:"url"`
	PublicURL string `json:"public_url"`
	Status    string `json:"status"`
}

// Homelab reads Core's own server-wide numbers (deployments, use) for an
// admin whose link (this app → core, ScopeHomelab) is on. since is
// YYYY-MM-DD or "". A refusal is a *LinkError with the link's reason.
func (c *Client) Homelab(ctx context.Context, email, since string) (*HomelabReport, error) {
	if !c.Configured() {
		return nil, ErrNotConfigured
	}
	q := url.Values{"user": {email}}
	if since != "" {
		q.Set("since", since)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/v1/homelab?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.opts.UserAgent)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Error  string `json:"error"`
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Reason != "" {
			return nil, &LinkError{Reason: e.Reason, Message: e.Error}
		}
		return nil, fmt.Errorf("core: HTTP %d: %s", res.StatusCode, e.Error)
	}
	var out HomelabReport
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
