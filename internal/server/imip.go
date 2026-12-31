package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/abjelosevic88/pocket-homelab-calendar/internal/ical"
	"github.com/abjelosevic88/pocket-homelab-calendar/internal/store"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// ---- Video meetings (Core catalog service "meetings" + Direct fallback) ----

func (s *Server) integrationMode(st store.Settings, id string) string {
	switch m := st.Overlays[id]; m {
	case modeCore, modeDirect, modeOff:
		return m
	}
	if id == "meetings" {
		if st.OverlayURLs[id] != "" {
			return modeDirect
		}
		if s.core.Configured() {
			return modeCore
		}
		if s.cfg.MeetingBaseURL != "" {
			return modeDirect
		}
		return modeOff
	}
	if st.OverlayTokens[id] {
		return modeDirect
	}
	if s.core.Configured() {
		return modeCore
	}
	return modeOff
}

// meetingBaseURL returns the configured video meetings server base URL for u,
// or "" if none is configured or switched off.
func (s *Server) meetingBaseURL(ctx context.Context, u *store.User) (string, string) {
	if u == nil {
		return "", ""
	}
	st, _ := s.store.GetSettings(ctx, u.ID)
	switch s.integrationMode(st, "meetings") {
	case modeOff:
		return "", "Video meetings are switched off in Settings → From your apps"
	case modeDirect:
		base := core.NormalizeMeetingBase(firstNonEmpty(st.OverlayURLs["meetings"], s.cfg.MeetingBaseURL))
		if base == "" {
			return "", "Set your meeting server address in Settings → From your apps"
		}
		return base, ""
	default: // core
		if !s.core.Configured() {
			if base := core.NormalizeMeetingBase(s.cfg.MeetingBaseURL); base != "" {
				return base, ""
			}
			return "", "There is no Pocket Core on this box; set a Direct meeting server URL in Settings"
		}
		base, err := s.core.MeetingURLFor(ctx, u.Email)
		if err != nil {
			var le *core.LinkError
			if errors.As(err, &le) {
				if le.Reason == "target_missing" {
					return "", "Add a Video meetings service in Pocket Core (Services → Video meetings)"
				}
				return "", firstNonEmpty(linkReason("Video meetings", le.Reason), le.Reason)
			}
			return "", err.Error()
		}
		base = core.NormalizeMeetingBase(base)
		if base == "" {
			return "", "The Video meetings service in Pocket Core has no valid https:// address"
		}
		return base, ""
	}
}

func (s *Server) newMeetingURL(ctx context.Context, u *store.User, title string) (string, error) {
	base, why := s.meetingBaseURL(ctx, u)
	if base == "" {
		return "", errors.New(firstNonEmpty(why, "no video meeting server configured"))
	}
	u2 := core.NewMeetingURL(base, title)
	if u2 == "" {
		return "", errors.New("could not build a video meeting link")
	}
	return u2, nil
}

func (s *Server) handleNewMeeting(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Title string `json:"title"`
	}
	_ = decode(r, &in)
	link, err := s.newMeetingURL(r.Context(), userFrom(r.Context()), in.Title)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": link})
}

// ---- Pocket Mail connection (Core mail:send + Direct fallback) ----

func (s *Server) mailSiblingFor(ctx context.Context, u *store.User) (*sibling, string, error) {
	if u == nil {
		return nil, "no_user", errors.New("no user")
	}
	st, _ := s.store.GetSettings(ctx, u.ID)
	switch s.integrationMode(st, "mail") {
	case modeOff:
		return nil, "off_local", errors.New("Pocket Mail is switched off in Settings → From your apps")
	case modeDirect:
		token := s.store.UserSetting(ctx, u.ID, "overlay.token.mail")
		base := strings.TrimRight(strings.TrimSpace(st.OverlayURLs["mail"]), "/")
		if base == "" || token == "" {
			return nil, "direct_incomplete", errors.New("a direct connection needs Pocket Mail's address and an API token")
		}
		return &sibling{base: base, token: token, public: base}, "", nil
	default:
		if !s.core.Configured() {
			return nil, "no_core", errors.New("there is no Pocket Core on this box")
		}
		tok, err := s.core.ActAs(ctx, u.Email, "mail", "mail:send")
		if err != nil {
			var le *core.LinkError
			if errors.As(err, &le) {
				return nil, le.Reason, errors.New(firstNonEmpty(linkReason("Pocket Mail", le.Reason), le.Reason))
			}
			return nil, "core_err", err
		}
		return &sibling{base: strings.TrimRight(tok.URL, "/"), token: tok.AccessToken, public: strings.TrimRight(firstNonEmpty(tok.PublicURL, tok.URL), "/")}, "", nil
	}
}

