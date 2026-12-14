package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/abjelosevic88/pocket-homelab-calendar/internal/caldav"
	"github.com/abjelosevic88/pocket-homelab-calendar/internal/ical"
	"github.com/abjelosevic88/pocket-homelab-calendar/internal/store"
)

// msGraph adapts Microsoft Graph to the sync engine, which thinks in
// CalDAV terms: a calendar is the href "/me/calendars/{id}", an event the
// href "/me/events/{id}" (immutable ids), its etag the Graph changeKey, and
// its data an iCalendar object built from the Graph event — a series master
// with its changed occurrences as overrides (RECURRENCE-ID) and its
// cancelled ones as EXDATEs.
//
// Writing goes field by field: the local object and what Graph has now are
// both turned into Graph fields and only the ones that differ are sent, so
// an edit does not rewrite a meeting's HTML body or send attendees updates
// for things that did not change. Attendees are never written from here.
// For a meeting someone else organised only the personal fields are sent
// (reminder, show as, categories), as in Outlook.
type msGraph struct {
	s    *Server
	acct int64
	loc  *time.Location // the person's zone: floating times and Outlook zones not known here
}

func (s *Server) newMSGraph(ctx context.Context, a *store.Account) *msGraph {
	return &msGraph{s: s, acct: a.ID, loc: s.loc(ctx, a.UserID)}
}

const (
	msCalPrefix   = "/me/calendars/"
	msEventPrefix = "/me/events/"
	msPrefer      = `IdType="ImmutableId", outlook.body-content-type="text"`
	msBatchSize   = 20
	// the UID Pocket gave an event it created, kept on the event over there
	msUIDProp     = "String {5f3c2e8a-9b1d-4c7e-a6f2-0d8b7e4a1c93} Name PocketCalendarUID"
	msEventFields = "id,changeKey,type,iCalUId,subject,body,start,end,originalStart,originalStartTimeZone,originalEndTimeZone," +
		"isAllDay,isCancelled,isOrganizer,isReminderOn,reminderMinutesBeforeStart,location,showAs,sensitivity,categories," +
		"organizer,attendees,recurrence,onlineMeeting,createdDateTime,lastModifiedDateTime,seriesMasterId"
)

func msEventHref(id string) string { return msEventPrefix + id }
func msEventID(href string) string { return strings.TrimPrefix(href, msEventPrefix) }
func msCalID(href string) string {
	return strings.TrimSuffix(strings.TrimPrefix(href, msCalPrefix), "/")
}

// qesc escapes an OData query value (%20 for spaces, not +).
func qesc(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

func msEventQuery() string {
	return "?$select=" + msEventFields + "&$expand=" + qesc("singleValueExtendedProperties($filter=id eq '"+msUIDProp+"')")
}

func msSeriesQuery() string {
	return "?$select=id,cancelledOccurrences&$expand=" + qesc("exceptionOccurrences($select="+msEventFields+")")
}

// ---------- Graph's JSON ----------

type msDateTime struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

type msEmail struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address,omitempty"`
}

type msRecurrence struct {
	Pattern struct {
		Type           string   `json:"type"`
		Interval       int      `json:"interval"`
		Month          int      `json:"month"`
		DayOfMonth     int      `json:"dayOfMonth"`
		DaysOfWeek     []string `json:"daysOfWeek"`
		FirstDayOfWeek string   `json:"firstDayOfWeek"`
		Index          string   `json:"index"`
	} `json:"pattern"`
	Range struct {
		Type                string `json:"type"`
		StartDate           string `json:"startDate"`
		EndDate             string `json:"endDate"`
		NumberOfOccurrences int    `json:"numberOfOccurrences"`
		RecurrenceTimeZone  string `json:"recurrenceTimeZone"`
	} `json:"range"`
}

type msEvent struct {
	ID                    string `json:"id"`
	ChangeKey             string `json:"changeKey"`
	Type                  string `json:"type"` // singleInstance | occurrence | exception | seriesMaster
	ICalUID               string `json:"iCalUId"`
	Subject               string `json:"subject"`
	Body                  struct{ ContentType, Content string }
	Start                 *msDateTime `json:"start"`
	End                   *msDateTime `json:"end"`
	OriginalStart         string      `json:"originalStart"`
	OriginalStartTimeZone string      `json:"originalStartTimeZone"`
	OriginalEndTimeZone   string      `json:"originalEndTimeZone"`
	IsAllDay              bool        `json:"isAllDay"`
	IsCancelled           bool        `json:"isCancelled"`
	IsOrganizer           bool        `json:"isOrganizer"`
	IsReminderOn          bool        `json:"isReminderOn"`
	ReminderMinutes       int         `json:"reminderMinutesBeforeStart"`
	Location              struct {
		DisplayName string `json:"displayName"`
	} `json:"location"`
	ShowAs      string   `json:"showAs"`
	Sensitivity string   `json:"sensitivity"`
	Categories  []string `json:"categories"`
	Organizer   *struct {
		EmailAddress msEmail `json:"emailAddress"`
	} `json:"organizer"`
	Attendees []struct {
		Type   string `json:"type"` // required | optional | resource
		Status struct {
			Response string `json:"response"`
		} `json:"status"`
		EmailAddress msEmail `json:"emailAddress"`
	} `json:"attendees"`
	Recurrence    *msRecurrence `json:"recurrence"`
	OnlineMeeting *struct {
		JoinURL string `json:"joinUrl"`
	} `json:"onlineMeeting"`
	Created              string    `json:"createdDateTime"`
	LastModified         string    `json:"lastModifiedDateTime"`
	SeriesMasterID       string    `json:"seriesMasterId"`
	CancelledOccurrences []string  `json:"cancelledOccurrences"`
	ExceptionOccurrences []msEvent `json:"exceptionOccurrences"`
	ExtProps             []struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	} `json:"singleValueExtendedProperties"`
}

func (ev *msEvent) uid() string {
	for _, p := range ev.ExtProps {
		if strings.EqualFold(p.ID, msUIDProp) && p.Value != "" {
			return p.Value
		}
	}
	return firstNonEmpty(ev.ICalUID, ev.ID)
}

// ---------- HTTP ----------

// msAPIError is an error answer from Graph.
type msAPIError struct {
	Status  int
	Code    string
	Message string
}