func (s *Server) handleIntegrations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	st, _ := s.store.GetSettings(ctx, u.ID)

	meetMode := s.integrationMode(st, "meetings")
	meetStatus, meetDetail, meetURL := "off", "", ""
	if meetMode != modeOff {
		base, why := s.meetingBaseURL(ctx, u)
		if base != "" {
			meetStatus, meetURL = "ok", base
		} else {
			meetStatus, meetDetail = "error", why
		}
	}

	mailMode := s.integrationMode(st, "mail")
	mailStatus, mailDetail := "off", ""
	switch mailMode {
	case modeDirect:
		if st.OverlayURLs["mail"] != "" && st.OverlayTokens["mail"] {
			mailStatus = "ok"
		} else {
			mailStatus, mailDetail = "error", "needs Pocket Mail's address and an API token"
		}
	case modeCore:
		if !s.core.Configured() {
			mailStatus, mailDetail = "error", "there is no Pocket Core on this box"
		} else if on, reason := s.core.LinkOn(ctx, u.Email, "mail", "mail:send"); on {
			mailStatus = "ok"
		} else {
			mailStatus, mailDetail = "error", firstNonEmpty(linkReason("Pocket Mail", reason), reason)
		}
	}

	writeJSON(w, http.StatusOK, []map[string]any{
		{
			"id": "meetings", "name": "Video meetings", "app": "Meeting server",
			"description": "Generate hard-to-guess video meeting room links on your Jitsi or meeting server (configured once in Pocket Core → Services → Video meetings).",
			"mode": meetMode, "status": meetStatus, "detail": meetDetail,
			"url": firstNonEmpty(st.OverlayURLs["meetings"], s.cfg.MeetingBaseURL), "resolved_url": meetURL,
			"needs_token": false,
		},
		{
			"id": "mail", "name": "Email invitations (iMIP)", "app": "Pocket Mail",
			"description": "Send .ics invitations, updates and cancellations to external guests through your own Pocket Mail account.",
			"mode": mailMode, "status": mailStatus, "detail": mailDetail,
			"url": st.OverlayURLs["mail"], "has_token": st.OverlayTokens["mail"],
			"needs_token": true,
		},
	})
}