func (e *msAPIError) Error() string {
	msg := firstNonEmpty(e.Message, e.Code, fmt.Sprintf("HTTP %d", e.Status))
	if e.Status == http.StatusForbidden {
		msg += " (no permission)"
	}
	return "Microsoft: " + msg
}

func msError(status int, raw []byte) error {
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	switch {
	case status == http.StatusNotFound || status == http.StatusGone || e.Error.Code == "ErrorItemNotFound":
		return caldav.ErrNotFound
	case status == http.StatusPreconditionFailed || e.Error.Code == "ErrorIrresolvableConflict":
		return caldav.ErrPrecondition
	}
	return &msAPIError{Status: status, Code: e.Error.Code, Message: e.Error.Message}
}

func msRetryAfter(h http.Header, attempt int) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && s > 0 {
		if s > 60 {
			s = 60
		}
		return time.Duration(s) * time.Second
	}
	return time.Duration(2<<attempt) * time.Second
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// do sends one request to Graph (path under the API root, or a nextLink),
// signing in again once on a 401 and waiting out throttling.
func (g *msGraph) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	u := path
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		u = msAPI.Graph + path
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
	}
	force := false
	for attempt := 0; ; attempt++ {
		tok, err := g.s.msAccessToken(ctx, g.acct, force)
		if err != nil {
			return 0, nil, err
		}
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, rd)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Prefer", msPrefer)
		req.Header.Set("User-Agent", g.s.userAgent())
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := g.s.http.Do(req)
		if err != nil {
			return 0, nil, err
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		res.Body.Close()
		switch {
		case res.StatusCode == http.StatusUnauthorized && !force:
			force = true
			continue
		case res.StatusCode == http.StatusUnauthorized:
			return 0, nil, errMSReconnect
		case (res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable || res.StatusCode == http.StatusGatewayTimeout) && attempt < 4:
			if err := sleepCtx(ctx, msRetryAfter(res.Header, attempt)); err != nil {
				return 0, nil, err
			}
			continue
		}
		return res.StatusCode, raw, nil
	}
}

func (g *msGraph) getJSON(ctx context.Context, path string, v any) error {
	status, raw, err := g.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return msError(status, raw)
	}
	return json.Unmarshal(raw, v)
}

type msBatchAnswer struct {
	Status int
	Body   json.RawMessage
}

// batchGet runs GETs through $batch, 20 at a time, retrying throttled ones.
func (g *msGraph) batchGet(ctx context.Context, paths []string) ([]msBatchAnswer, error) {
	out := make([]msBatchAnswer, len(paths))
	for start := 0; start < len(paths); start += msBatchSize {
		end := min(start+msBatchSize, len(paths))
		todo := []int{}
		for i := start; i < end; i++ {
			todo = append(todo, i)
		}
		for round := 0; len(todo) > 0; round++ {
			type item struct {
				ID      string            `json:"id"`
				Method  string            `json:"method"`
				URL     string            `json:"url"`
				Headers map[string]string `json:"headers"`
			}
			reqs := []item{}
			for _, i := range todo {
				reqs = append(reqs, item{ID: strconv.Itoa(i), Method: "GET", URL: paths[i], Headers: map[string]string{"Prefer": msPrefer}})
			}
			status, raw, err := g.do(ctx, http.MethodPost, "/$batch", map[string]any{"requests": reqs})
			if err != nil {
				return nil, err
			}
			if status != http.StatusOK {
				return nil, msError(status, raw)
			}
			var res struct {
				Responses []struct {
					ID      string            `json:"id"`
					Status  int               `json:"status"`
					Headers map[string]string `json:"headers"`
					Body    json.RawMessage   `json:"body"`
				} `json:"responses"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return nil, fmt.Errorf("Microsoft: unreadable batch answer: %w", err)
			}
			var again []int
			wait := time.Duration(0)
			for _, r := range res.Responses {
				i, err := strconv.Atoi(r.ID)
				if err != nil || i < start || i >= end {
					continue
				}
				if (r.Status == http.StatusTooManyRequests || r.Status == http.StatusServiceUnavailable) && round < 4 {
					again = append(again, i)
					h := http.Header{}
					for k, v := range r.Headers {
						h.Set(k, v)
					}
					if d := msRetryAfter(h, round); d > wait {
						wait = d
					}
					continue
				}
				out[i] = msBatchAnswer{Status: r.Status, Body: r.Body}
			}
			todo = again
			if len(todo) > 0 {
				if err := sleepCtx(ctx, wait); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// ---------- calendars and listing ----------

var msColors = map[string]string{
	"lightBlue": "#a6d1f5", "lightGreen": "#87d28e", "lightOrange": "#fcab73", "lightGray": "#c0c0c0", "lightYellow": "#f4e06d",
	"lightTeal": "#5fd3c8", "lightPink": "#f0a3c9", "lightBrown": "#d4ac84", "lightRed": "#f27e7e",
}

// Calendars lists the account's calendars (the default one first).
func (g *msGraph) Calendars(ctx context.Context) ([]caldav.Calendar, error) {
	var out []caldav.Calendar
	next := "/me/calendars?$select=id,name,hexColor,color,canEdit,isDefaultCalendar&$top=100"
	for i := 0; next != "" && i < 50; i++ {
		var page struct {
			Value []struct {
				ID                string `json:"id"`
				Name              string `json:"name"`
				HexColor          string `json:"hexColor"`
				Color             string `json:"color"`
				CanEdit           bool   `json:"canEdit"`
				IsDefaultCalendar bool   `json:"isDefaultCalendar"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}
		if err := g.getJSON(ctx, next, &page); err != nil {
			return nil, err
		}
		for _, c := range page.Value {
			if c.ID == "" {
				continue
			}
			order := len(out) + 1
			if c.IsDefaultCalendar {
				order = 0
			}
			out = append(out, caldav.Calendar{Href: msCalPrefix + c.ID, Name: firstNonEmpty(c.Name, "Calendar"),
				Color: firstNonEmpty(c.HexColor, msColors[c.Color]), Components: []string{"VEVENT"}, ReadOnly: !c.CanEdit, Order: order})
		}
		next = page.Next
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Order < out[j].Order })
	return out, nil
}

// Collection has no ctag or sync token on Graph: every sync lists.
func (g *msGraph) Collection(ctx context.Context, href string) (*caldav.Calendar, error) {
	return &caldav.Calendar{Href: href}, nil
}

// Sync is not offered (Graph's delta works on expanded occurrences only).
func (g *msGraph) Sync(ctx context.Context, href, token string) ([]caldav.Change, string, error) {
	return nil, "", caldav.ErrInvalidToken
}

// ListEvents lists the calendar's events (single ones and series masters)
// with their changeKeys.
func (g *msGraph) ListEvents(ctx context.Context, href string) ([]caldav.Change, error) {
	var out []caldav.Change
	next := msCalPrefix + url.PathEscape(msCalID(href)) + "/events?$select=id,changeKey&$top=500"
	for i := 0; next != ""; i++ {
		if i > 2000 {
			return nil, errors.New("Microsoft: the event listing does not end")
		}
		var page struct {
			Value []struct {
				ID        string `json:"id"`
				ChangeKey string `json:"changeKey"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}
		if err := g.getJSON(ctx, next, &page); err != nil {
			return nil, err
		}
		for _, ev := range page.Value {
			if ev.ID != "" {
				out = append(out, caldav.Change{Href: msEventHref(ev.ID), ETag: ev.ChangeKey})
			}
		}
		next = page.Next
	}
	return out, nil
}

func (g *msGraph) ListETags(ctx context.Context, href string) ([]caldav.Change, error) {
	return g.ListEvents(ctx, href)
}

// fetch reads events by id, with their changed and cancelled occurrences
// when they are series. Gone ones are missing from the map.
func (g *msGraph) fetch(ctx context.Context, ids []string) (map[string]*msEvent, error) {
	paths := make([]string, len(ids))
	for i, id := range ids {
		paths[i] = msEventPrefix + url.PathEscape(id) + msEventQuery()
	}
	answers, err := g.batchGet(ctx, paths)
	if err != nil {
		return nil, err
	}
	out := map[string]*msEvent{}
	var series []string
	for i, a := range answers {
		switch {
		case a.Status == http.StatusOK:
			var ev msEvent
			if err := json.Unmarshal(a.Body, &ev); err != nil || ev.ID == "" {
				return nil, fmt.Errorf("Microsoft: unreadable event %s", ids[i])
			}
			out[ids[i]] = &ev
			if ev.Type == "seriesMaster" {
				series = append(series, ids[i])
			}
		case a.Status == http.StatusNotFound || a.Status == http.StatusGone:
		default:
			return nil, msError(a.Status, a.Body)
		}
	}
	if len(series) == 0 {
		return out, nil
	}
	paths = make([]string, len(series))
	for i, id := range series {
		paths[i] = msEventPrefix + url.PathEscape(id) + msSeriesQuery()
	}
	if answers, err = g.batchGet(ctx, paths); err != nil {
		return nil, err
	}
	for i, a := range answers {
		if a.Status != http.StatusOK {
			if a.Status == http.StatusNotFound || a.Status == http.StatusGone {
				delete(out, series[i])
				continue
			}
			return nil, msError(a.Status, a.Body)
		}
		var extra msEvent
		if err := json.Unmarshal(a.Body, &extra); err != nil {
			return nil, fmt.Errorf("Microsoft: unreadable series %s", series[i])
		}
		ev := out[series[i]]
		ev.CancelledOccurrences, ev.ExceptionOccurrences = extra.CancelledOccurrences, extra.ExceptionOccurrences
	}
	return out, nil
}

func (g *msGraph) fetchOne(ctx context.Context, id string) (*msEvent, error) {
	m, err := g.fetch(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	ev := m[id]
	if ev == nil {
		return nil, caldav.ErrNotFound
	}
	return ev, nil
}

func (g *msGraph) resource(ev *msEvent) caldav.Resource {
	return caldav.Resource{Href: msEventHref(ev.ID), ETag: ev.ChangeKey, Data: g.toCalendar(ev).String()}
}

func (g *msGraph) Multiget(ctx context.Context, collection string, hrefs []string) ([]caldav.Resource, error) {
	ids := make([]string, len(hrefs))
	for i, h := range hrefs {
		ids[i] = msEventID(h)
	}
	evs, err := g.fetch(ctx, ids)
	if err != nil {
		return nil, err
	}
	var out []caldav.Resource
	for _, id := range ids {
		if ev := evs[id]; ev != nil {
			out = append(out, g.resource(ev))
		}
	}
	return out, nil
}

func (g *msGraph) Get(ctx context.Context, href string) (*caldav.Resource, error) {
	ev, err := g.fetchOne(ctx, msEventID(href))
	if err != nil {
		return nil, err
	}
	r := g.resource(ev)
	return &r, nil
}

// ---------- Graph → iCalendar ----------

// msTime reads a Graph dateTimeTimeZone (UTC unless a zone is named).
func (g *msGraph) msTime(d *msDateTime) time.Time {
	if d == nil || d.DateTime == "" {
		return time.Time{}
	}
	z := time.UTC
	if d.TimeZone != "" && d.TimeZone != "UTC" {
		if l, err := ical.LoadZone(d.TimeZone); err == nil {
			z = l
		}
	}
	v := d.DateTime
	if i := strings.IndexByte(v, '.'); i > 0 {
		v = v[:i]
	}
	t, err := time.ParseInLocation("2006-01-02T15:04:05", v, z)
	if err != nil {
		return time.Time{}
	}
	return t
}

// msDay is the calendar day of an all-day start or end: Graph gives
// midnight in the zone it was asked for; anything else is read in the
// event's own zone.
func (g *msGraph) msDay(d *msDateTime, zone *time.Location) time.Time {
	t := g.msTime(d)
	if t.IsZero() {
		return t
	}
	if t.Hour() != 0 || t.Minute() != 0 {
		t = t.In(zone)
	}
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, zone)
}

// msZone is the event's zone: its Outlook zone when known, else the person's.
func (g *msGraph) msZone(name string) *time.Location {
	if name != "" && !strings.HasPrefix(name, "tzone://") {
		if z, err := ical.LoadZone(name); err == nil {
			return z
		}
	}
	if strings.EqualFold(name, "tzone://Microsoft/Utc") {
		return time.UTC
	}
	return g.loc
}

func parseGraphStamp(v string) time.Time {
	if v == "" {
		return time.Time{}
	}
	for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.9999999", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(l, v); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

var (
	htmlDrop  = regexp.MustCompile(`(?is)<(head|style|script)[^>]*>.*?</(head|style|script)>`)
	htmlBreak = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|tr|li|h[1-6]|table)>`)
	htmlTag   = regexp.MustCompile(`(?s)<[^>]*>`)
	manyLines = regexp.MustCompile(`\n{3,}`)
)

// msBodyText is the event's body as plain text.
func msBodyText(contentType, content string) string {
	if strings.EqualFold(contentType, "html") {
		content = htmlDrop.ReplaceAllString(content, "")
		content = htmlBreak.ReplaceAllString(content, "\n")
		content = htmlTag.ReplaceAllString(content, "")
		content = html.UnescapeString(content)
		content = strings.ReplaceAll(content, " ", " ")
	}
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")
	lines := strings.Split(content, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.TrimSpace(manyLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

var msDays = map[string]string{"sunday": "SU", "monday": "MO", "tuesday": "TU", "wednesday": "WE", "thursday": "TH", "friday": "FR", "saturday": "SA"}
var msIndex = map[string]int{"first": 1, "second": 2, "third": 3, "fourth": 4, "last": -1}

// msRRule turns a Graph recurrence into an RRULE ("" when it cannot be read).
func msRRule(r *msRecurrence, zone *time.Location, allDay bool) string {
	if r == nil {
		return ""
	}
	p := r.Pattern
	n := max(p.Interval, 1)
	var parts []string
	days := func() string {
		var d []string
		for _, x := range p.DaysOfWeek {
			if v, ok := msDays[strings.ToLower(x)]; ok {
				d = append(d, v)
			}
		}
		return strings.Join(d, ",")
	}
	setpos := func() string {
		if i, ok := msIndex[strings.ToLower(p.Index)]; ok {
			return strconv.Itoa(i)
		}
		return "1"
	}
	switch p.Type {
	case "daily":
		parts = append(parts, "FREQ=DAILY")
	case "weekly":
		parts = append(parts, "FREQ=WEEKLY")
		if d := days(); d != "" {
			parts = append(parts, "BYDAY="+d)
		}
		if w, ok := msDays[strings.ToLower(p.FirstDayOfWeek)]; ok {
			parts = append(parts, "WKST="+w)
		}
	case "absoluteMonthly":
		parts = append(parts, "FREQ=MONTHLY")
		if p.DayOfMonth > 0 {
			parts = append(parts, "BYMONTHDAY="+strconv.Itoa(p.DayOfMonth))
		}
	case "relativeMonthly":
		parts = append(parts, "FREQ=MONTHLY", "BYDAY="+days(), "BYSETPOS="+setpos())
	case "absoluteYearly":
		parts = append(parts, "FREQ=YEARLY")
		if p.Month > 0 {
			parts = append(parts, "BYMONTH="+strconv.Itoa(p.Month))
		}
		if p.DayOfMonth > 0 {
			parts = append(parts, "BYMONTHDAY="+strconv.Itoa(p.DayOfMonth))
		}
	case "relativeYearly":
		parts = append(parts, "FREQ=YEARLY")
		if p.Month > 0 {
			parts = append(parts, "BYMONTH="+strconv.Itoa(p.Month))
		}
		parts = append(parts, "BYDAY="+days(), "BYSETPOS="+setpos())
	default:
		return ""
	}
	if n > 1 {
		parts = append(parts[:1], append([]string{"INTERVAL=" + strconv.Itoa(n)}, parts[1:]...)...)
	}
	switch r.Range.Type {
	case "numbered":
		if r.Range.NumberOfOccurrences > 0 {
			parts = append(parts, "COUNT="+strconv.Itoa(r.Range.NumberOfOccurrences))
		}
	case "endDate":
		if d, err := time.ParseInLocation("2006-01-02", r.Range.EndDate, zone); err == nil {
			if allDay {
				parts = append(parts, "UNTIL="+d.Format("20060102"))
			} else {
				parts = append(parts, "UNTIL="+d.Add(24*time.Hour-time.Second).UTC().Format("20060102T150405Z"))
			}
		}
	}
	return strings.Join(parts, ";")
}

// occurrenceDay reads the day out of a cancelledOccurrences entry
// ("OID.<master id>.2026-12-15").
func occurrenceDay(oid string, zone *time.Location) (time.Time, bool) {
	i := strings.LastIndexByte(oid, '.')
	if i < 0 {
		return time.Time{}, false
	}
	d, err := time.ParseInLocation("2006-01-02", oid[i+1:], zone)
	return d, err == nil
}

var msBusy = map[string]string{"free": "FREE", "tentative": "TENTATIVE", "busy": "BUSY", "oof": "OOF", "workingElsewhere": "WORKINGELSEWHERE"}
var msPartstat = map[string]string{"accepted": "ACCEPTED", "declined": "DECLINED", "tentativelyAccepted": "TENTATIVE", "organizer": "ACCEPTED"}

func mailtoProp(name string, e msEmail) ical.Property {
	p := ical.Property{Name: name, Value: "mailto:" + e.Address}
	if e.Name != "" {
		p.SetParam("CN", e.Name)
	}
	return p
}

// toCalendar builds the iCalendar object of a Graph event (a series with its
// overrides).
func (g *msGraph) toCalendar(ev *msEvent) *ical.Component {
	cal := ical.NewCalendar()
	zone := g.msZone(ev.OriginalStartTimeZone)
	uid := ev.uid()
	master := g.toVEvent(ev, uid, zone, nil)
	cal.Children = append(cal.Children, master)
	if ev.Type == "seriesMaster" {
		start := g.msTime(ev.Start).In(zone)
		for _, oid := range ev.CancelledOccurrences {
			d, ok := occurrenceDay(oid, zone)
			if !ok {
				continue
			}
			if ev.IsAllDay {
				master.Props = append(master.Props, ical.Property{Name: "EXDATE", Params: []ical.Param{{Name: "VALUE", Values: []string{"DATE"}}}, Value: d.Format("20060102")})
			} else {
				t := time.Date(d.Year(), d.Month(), d.Day(), start.Hour(), start.Minute(), start.Second(), 0, zone)
				master.Props = append(master.Props, ical.MomentProperty("EXDATE", t, false, ical.ZoneName(zone)))
			}
		}
		exc := append([]msEvent(nil), ev.ExceptionOccurrences...)
		sort.SliceStable(exc, func(i, j int) bool { return exc[i].OriginalStart < exc[j].OriginalStart })
		for i := range exc {
			x := &exc[i]
			if x.OriginalStart == "" {
				continue
			}
			cal.Children = append(cal.Children, g.toVEvent(x, uid, zone, ev))
		}
	}
	return cal
}

func (g *msGraph) toVEvent(ev *msEvent, uid string, zone *time.Location, master *msEvent) *ical.Component {
	c := &ical.Component{Name: "VEVENT"}
	c.SetRaw("UID", uid)
	mod := parseGraphStamp(ev.LastModified)
	if mod.IsZero() {
		mod = time.Now().UTC()
	}
	c.Set(ical.UTCProperty("DTSTAMP", mod))
	if cr := parseGraphStamp(ev.Created); !cr.IsZero() {
		c.Set(ical.UTCProperty("CREATED", cr))
	}
	c.Set(ical.UTCProperty("LAST-MODIFIED", mod))
	tz := ical.ZoneName(zone)
	if master != nil {
		rid := parseGraphStamp(ev.OriginalStart).In(zone)
		if master.IsAllDay {
			c.Set(ical.MomentProperty("RECURRENCE-ID", time.Date(rid.Year(), rid.Month(), rid.Day(), 0, 0, 0, 0, zone), true, ""))
		} else {
			c.Set(ical.MomentProperty("RECURRENCE-ID", rid, false, tz))
		}
	}
	if ev.IsAllDay {
		st, en := g.msDay(ev.Start, zone), g.msDay(ev.End, zone)
		if !en.After(st) {
			en = st.AddDate(0, 0, 1)
		}
		c.Set(ical.MomentProperty("DTSTART", st, true, ""))
		c.Set(ical.MomentProperty("DTEND", en, true, ""))
	} else {
		st, en := g.msTime(ev.Start), g.msTime(ev.End)
		if en.Before(st) {
			en = st
		}
		c.Set(ical.MomentProperty("DTSTART", st, false, tz))
		c.Set(ical.MomentProperty("DTEND", en, false, tz))
	}
	if master == nil {
		if rule := msRRule(ev.Recurrence, zone, ev.IsAllDay); rule != "" {
			c.SetRaw("RRULE", rule)
		}
	}
	c.SetText("SUMMARY", ev.Subject)
	if body := msBodyText(ev.Body.ContentType, ev.Body.Content); body != "" {
		c.SetText("DESCRIPTION", body)
	}
	if ev.Location.DisplayName != "" {
		c.SetText("LOCATION", ev.Location.DisplayName)
	}
	if ev.IsCancelled {
		c.SetRaw("STATUS", "CANCELLED")
	} else {
		c.SetRaw("STATUS", "CONFIRMED")
	}
	if ev.ShowAs == "free" {
		c.SetRaw("TRANSP", "TRANSPARENT")
	} else {
		c.SetRaw("TRANSP", "OPAQUE")
	}
	if b, ok := msBusy[ev.ShowAs]; ok {
		c.SetRaw("X-MICROSOFT-CDO-BUSYSTATUS", b)
	}
	switch ev.Sensitivity {
	case "private", "personal":
		c.SetRaw("CLASS", "PRIVATE")
	case "confidential":
		c.SetRaw("CLASS", "CONFIDENTIAL")
	default:
		c.SetRaw("CLASS", "PUBLIC")
	}
	if len(ev.Categories) > 0 {
		vals := make([]string, len(ev.Categories))
		for i, v := range ev.Categories {
			vals[i] = ical.Escape(v)
		}
		c.SetRaw("CATEGORIES", strings.Join(vals, ","))
	}
	if len(ev.Attendees) > 0 {
		if ev.Organizer != nil && ev.Organizer.EmailAddress.Address != "" {
			c.Props = append(c.Props, mailtoProp("ORGANIZER", ev.Organizer.EmailAddress))
		}
		for _, a := range ev.Attendees {
			if a.EmailAddress.Address == "" {
				continue
			}
			p := mailtoProp("ATTENDEE", a.EmailAddress)
			switch a.Type {
			case "optional":
				p.SetParam("ROLE", "OPT-PARTICIPANT")
			case "resource":
				p.SetParam("ROLE", "NON-PARTICIPANT")
				p.SetParam("CUTYPE", "RESOURCE")
			default:
				p.SetParam("ROLE", "REQ-PARTICIPANT")
			}
			ps := msPartstat[a.Status.Response]
			if ps == "" {
				ps = "NEEDS-ACTION"
			}
			p.SetParam("PARTSTAT", ps)
			c.Props = append(c.Props, p)
		}
	}
	if ev.OnlineMeeting != nil && ev.OnlineMeeting.JoinURL != "" {
		c.SetRaw("X-MICROSOFT-SKYPETEAMSMEETINGURL", ev.OnlineMeeting.JoinURL)
	}
	if ev.IsReminderOn {
		a := &ical.Component{Name: "VALARM"}
		a.SetRaw("ACTION", "DISPLAY")
		a.SetRaw("TRIGGER", ical.FormatDuration(-time.Duration(max(ev.ReminderMinutes, 0))*time.Minute))
		a.SetText("DESCRIPTION", "Reminder")
		c.Children = append(c.Children, a)
	}
	return c
}

// ---------- iCalendar → Graph ----------

// msWireZone is the zone name sent to Graph (Windows names are the ones
// every Graph call takes).
func msWireZone(z *time.Location) string {
	n := ical.ZoneName(z)
	if w := ical.WindowsZone(n); w != "" {
		return w
	}
	return n
}

var msDaysBack = map[string]string{"SU": "sunday", "MO": "monday", "TU": "tuesday", "WE": "wednesday", "TH": "thursday", "FR": "friday", "SA": "saturday"}
var msIndexBack = map[int]string{1: "first", 2: "second", 3: "third", 4: "fourth", -1: "last"}

var errMSRule = errors.New("Outlook cannot store this repeat rule — use a simpler one (daily, weekly on some days, monthly or yearly on a date or a weekday like “second Tuesday”)")

// msRecurrenceOf turns an RRULE into a Graph recurrence.
func msRecurrenceOf(e *ical.Event, zone *time.Location, wireZone string) (map[string]any, error) {
	parts := map[string]string{}
	for _, kv := range strings.Split(e.RRule, ";") {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			parts[strings.ToUpper(strings.TrimSpace(k))] = strings.ToUpper(strings.TrimSpace(v))
		}
	}
	for k := range parts {
		switch k {
		case "FREQ", "INTERVAL", "BYDAY", "BYMONTHDAY", "BYMONTH", "BYSETPOS", "COUNT", "UNTIL", "WKST":
		default:
			return nil, errMSRule
		}
	}
	interval := 1
	if v := parts["INTERVAL"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, errMSRule
		}
		interval = n
	}
	start := e.Start.In(zone)
	// BYDAY: plain days, or one weekday with an ordinal (2TU, -1FR)
	var days []string
	ordinal := 0
	if v := parts["BYDAY"]; v != "" {
		for _, d := range strings.Split(v, ",") {
			d = strings.TrimSpace(d)
			if len(d) < 2 {
				return nil, errMSRule
			}
			day, ok := msDaysBack[d[len(d)-2:]]
			if !ok {
				return nil, errMSRule
			}
			if pre := d[:len(d)-2]; pre != "" {
				n, err := strconv.Atoi(strings.TrimPrefix(pre, "+"))
				if err != nil || (ordinal != 0 && ordinal != n) {
					return nil, errMSRule
				}
				ordinal = n
			}
			days = append(days, day)
		}
	}
	if v := parts["BYSETPOS"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || ordinal != 0 {
			return nil, errMSRule
		}
		ordinal = n
	}
	index := ""
	if ordinal != 0 {
		var ok bool
		if index, ok = msIndexBack[ordinal]; !ok {
			return nil, errMSRule
		}
	}
	single := func(key string, def int) (int, error) {
		v := parts[key]
		if v == "" {
			return def, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || strings.Contains(v, ",") || n < 1 {
			return 0, errMSRule
		}
		return n, nil
	}
	pattern := map[string]any{"interval": interval}
	weekday := strings.ToLower(start.Weekday().String())
	switch parts["FREQ"] {
	case "DAILY":
		if len(days) > 0 {
			if ordinal != 0 {
				return nil, errMSRule
			}
			pattern["type"], pattern["daysOfWeek"], pattern["firstDayOfWeek"] = "weekly", days, "monday"
			if interval != 1 {
				return nil, errMSRule
			}
		} else {
			pattern["type"] = "daily"
		}
	case "WEEKLY":
		if ordinal != 0 {
			return nil, errMSRule
		}
		if len(days) == 0 {
			days = []string{weekday}
		}
		wkst := "monday"
		if w, ok := msDaysBack[parts["WKST"]]; ok {
			wkst = w
		}
		pattern["type"], pattern["daysOfWeek"], pattern["firstDayOfWeek"] = "weekly", days, wkst
	case "MONTHLY":
		if parts["BYMONTH"] != "" {
			return nil, errMSRule
		}
		if ordinal != 0 || len(days) > 0 {
			if ordinal == 0 || len(days) == 0 || parts["BYMONTHDAY"] != "" {
				return nil, errMSRule
			}
			pattern["type"], pattern["daysOfWeek"], pattern["index"] = "relativeMonthly", days, index
		} else {
			d, err := single("BYMONTHDAY", start.Day())
			if err != nil {
				return nil, err
			}
			pattern["type"], pattern["dayOfMonth"] = "absoluteMonthly", d
		}
	case "YEARLY":
		m, err := single("BYMONTH", int(start.Month()))
		if err != nil || m > 12 {
			return nil, errMSRule
		}
		pattern["month"] = m
		if ordinal != 0 || len(days) > 0 {
			if ordinal == 0 || len(days) == 0 || parts["BYMONTHDAY"] != "" {
				return nil, errMSRule
			}
			pattern["type"], pattern["daysOfWeek"], pattern["index"] = "relativeYearly", days, index
		} else {
			d, err := single("BYMONTHDAY", start.Day())
			if err != nil {
				return nil, err
			}
			pattern["type"], pattern["dayOfMonth"] = "absoluteYearly", d
		}
	default:
		return nil, errMSRule
	}
	rng := map[string]any{"type": "noEnd", "startDate": start.Format("2006-01-02"), "recurrenceTimeZone": wireZone}
	switch {
	case parts["COUNT"] != "":
		n, err := strconv.Atoi(parts["COUNT"])
		if err != nil || n < 1 {
			return nil, errMSRule
		}
		rng["type"], rng["numberOfOccurrences"] = "numbered", n
	case parts["UNTIL"] != "":
		until, ok := readUntil(parts["UNTIL"], zone)
		if !ok {
			return nil, errMSRule
		}
		rng["type"], rng["endDate"] = "endDate", until.Format("2006-01-02")
	}
	return map[string]any{"pattern": pattern, "range": rng}, nil
}

func readUntil(v string, zone *time.Location) (time.Time, bool) {
	if len(v) == 8 {
		t, err := time.ParseInLocation("20060102", v, zone)
		return t, err == nil
	}
	if strings.HasSuffix(v, "Z") {
		t, err := time.Parse("20060102T150405Z", v)
		return t.In(zone), err == nil
	}
	t, err := time.ParseInLocation("20060102T150405", v, zone)
	return t, err == nil
}

// msFields are the Graph fields of one VEVENT (series: with its recurrence).
// utc writes times in UTC, for a server that does not take the zone.
func (g *msGraph) msFields(c *ical.Component, series, utc bool) (map[string]any, error) {
	e := ical.ReadEvent(c, g.loc)
	zone := e.Zone
	if zone == nil {
		zone = g.loc
	}
	wire := msWireZone(zone)
	if utc {
		zone, wire = time.UTC, "UTC"
	}
	f := map[string]any{
		"subject":  e.Summary,
		"body":     map[string]any{"contentType": "text", "content": e.Description},
		"location": map[string]any{"displayName": e.Location},
		"isAllDay": e.AllDay,
	}
	if e.AllDay {
		// all-day: midnight to midnight in the person's zone
		wire = msWireZone(g.loc)
		if utc {
			wire = "UTC"
		}
		f["start"] = map[string]any{"dateTime": e.Start.Format("2006-01-02") + "T00:00:00", "timeZone": wire}
		f["end"] = map[string]any{"dateTime": e.End.Format("2006-01-02") + "T00:00:00", "timeZone": wire}
	} else {
		f["start"] = map[string]any{"dateTime": e.Start.In(zone).Format("2006-01-02T15:04:05"), "timeZone": wire}
		f["end"] = map[string]any{"dateTime": e.End.In(zone).Format("2006-01-02T15:04:05"), "timeZone": wire}
	}
	if series && e.RRule != "" {
		r, err := msRecurrenceOf(e, zone, wire)
		if err != nil {
			return nil, err
		}
		f["recurrence"] = r
	}
	show := "busy"
	if e.Transp == "transparent" {
		show = "free"
	} else {
		switch strings.ToUpper(c.Value("X-MICROSOFT-CDO-BUSYSTATUS")) {
		case "TENTATIVE":
			show = "tentative"
		case "OOF":
			show = "oof"
		case "WORKINGELSEWHERE":
			show = "workingElsewhere"
		}
	}
	f["showAs"] = show
	switch e.Class {
	case "private":
		f["sensitivity"] = "private"
	case "confidential":
		f["sensitivity"] = "confidential"
	default:
		f["sensitivity"] = "normal"
	}
	cats := e.Categories
	if cats == nil {
		cats = []string{}
	}
	f["categories"] = cats
	f["isReminderOn"] = false
	for _, a := range e.Alarms {
		if strings.HasPrefix(a.Trigger, "-P") || a.Trigger == "PT0S" || a.Trigger == "P0D" {
			if d, err := ical.Duration(a.Trigger); err == nil {
				f["isReminderOn"], f["reminderMinutesBeforeStart"] = true, int(-d/time.Minute)
				break
			}
		}
	}
	return f, nil
}

// personalFields are what an attendee may change on a meeting someone else organised.
var personalFields = map[string]bool{"showAs": true, "categories": true, "isReminderOn": true, "reminderMinutesBeforeStart": true}

// msDiff is the fields of want that differ from have (series: a removed
// recurrence is sent as null).
func msDiff(want, have map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range want {
		a, _ := json.Marshal(v)
		b, _ := json.Marshal(have[k])
		if !bytes.Equal(a, b) {
			out[k] = v
		}
	}
	if _, ok := have["recurrence"]; ok {
		if _, still := want["recurrence"]; !still {
			out["recurrence"] = nil
		}
	}
	// times travel together
	if _, ok := out["start"]; ok {
		out["end"] = want["end"]
	}
	if _, ok := out["end"]; ok {
		out["start"] = want["start"]
	}
	if _, ok := out["isAllDay"]; ok {
		out["start"], out["end"] = want["start"], want["end"]
	}
	if v, ok := out["reminderMinutesBeforeStart"]; ok && v != nil {
		out["isReminderOn"] = want["isReminderOn"]
	}
	return out
}

func isTimeZoneError(err error) bool {
	var e *msAPIError
	return errors.As(err, &e) && e.Status == http.StatusBadRequest &&
		(strings.Contains(strings.ToLower(e.Message), "time zone") || strings.Contains(strings.ToLower(e.Message), "timezone") || strings.Contains(e.Code, "TimeZone"))
}

// send PATCHes or POSTs fields; when Graph refuses the zone it goes again in UTC.
func (g *msGraph) send(ctx context.Context, method, path string, fields map[string]any, again func() (map[string]any, error)) (*msEvent, error) {
	status, raw, err := g.do(ctx, method, path, fields)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		err = msError(status, raw)
		if isTimeZoneError(err) && again != nil {
			f2, ferr := again()
			if ferr != nil {
				return nil, ferr
			}
			if status, raw, err = g.do(ctx, method, path, f2); err != nil {
				return nil, err
			}
			if status >= 300 {
				return nil, msError(status, raw)
			}
		} else {
			return nil, err
		}
	}
	var ev msEvent
	_ = json.Unmarshal(raw, &ev)
	return &ev, nil
}

// splitObject returns the master VEVENT and the overrides by their instant.
func splitObject(c *ical.Component, loc *time.Location) (*ical.Component, map[int64]*ical.Component) {
	var master *ical.Component
	ovr := map[int64]*ical.Component{}
	for _, v := range c.ChildrenNamed("VEVENT") {
		if v.Get("RECURRENCE-ID") == nil {
			if master == nil {
				master = v
			}
			continue
		}
		e := ical.ReadEvent(v, loc)
		if !e.RecurrenceID.IsZero() {
			ovr[e.RecurrenceID.Unix()] = v
		}
	}
	return master, ovr
}

// instanceAt finds the occurrence of a series that was planned at rid.
func (g *msGraph) instanceAt(ctx context.Context, masterID string, rid time.Time, allDay bool) (string, error) {
	q := url.Values{}
	q.Set("startDateTime", rid.Add(-36*time.Hour).UTC().Format("2006-01-02T15:04:05Z"))
	q.Set("endDateTime", rid.Add(36*time.Hour).UTC().Format("2006-01-02T15:04:05Z"))
	var page struct {
		Value []struct {
			ID            string `json:"id"`
			OriginalStart string `json:"originalStart"`
		} `json:"value"`
	}
	path := msEventPrefix + url.PathEscape(masterID) + "/instances?" + strings.ReplaceAll(q.Encode(), "+", "%20") + "&$select=id,originalStart&$top=100"
	if err := g.getJSON(ctx, path, &page); err != nil {
		return "", err
	}
	for _, v := range page.Value {
		os := parseGraphStamp(v.OriginalStart)
		if os.IsZero() {
			continue
		}
		if allDay {
			// an all-day occurrence is planned at midnight in the series' zone
			if d := os.In(rid.Location()); d.Year() == rid.Year() && d.YearDay() == rid.YearDay() {
				return v.ID, nil
			}
			continue
		}
		if os.Equal(rid) {
			return v.ID, nil
		}
	}
	return "", nil
}

// apply writes the local object over the Graph event field by field and
// returns the new changeKey ("" when Graph kept something of its own, so the
// next sync reads it back).
func (g *msGraph) apply(ctx context.Context, remote *msEvent, local *ical.Component) (string, error) {
	lm, lovr := splitObject(local, g.loc)
	if lm == nil {
		return "", errors.New("the event has no main part")
	}
	rcal := g.toCalendar(remote)
	rm, rovr := splitObject(rcal, g.loc)
	path := msEventPrefix + url.PathEscape(remote.ID)
	want, err := g.msFields(lm, true, false)
	if err != nil {
		return "", err
	}
	have, _ := g.msFields(rm, true, false)
	patch := msDiff(want, have)
	kept := false
	restrict := func(p map[string]any) map[string]any {
		if remote.IsOrganizer || len(remote.Attendees) == 0 {
			return p
		}
		out := map[string]any{}
		for k, v := range p {
			if personalFields[k] {
				out[k] = v
			} else {
				kept = true
			}
		}
		return out
	}
	patch = restrict(patch)
	changed := false
	if len(patch) > 0 {
		again := func() (map[string]any, error) {
			w, err := g.msFields(lm, true, true)
			if err != nil {
				return nil, err
			}
			out := map[string]any{}
			for k := range patch {
				out[k] = w[k]
			}
			return out, nil
		}
		if _, err := g.send(ctx, http.MethodPatch, path, patch, again); err != nil {
			return "", err
		}
		changed = true
	}

	if ical.ReadEvent(lm, g.loc).RRule != "" {
		le := ical.ReadEvent(lm, g.loc)
		allDay := le.AllDay
		// changed occurrences
		keys := make([]int64, 0, len(lovr))
		for k := range lovr {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		for _, k := range keys {
			lo := lovr[k]
			w, err := g.msFields(lo, false, false)
			if err != nil {
				return "", err
			}
			var id string
			var p map[string]any
			if ro := rovr[k]; ro != nil {
				h, _ := g.msFields(ro, false, false)
				p = msDiff(w, h)
				rid := ical.ReadEvent(ro, g.loc).RecurrenceID
				for _, x := range remote.ExceptionOccurrences {
					if os := parseGraphStamp(x.OriginalStart); !os.IsZero() && (os.Equal(rid) || (allDay && os.In(rid.Location()).YearDay() == rid.YearDay() && os.In(rid.Location()).Year() == rid.Year())) {
						id = x.ID
						break
					}
				}
			} else {
				p = w
				delete(p, "isAllDay")
			}
			p = restrict(p)
			if len(p) == 0 {
				continue
			}
			if id == "" {
				rid := ical.ReadEvent(lo, g.loc).RecurrenceID
				if id, err = g.instanceAt(ctx, remote.ID, rid, allDay); err != nil {
					return "", err
				}
				if id == "" {
					g.s.log.Info("microsoft: no occurrence for a changed occurrence", "event", remote.ID, "at", rid)
					kept = true
					continue
				}
			}
			again := func() (map[string]any, error) {
				w2, err := g.msFields(lo, false, true)
				if err != nil {
					return nil, err
				}
				out := map[string]any{}
				for k := range p {
					out[k] = w2[k]
				}
				return out, nil
			}
			if _, err := g.send(ctx, http.MethodPatch, msEventPrefix+url.PathEscape(id), p, again); err != nil {
				return "", err
			}
			changed = true
		}
		// occurrences deleted here
		gone := map[int64]bool{}
		for _, t := range ical.ReadEvent(rm, g.loc).ExDates {
			gone[t.Unix()] = true
		}
		for _, t := range le.ExDates {
			if gone[t.Unix()] {
				continue
			}
			if !remote.IsOrganizer && len(remote.Attendees) > 0 {
				kept = true
				continue
			}
			id, err := g.instanceAt(ctx, remote.ID, t, allDay)
			if err != nil {
				return "", err
			}
			if id == "" {
				continue
			}
			status, raw, err := g.do(ctx, http.MethodDelete, msEventPrefix+url.PathEscape(id), nil)
			if err != nil {
				return "", err
			}
			if status >= 300 && status != http.StatusNotFound {
				return "", msError(status, raw)
			}
			changed = true
		}
	}
	if kept {
		return "", nil
	}
	if !changed {
		return remote.ChangeKey, nil
	}
	var now struct {
		ChangeKey string `json:"changeKey"`
	}
	if err := g.getJSON(ctx, path+"?$select=changeKey", &now); err != nil {
		return "", err
	}
	return now.ChangeKey, nil
}

// Put writes a local edit over an existing event.
func (g *msGraph) Put(ctx context.Context, href, ics, ifMatch string, create bool) (string, error) {
	if create {
		return "", errors.New("microsoft: new events are created with Create")
	}
	local, err := ical.Parse(ics)
	if err != nil {
		return "", err
	}
	remote, err := g.fetchOne(ctx, msEventID(href))
	if err != nil {
		return "", err
	}
	if ifMatch != "" && remote.ChangeKey != ifMatch {
		return "", caldav.ErrPrecondition
	}
	return g.apply(ctx, remote, local)
}

// Create makes a new event in a calendar; Graph names it.
func (g *msGraph) Create(ctx context.Context, collection, ics string) (string, string, error) {
	local, err := ical.Parse(ics)
	if err != nil {
		return "", "", err
	}
	lm, lovr := splitObject(local, g.loc)
	if lm == nil {
		return "", "", errors.New("the event has no main part")
	}
	fields, err := g.msFields(lm, true, false)
	if err != nil {
		return "", "", err
	}
	uidProp := []map[string]string{{"id": msUIDProp, "value": lm.Value("UID")}}
	fields["singleValueExtendedProperties"] = uidProp
	path := msCalPrefix + url.PathEscape(msCalID(collection)) + "/events"
	created, err := g.send(ctx, http.MethodPost, path, fields, func() (map[string]any, error) {
		f, err := g.msFields(lm, true, true)
		if f != nil {
			f["singleValueExtendedProperties"] = uidProp
		}
		return f, err
	})
	if err != nil {
		return "", "", err
	}
	if created.ID == "" {
		return "", "", errors.New("Microsoft did not say which event it created")
	}
	etag := created.ChangeKey
	if len(lovr) > 0 || len(ical.ReadEvent(lm, g.loc).ExDates) > 0 {
		remote, err := g.fetchOne(ctx, created.ID)
		if err != nil {
			return "", "", err
		}
		if etag, err = g.apply(ctx, remote, local); err != nil {
			return msEventHref(created.ID), "", nil // the series is there; its exceptions go with the next edit
		}
	}
	return msEventHref(created.ID), etag, nil
}

// Delete removes an event (a meeting you organise: Outlook sends the cancellation).
func (g *msGraph) Delete(ctx context.Context, href, ifMatch string) error {
	path := msEventPrefix + url.PathEscape(msEventID(href))
	if ifMatch != "" {
		var now struct {
			ChangeKey string `json:"changeKey"`
		}
		if err := g.getJSON(ctx, path+"?$select=changeKey", &now); err != nil {
			if errors.Is(err, caldav.ErrNotFound) {
				return nil
			}
			return err
		}
		if now.ChangeKey != ifMatch {
			return caldav.ErrPrecondition
		}
	}
	status, raw, err := g.do(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	if status >= 300 && status != http.StatusNotFound && status != http.StatusGone {
		return msError(status, raw)
	}
	return nil
}