func (s *Server) handleSaveIntegration(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	id := chi.URLParam(r, "id")
	if id != "meetings" && id != "mail" {
		writeErr(w, http.StatusNotFound, "unknown integration")
		return
	}
	var in struct {
		Mode  *string `json:"mode"`
		URL   *string `json:"url"`
		Token *string `json:"token"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if in.Mode != nil {
		switch *in.Mode {
		case modeCore, modeDirect, modeOff:
		default:
			writeErr(w, http.StatusBadRequest, "mode must be core, direct or off")
			return
		}
		_ = s.store.SetUserSetting(ctx, u.ID, "overlay.mode."+id, *in.Mode)
	}
	if in.URL != nil {
		v := strings.TrimRight(strings.TrimSpace(*in.URL), "/")
		if id == "meetings" && v != "" && core.NormalizeMeetingBase(v) == "" {
			writeErr(w, http.StatusBadRequest, "the meeting server address must start with https:// or http://")
			return
		}
		_ = s.store.SetUserSetting(ctx, u.ID, "overlay.url."+id, v)
	}
	if in.Token != nil && id == "mail" {
		_ = s.store.SetUserSetting(ctx, u.ID, "overlay.token.mail", strings.TrimSpace(*in.Token))
	}
	go s.reportModes(context.WithoutCancel(ctx))
	s.handleIntegrations(w, r)
}

// ---- Outbound iMIP (durable pocket_actions → Pocket Mail mail:send) ----

type imipRecipient struct {
	Name string `json:"name,omitempty"`
	Addr string `json:"addr"`
}

type imipSendPayload struct {
	Method    string          `json:"method"` // REQUEST | CANCEL
	UID       string          `json:"uid"`
	From      string          `json:"from"`
	To        []imipRecipient `json:"to"`
	Subject   string          `json:"subject"`
	BodyText  string          `json:"body_text"`
	BodyHTML  string          `json:"body_html"`
	ICS       string          `json:"ics"`
}

func (s *Server) pokeIMIP() {
	select {
	case s.imipPoke <- struct{}{}:
	default:
	}
}

func (s *Server) imipActionLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		s.drainIMIPActions(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.imipPoke:
		}
	}
}

func (s *Server) drainIMIPActions(ctx context.Context) {
	s.imipMu.Lock()
	defer s.imipMu.Unlock()
	actions, err := core.PendingActions(ctx, s.store.DB, 0)
	if err != nil {
		return
	}
	for _, a := range actions {
		if a.Kind != "imip.send" {
			continue
		}
		if err := s.runIMIPAction(ctx, a); err != nil {
			s.log.Warn("imip send will retry", "action", a.ID, "user", a.UserID, "err", err)
			_ = core.RetryAction(ctx, s.store.DB, a, err)
		}
	}
}

func (s *Server) runIMIPAction(ctx context.Context, a core.Action) error {
	var p imipSendPayload
	if err := json.Unmarshal(a.Payload, &p); err != nil || len(p.To) == 0 || p.ICS == "" {
		return core.FinishAction(ctx, s.store.DB, a)
	}
	u, err := s.store.GetUser(ctx, a.UserID)
	if err != nil {
		return core.FinishAction(ctx, s.store.DB, a)
	}
	sib, reason, err := s.mailSiblingFor(ctx, u)
	if err != nil {
		// If Pocket Mail is not installed/configured or switched off locally, don't
		// jam the user's queue forever; transient Core/network errors retry.
		switch reason {
		case "off_local", "no_core", "direct_incomplete", "target_missing", "not_offered", "not_in_audience", "off_person":
			s.log.Info("imip send skipped", "action", a.ID, "user", u.Email, "reason", reason)
			return core.FinishAction(ctx, s.store.DB, a)
		}
		return err
	}
	reqBody := map[string]any{
		"from":            p.From,
		"to":              p.To,
		"subject":         p.Subject,
		"body_text":       p.BodyText,
		"body_html":       p.BodyHTML,
		"calendar_ics":    p.ICS,
		"calendar_method": p.Method,
	}
	raw, _ := json.Marshal(reqBody)
	tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, sib.base+"/api/v1/send", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+sib.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "calendar-imip-"+a.ID)
	res, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return core.FinishAction(ctx, s.store.DB, a)
	}
	// Permanent 4xx (e.g. user has no mail account yet in Pocket Mail -> 409)
	if res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusConflict || res.StatusCode == http.StatusUnprocessableEntity {
		s.log.Warn("imip send refused by Pocket Mail", "action", a.ID, "status", res.StatusCode, "body", string(body))
		return core.FinishAction(ctx, s.store.DB, a)
	}
	return fmt.Errorf("pocket mail HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
}

func (s *Server) imipActionHealth(ctx context.Context) (pending, retrying int) {
	_ = s.store.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM pocket_actions WHERE done_at = 0`).Scan(&pending)
	_ = s.store.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM pocket_actions WHERE done_at = 0 AND attempts > 0`).Scan(&retrying)
	return pending, retrying
}

// buildITIP builds an RFC 5546 VCALENDAR (METHOD:REQUEST or METHOD:CANCEL)
// from an event's stored ICS. Timed non-recurring events are written in UTC so
// Gmail, Outlook and Apple Mail always display the exact instant without
// needing a VTIMEZONE block.
func buildITIP(method string, res *ical.Resource, organizer ical.Attendee, recipients []ical.Attendee, loc *time.Location) string {
	method = strings.ToUpper(strings.TrimSpace(method))
	cal := ical.NewCalendar()
	cal.SetRaw("METHOD", method)
	// Keep any VTIMEZONE components if present (for recurring events with TZID).
	if res.Cal != nil {
		for _, tz := range res.Cal.ChildrenNamed("VTIMEZONE") {
			cal.Children = append(cal.Children, cloneComp(tz))
		}
	}
	ev := res.MasterEvent()
	comp := cloneComp(res.Master)
	comp.RemoveChildren("VALARM")
	if !ev.AllDay && ev.RRule == "" && len(ev.RDates) == 0 && !ev.Start.IsZero() {
		comp.Set(ical.UTCProperty("DTSTART", ev.Start))
		if !ev.End.IsZero() {
			comp.Remove("DURATION")
			comp.Set(ical.UTCProperty("DTEND", ev.End))
		}
	}
	if organizer.Email != "" {
		p := ical.Property{Name: "ORGANIZER", Value: "mailto:" + organizer.Email}
		if organizer.Name != "" {
			p.SetParam("CN", organizer.Name)
		}
		comp.Set(p)
	}
	if method == "CANCEL" {
		comp.SetRaw("STATUS", "CANCELLED")
		ical.Touch(comp)
		if len(recipients) > 0 {
			comp.Remove("ATTENDEE")
			for _, a := range recipients {
				p := ical.Property{Name: "ATTENDEE", Value: "mailto:" + a.Email}
				if a.Name != "" {
					p.SetParam("CN", a.Name)
				}
				p.SetParam("ROLE", firstNonEmpty(a.Role, "REQ-PARTICIPANT"))
				comp.Props = append(comp.Props, p)
			}
		}
	}
	cal.Children = append(cal.Children, comp)
	return cal.String()
}

func imipEmailBodies(method string, ev *ical.Event, org ical.Attendee, loc *time.Location) (subject, text, htmlBody string) {
	title := firstNonEmpty(ev.Summary, "Meeting")
	when := formatInviteWhen(ev, loc)
	orgName := firstNonEmpty(org.Name, org.Email)
	switch method {
	case "CANCEL":
		subject = "Cancelled: " + title
	default:
		if ev.Sequence > 1 {
			subject = "Updated invitation: " + title
		} else {
			subject = "Invitation: " + title
		}
	}
	var tb strings.Builder
	if method == "CANCEL" {
		fmt.Fprintf(&tb, "%s cancelled: %s\n", orgName, title)
	} else {
		fmt.Fprintf(&tb, "%s invited you to: %s\n", orgName, title)
	}
	fmt.Fprintf(&tb, "When: %s\n", when)
	if ev.Conference != "" {
		fmt.Fprintf(&tb, "Video meeting: %s\n", ev.Conference)
	}
	if ev.Location != "" && ev.Location != ev.Conference {
		fmt.Fprintf(&tb, "Where: %s\n", ev.Location)
	}
	if strings.TrimSpace(ev.Description) != "" {
		fmt.Fprintf(&tb, "\n%s\n", strings.TrimSpace(ev.Description))
	}

	var hb strings.Builder
	hb.WriteString(`<div style="font-family:system-ui,-apple-system,sans-serif;line-height:1.5;color:#111">`)
	if method == "CANCEL" {
		fmt.Fprintf(&hb, `<p><strong>%s</strong> cancelled <strong>%s</strong>.</p>`, html.EscapeString(orgName), html.EscapeString(title))
	} else {
		fmt.Fprintf(&hb, `<p><strong>%s</strong> invited you to <strong>%s</strong>.</p>`, html.EscapeString(orgName), html.EscapeString(title))
	}
	fmt.Fprintf(&hb, `<p><strong>When:</strong> %s`, html.EscapeString(when))
	if ev.Location != "" && ev.Location != ev.Conference {
		fmt.Fprintf(&hb, `<br><strong>Where:</strong> %s`, html.EscapeString(ev.Location))
	}
	hb.WriteString(`</p>`)
	if ev.Conference != "" && method != "CANCEL" {
		esc := html.EscapeString(ev.Conference)
		fmt.Fprintf(&hb, `<p><a href="%s" style="display:inline-block;padding:8px 14px;background:#2563eb;color:#fff;text-decoration:none;border-radius:6px;font-weight:600">Join video meeting</a><br><span style="font-size:12px;color:#555">%s</span></p>`, esc, esc)
	}
	if strings.TrimSpace(ev.Description) != "" {
		fmt.Fprintf(&hb, `<p style="white-space:pre-wrap;color:#333">%s</p>`, html.EscapeString(strings.TrimSpace(ev.Description)))
	}
	hb.WriteString(`</div>`)
	return subject, tb.String(), hb.String()
}

func formatInviteWhen(ev *ical.Event, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	if ev.AllDay {
		return ev.Start.Format("Mon, 2 Jan 2006") + " (all day)"
	}
	st := ev.Start.In(loc)
	en := ev.End.In(loc)
	zone := st.Format("MST")
	if st.Format("2006-01-02") == en.Format("2006-01-02") {
		return fmt.Sprintf("%s, %s – %s (%s)", st.Format("Mon, 2 Jan 2006"), st.Format("15:04"), en.Format("15:04"), zone)
	}
	return fmt.Sprintf("%s %s – %s %s (%s)", st.Format("Mon, 2 Jan 2006"), st.Format("15:04"), en.Format("Mon, 2 Jan 2006"), en.Format("15:04"), zone)
}

func eventChangedForInvite(a, b *ical.Event) bool {
	if a == nil || b == nil {
		return true
	}
	return a.Summary != b.Summary ||
		!a.Start.Equal(b.Start) ||
		!a.End.Equal(b.End) ||
		a.AllDay != b.AllDay ||
		a.Location != b.Location ||
		a.Conference != b.Conference ||
		a.Description != b.Description ||
		a.RRule != b.RRule ||
		a.Status != b.Status
}

// imipSendHook returns a transaction hook that queues durable pocket_actions
// for external attendees (people without a local Calendar account) on local
// calendars. Never fires for synced remote calendars or iMIP/RSVP writes.
func (s *Server) imipSendHook(ctx context.Context, actor *store.User, cal *store.Calendar, before *ical.Resource, afterICS string, deleted bool, source string) store.Hook {
	if actor == nil || cal == nil || cal.Kind != "local" || source == "imip" || source == "rsvp" {
		return nil
	}
	loc := s.loc(ctx, actor.ID)
	org := ical.Attendee{Email: actor.Email, Name: actor.Name}

	var payloads []imipSendPayload
	isExternal := func(email string) bool {
		email = strings.ToLower(strings.TrimSpace(email))
		if email == "" || strings.EqualFold(email, actor.Email) {
			return false
		}
		return s.store.UserIDByEmail(ctx, email) == 0
	}

	if deleted {
		if before == nil || before.Master == nil {
			return nil
		}
		ev := before.MasterEvent()
		if ev.Organizer != nil && !strings.EqualFold(ev.Organizer.Email, actor.Email) {
			return nil
		}
		var ext []ical.Attendee
		var rcpts []imipRecipient
		for _, a := range ev.Attendees {
			if isExternal(a.Email) {
				ext = append(ext, a)
				rcpts = append(rcpts, imipRecipient{Name: a.Name, Addr: a.Email})
			}
		}
		if len(rcpts) == 0 {
			return nil
		}
		ics := buildITIP("CANCEL", before, org, ext, loc)
		subj, text, htmlBody := imipEmailBodies("CANCEL", ev, org, loc)
		payloads = append(payloads, imipSendPayload{Method: "CANCEL", UID: ev.UID, From: actor.Email, To: rcpts, Subject: subj, BodyText: text, BodyHTML: htmlBody, ICS: ics})
	} else {
		after, err := ical.ParseResource(afterICS, loc)
		if err != nil || after.Master == nil {
			return nil
		}
		ev := after.MasterEvent()
		if ev.Organizer != nil && ev.Organizer.Email != "" {
			if !strings.EqualFold(ev.Organizer.Email, actor.Email) {
				return nil
			}
			org = *ev.Organizer
		}
		oldMap := map[string]ical.Attendee{}
		var beforeEv *ical.Event
		if before != nil && before.Master != nil {
			beforeEv = before.MasterEvent()
			for _, a := range beforeEv.Attendees {
				oldMap[strings.ToLower(a.Email)] = a
			}
		}
		newMap := map[string]ical.Attendee{}
		var toInvite []imipRecipient
		changed := beforeEv == nil || eventChangedForInvite(beforeEv, ev)
		for _, a := range ev.Attendees {
			k := strings.ToLower(a.Email)
			newMap[k] = a
			if !isExternal(k) {
				continue
			}
			_, existed := oldMap[k]
			if !existed || changed {
				toInvite = append(toInvite, imipRecipient{Name: a.Name, Addr: a.Email})
			}
		}
		if len(toInvite) > 0 {
			method := "REQUEST"
			if ev.Status == ical.StatusCancelled {
				method = "CANCEL"
			}
			ics := buildITIP(method, after, org, nil, loc)
			subj, text, htmlBody := imipEmailBodies(method, ev, org, loc)
			payloads = append(payloads, imipSendPayload{Method: method, UID: ev.UID, From: org.Email, To: toInvite, Subject: subj, BodyText: text, BodyHTML: htmlBody, ICS: ics})
		}
		// Send CANCEL to external attendees that were removed from the event.
		if before != nil && before.Master != nil {
			var removed []ical.Attendee
			var rcpts []imipRecipient
			for k, a := range oldMap {
				if _, still := newMap[k]; !still && isExternal(k) {
					removed = append(removed, a)
					rcpts = append(rcpts, imipRecipient{Name: a.Name, Addr: a.Email})
				}
			}
			if len(rcpts) > 0 {
				ics := buildITIP("CANCEL", before, org, removed, loc)
				subj, text, htmlBody := imipEmailBodies("CANCEL", beforeEv, org, loc)
				payloads = append(payloads, imipSendPayload{Method: "CANCEL", UID: beforeEv.UID, From: org.Email, To: rcpts, Subject: subj, BodyText: text, BodyHTML: htmlBody, ICS: ics})
			}
		}
	}

	if len(payloads) == 0 {
		return nil
	}
	return func(tx *sql.Tx) error {
		for _, p := range payloads {
			if _, err := core.QueueAction(ctx, tx, actor.ID, "imip.send", p); err != nil {
				return err
			}
		}
		return nil
	}
}

// ---- Inbound iMIP (POST /api/v1/events/imip, scope calendar:imip) ----

// handleIMIP processes an incoming iTIP/iMIP VCALENDAR for the authenticated
// user:
//   - METHOD:REPLY   -> updates an existing attendee's PARTSTAT on the user's event
//   - METHOD:REQUEST / PUBLISH -> upserts the invited event by UID in the user's calendar
//   - METHOD:CANCEL  -> marks the user's matching event cancelled
func (s *Server) handleIMIP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	var in struct {
		ICS        string `json:"ics"`
		Status     string `json:"status"` // optional PARTSTAT for REQUEST: ACCEPTED | TENTATIVE | DECLINED
		CalendarID *int64 `json:"calendar_id"`
		From       string `json:"from"` // optional SMTP From hint for REPLY matching
	}
	if err := decode(r, &in); err != nil || strings.TrimSpace(in.ICS) == "" {
		writeErr(w, http.StatusBadRequest, "ics is required")
		return
	}
	loc := s.loc(ctx, u.ID)
	res, err := ical.ParseResource(in.ICS, loc)
	if err != nil || res.Master == nil {
		writeErr(w, http.StatusBadRequest, "could not parse iCalendar event")
		return
	}
	method := strings.ToUpper(strings.TrimSpace(res.Cal.Value("METHOD")))
	if method == "" {
		method = "PUBLISH"
	}
	ev := res.MasterEvent()
	if ev.UID == "" {
		writeErr(w, http.StatusBadRequest, "the invitation has no UID")
		return
	}

	switch method {
	case "REPLY":
		s.handleIMIPReply(w, r, u, res, ev, strings.ToLower(strings.TrimSpace(in.From)))
	case "CANCEL":
		s.handleIMIPCancel(w, r, u, ev)
	default: // REQUEST | PUBLISH
		s.handleIMIPRequest(w, r, u, res, ev, strings.ToUpper(strings.TrimSpace(in.Status)), in.CalendarID)
	}
}

func (s *Server) handleIMIPReply(w http.ResponseWriter, r *http.Request, u *store.User, replyRes *ical.Resource, replyEv *ical.Event, fromHint string) {
	ctx := r.Context()
	row, err := s.store.FindEventByUIDForUser(ctx, u.ID, replyEv.UID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, map[string]any{"matched": false, "uid": replyEv.UID})
			return
		}
		s.fail(w, err, "find event")
		return
	}
	loc := s.calLoc(ctx, row.CalendarID)
	res, err := ical.ParseResource(row.ICS, loc)
	if err != nil || res.Master == nil {
		s.fail(w, err, "read event")
		return
	}
	// Pick the attendee from the REPLY VEVENT.
	var responder ical.Attendee
	for _, a := range replyEv.Attendees {
		if a.Email != "" && a.Status != "" {
			if fromHint == "" || strings.EqualFold(a.Email, fromHint) {
				responder = a
				break
			}
			if responder.Email == "" {
				responder = a
			}
		}
	}
	if responder.Email == "" {
		writeErr(w, http.StatusBadRequest, "the reply has no attendee status")
		return
	}
	status := strings.ToUpper(responder.Status)
	switch status {
	case "ACCEPTED", "DECLINED", "TENTATIVE", "NEEDS-ACTION":
	default:
		writeErr(w, http.StatusBadRequest, "unknown attendee status "+status)
		return
	}

	// Only update an attendee who is ALREADY on the event (least privilege).
	updated := false
	applyTo := func(c *ical.Component) {
		for i := range c.Props {
			if c.Props[i].Name != "ATTENDEE" {
				continue
			}
			email := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(c.Props[i].Value), "mailto:"), "MAILTO:"))
			if email != strings.ToLower(responder.Email) {
				continue
			}
			c.Props[i].SetParam("PARTSTAT", status)
			if responder.Name != "" && c.Props[i].Param("CN") == "" {
				c.Props[i].SetParam("CN", responder.Name)
			}
			updated = true
		}
		if updated {
			now := time.Now().UTC()
			c.Set(ical.UTCProperty("DTSTAMP", now))
			c.Set(ical.UTCProperty("LAST-MODIFIED", now))
		}
	}
	if !replyEv.RecurrenceID.IsZero() {
		key := ical.RecurrenceKey(replyEv.RecurrenceID, replyEv.AllDay)
		if ov, ok := res.Overrides[key]; ok {
			applyTo(ov)
		} else {
			applyTo(res.Master)
		}
	} else {
		for _, c := range res.Cal.ChildrenNamed("VEVENT") {
			applyTo(c)
		}
	}
	if !updated {
		writeJSON(w, http.StatusOK, map[string]any{"matched": false, "uid": replyEv.UID, "reason": "attendee not on event"})
		return
	}
	saved, _, err := s.store.SaveEvent(ctx, store.EventWrite{
		CalendarID: row.CalendarID, Href: row.Href, ICS: res.Cal.String(), Loc: loc, Source: "imip", Actor: u.ID,
	})
	if err != nil {
		s.fail(w, err, "save reply")
		return
	}
	s.touch()
	m := res.MasterEvent()
	verb := map[string]string{"ACCEPTED": "accepted", "DECLINED": "declined", "TENTATIVE": "might come to", "NEEDS-ACTION": "has not answered"}[status]
	s.notifyUser(ctx, u.ID, "invites", firstNonEmpty(responder.Name, responder.Email)+" "+verb+" "+m.Summary, whenText(m, s.loc(ctx, u.ID)), s.eventLink(saved.ID, ""))
	writeJSON(w, http.StatusOK, map[string]any{
		"matched": true, "event_id": saved.ID, "uid": saved.UID, "attendee": responder.Email, "status": status,
	})
}

func (s *Server) handleIMIPCancel(w http.ResponseWriter, r *http.Request, u *store.User, ev *ical.Event) {
	ctx := r.Context()
	row, err := s.store.FindEventByUIDForUser(ctx, u.ID, ev.UID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, map[string]any{"matched": false, "uid": ev.UID})
			return
		}
		s.fail(w, err, "find event")
		return
	}
	loc := s.calLoc(ctx, row.CalendarID)
	res, err := ical.ParseResource(row.ICS, loc)
	if err != nil || res.Master == nil {
		s.fail(w, err, "read event")
		return
	}
	status := ical.StatusCancelled
	ical.ApplyEvent(res.Master, ical.EventInput{Status: &status})
	saved, _, err := s.store.SaveEvent(ctx, store.EventWrite{
		CalendarID: row.CalendarID, Href: row.Href, ICS: res.Cal.String(), Loc: loc, Source: "imip", Actor: u.ID,
	})
	if err != nil {
		s.fail(w, err, "cancel event")
		return
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"matched": true, "event_id": saved.ID, "uid": saved.UID, "status": "cancelled"})
}

func (s *Server) handleIMIPRequest(w http.ResponseWriter, r *http.Request, u *store.User, incoming *ical.Resource, ev *ical.Event, partstat string, calID *int64) {
	ctx := r.Context()
	var cal *store.Calendar
	var existing *store.EventRow
	if row, err := s.store.FindEventByUIDForUser(ctx, u.ID, ev.UID); err == nil {
		existing = row
		cal, err = s.store.GetCalendar(ctx, row.CalendarID)
		if err != nil {
			s.fail(w, err, "calendar")
			return
		}
	} else {
		var err error
		cal, err = s.targetCalendar(ctx, u, calID)
		if err != nil {
			s.fail(w, err, "calendar")
			return
		}
	}
	// Strip METHOD before storing as a CalDAV calendar object (RFC 4791 forbids METHOD in CalDAV resources).
	stored := ical.NewCalendar()
	if incoming.Cal != nil {
		for _, tz := range incoming.Cal.ChildrenNamed("VTIMEZONE") {
			stored.Children = append(stored.Children, cloneComp(tz))
		}
	}
	comp := cloneComp(incoming.Master)
	if partstat != "" {
		foundSelf := false
		for i := range comp.Props {
			if comp.Props[i].Name != "ATTENDEE" {
				continue
			}
			email := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(comp.Props[i].Value), "mailto:"), "MAILTO:"))
			if email == strings.ToLower(u.Email) {
				comp.Props[i].SetParam("PARTSTAT", partstat)
				foundSelf = true
			}
		}
		if !foundSelf {
			p := ical.Property{Name: "ATTENDEE", Value: "mailto:" + u.Email}
			if u.Name != "" {
				p.SetParam("CN", u.Name)
			}
			p.SetParam("PARTSTAT", partstat)
			comp.Props = append(comp.Props, p)
		}
	}
	// Ensure conference URL is mirrored to CONFERENCE/URL/LOCATION if present.
	if ev.Conference != "" {
		conf := ev.Conference
		ical.ApplyEvent(comp, ical.EventInput{Conference: &conf})
	}
	stored.Children = append(stored.Children, comp)
	href := ""
	if existing != nil {
		href = existing.Href
	}
	saved, _, err := s.store.SaveEvent(ctx, store.EventWrite{
		CalendarID: cal.ID, Href: href, ICS: stored.String(), Loc: s.calLoc(ctx, cal.ID), Source: "imip", Actor: u.ID,
	})
	if err != nil {
		s.fail(w, err, "save invitation")
		return
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{
		"event_id": saved.ID, "id": saved.ID, "uid": saved.UID, "title": saved.Summary, "status": partstat,
	})
}
