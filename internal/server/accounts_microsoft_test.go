package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abjelosevic88/pocket-homelab-calendar/internal/ical"
)

// ---------- a fake Microsoft identity platform + Graph ----------

type graphReq struct {
	ID   string
	Body map[string]any
}

type fakeGraph struct {
	*httptest.Server
	mu        sync.Mutex
	email     string
	access    string
	refresh   string
	refreshes int
	codes     []url.Values
	tenants   []string
	cals      []map[string]any
	events    map[string]map[string]any // id → event (with "_cal")
	exc       map[string][]map[string]any
	cancelled map[string][]string
	patches   []graphReq
	posts     []graphReq
	deletes   []string
	seq       int
}

func (g *fakeGraph) bump(ev map[string]any) {
	g.seq++
	ev["changeKey"] = fmt.Sprintf("ck-%d", g.seq)
	ev["lastModifiedDateTime"] = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(g.seq) * time.Minute).Format(time.RFC3339)
}

func dt(v string) map[string]any {
	return map[string]any{"dateTime": v + ".0000000", "timeZone": "UTC"}
}

func (g *fakeGraph) add(cal string, ev map[string]any) {
	ev["_cal"] = cal
	for k, v := range map[string]any{"isAllDay": false, "isCancelled": false, "isOrganizer": true, "isReminderOn": false, "showAs": "busy",
		"sensitivity": "normal", "categories": []any{}, "attendees": []any{}, "type": "singleInstance", "body": map[string]any{"contentType": "text", "content": ""},
		"location": map[string]any{"displayName": ""}, "createdDateTime": "2026-11-01T10:00:00Z"} {
		if _, ok := ev[k]; !ok {
			ev[k] = v
		}
	}
	g.bump(ev)
	g.events[ev["id"].(string)] = ev
}

// occurrence k of the weekly test series
func seriesStart(k int) time.Time {
	return time.Date(2026, 12, 14, 8, 30, 0, 0, time.UTC).AddDate(0, 0, 7*k)
}

func newFakeGraph(t *testing.T, email string) *fakeGraph {
	g := &fakeGraph{email: email, access: "at-1", refresh: "rt-1", events: map[string]map[string]any{},
		exc: map[string][]map[string]any{}, cancelled: map[string][]string{}}
	g.cals = []map[string]any{
		{"id": "cal-main", "name": "Calendar", "hexColor": "#0078d4", "color": "auto", "canEdit": true, "isDefaultCalendar": true},
		{"id": "cal-hol", "name": "Holidays", "hexColor": "", "color": "lightGreen", "canEdit": false, "isDefaultCalendar": false},
	}
	g.add("cal-main", map[string]any{"id": "ev-own", "iCalUId": "uid-own", "subject": "Dentist",
		"body":  map[string]any{"contentType": "html", "content": "<html><head><style>p{}</style></head><body><p>Bring the&nbsp;card</p></body></html>"},
		"start": dt("2026-12-16T08:00:00"), "end": dt("2026-12-16T09:00:00"), "originalStartTimeZone": "Central Europe Standard Time",
		"isReminderOn": true, "reminderMinutesBeforeStart": 15, "location": map[string]any{"displayName": "Clinic"}})
	g.add("cal-main", map[string]any{"id": "ev-invite", "iCalUId": "uid-invite", "subject": "Sprint review", "isOrganizer": false,
		"start": dt("2026-12-17T13:00:00"), "end": dt("2026-12-17T14:00:00"), "originalStartTimeZone": "W. Europe Standard Time",
		"organizer":     map[string]any{"emailAddress": map[string]any{"name": "Boss", "address": "boss@contoso.com"}},
		"attendees":     []any{map[string]any{"type": "required", "status": map[string]any{"response": "accepted"}, "emailAddress": map[string]any{"name": "Me", "address": email}}},
		"onlineMeeting": map[string]any{"joinUrl": "https://teams.microsoft.com/l/meetup-join/abc"}})
	g.add("cal-main", map[string]any{"id": "ev-series", "iCalUId": "uid-series", "subject": "Standup", "type": "seriesMaster",
		"start": dt("2026-12-14T08:30:00"), "end": dt("2026-12-14T08:45:00"), "originalStartTimeZone": "Central Europe Standard Time",
		"recurrence": map[string]any{
			"pattern": map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}, "firstDayOfWeek": "sunday", "index": "first"},
			"range":   map[string]any{"type": "noEnd", "startDate": "2026-12-14", "recurrenceTimeZone": "Central Europe Standard Time"}}})
	g.exc["ev-series"] = []map[string]any{{"id": "ev-series-exc-1", "type": "exception", "subject": "Standup (late)", "originalStart": "2026-12-21T08:30:00Z",
		"start": dt("2026-12-21T09:00:00"), "end": dt("2026-12-21T09:15:00"), "isOrganizer": true, "showAs": "busy", "sensitivity": "normal",
		"body": map[string]any{"contentType": "text", "content": ""}, "location": map[string]any{"displayName": ""}, "changeKey": "x", "lastModifiedDateTime": "2026-12-01T00:00:00Z"}}
	g.cancelled["ev-series"] = []string{"OID.ev-series.2026-12-28"}
	g.add("cal-main", map[string]any{"id": "ev-allday", "iCalUId": "uid-allday", "subject": "Team offsite", "isAllDay": true,
		"start": dt("2026-12-18T00:00:00"), "end": dt("2026-12-19T00:00:00"), "originalStartTimeZone": "Central Europe Standard Time", "showAs": "free"})
	g.add("cal-hol", map[string]any{"id": "ev-hol", "iCalUId": "uid-hol", "subject": "Christmas", "isAllDay": true,
		"start": dt("2026-12-25T00:00:00"), "end": dt("2026-12-26T00:00:00"), "showAs": "free"})

	mux := http.NewServeMux()
	mux.HandleFunc("/login/", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		g.mu.Lock()
		defer g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		g.tenants = append(g.tenants, strings.Split(strings.TrimPrefix(r.URL.Path, "/login/"), "/")[0])
		if r.Form.Get("client_id") != "mcid" || r.Form.Get("client_secret") != "mcsec" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client secret provided."}`)
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			g.codes = append(g.codes, r.Form)
			claims, _ := json.Marshal(map[string]any{"preferred_username": g.email, "oid": "1"})
			idt := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"refresh_token":%q,"id_token":%q,"token_type":"Bearer"}`, g.access, g.refresh, idt)
		case "refresh_token":
			if r.Form.Get("refresh_token") != g.refresh {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"AADSTS70008: The refresh token has expired."}`)
				return
			}
			g.refreshes++
			g.access, g.refresh = fmt.Sprintf("at-%d", g.refreshes+1), fmt.Sprintf("rt-%d", g.refreshes+1)
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3599,"refresh_token":%q,"token_type":"Bearer"}`, g.access, g.refresh)
		}
	})
	var graph http.HandlerFunc
	graph = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		g.mu.Lock()
		ok := r.Header.Get("Authorization") == "Bearer "+g.access
		g.mu.Unlock()
		if !ok {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":{"code":"InvalidAuthenticationToken","message":"expired"}}`)
			return
		}
		if !strings.Contains(r.Header.Get("Prefer"), `IdType="ImmutableId"`) {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"code":"Test","message":"no ImmutableId preference"}}`)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/graph/v1.0")
		if p == "/$batch" && r.Method == "POST" {
			var in struct {
				Requests []struct {
					ID      string            `json:"id"`
					Method  string            `json:"method"`
					URL     string            `json:"url"`
					Headers map[string]string `json:"headers"`
				} `json:"requests"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			var out []map[string]any
			for _, q := range in.Requests {
				sub := httptest.NewRequest(q.Method, "/graph/v1.0"+q.URL, nil)
				sub.Header.Set("Authorization", r.Header.Get("Authorization"))
				sub.Header.Set("Prefer", q.Headers["Prefer"])
				rec := httptest.NewRecorder()
				graph(rec, sub)
				var body any
				_ = json.Unmarshal(rec.Body.Bytes(), &body)
				out = append(out, map[string]any{"id": q.ID, "status": rec.Code, "body": body})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"responses": out})
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		q := r.URL.Query()
		seg := strings.Split(strings.Trim(p, "/"), "/")
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		notFound := func() {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":{"code":"ErrorItemNotFound","message":"The specified object was not found in the store."}}`)
		}
		clean := func(ev map[string]any) map[string]any {
			out := map[string]any{}
			for k, v := range ev {
				if !strings.HasPrefix(k, "_") {
					out[k] = v
				}
			}
			return out
		}
		switch {
		case p == "/me/calendars" && r.Method == "GET":
			write(map[string]any{"value": g.cals})
		case len(seg) == 4 && seg[1] == "calendars" && seg[3] == "events" && r.Method == "GET":
			var ids []string
			for id, ev := range g.events {
				if ev["_cal"] == seg[2] {
					ids = append(ids, id)
				}
			}
			sort.Strings(ids)
			skip, _ := strconv.Atoi(q.Get("skip"))
			res := map[string]any{}
			var val []any
			for i := skip; i < len(ids) && i < skip+3; i++ {
				val = append(val, map[string]any{"id": ids[i], "changeKey": g.events[ids[i]]["changeKey"]})
			}
			if skip+3 < len(ids) {
				res["@odata.nextLink"] = g.URL + "/graph/v1.0" + p + "?$select=id,changeKey&skip=" + strconv.Itoa(skip+3)
			}
			res["value"] = val
			write(res)
		case len(seg) == 4 && seg[1] == "calendars" && seg[3] == "events" && r.Method == "POST":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			g.posts = append(g.posts, graphReq{Body: body})
			id := fmt.Sprintf("new-%d", len(g.posts))
			ev := map[string]any{"id": id, "iCalUId": "ms-" + id}
			for k, v := range body {
				ev[k] = v
			}
			if body["recurrence"] != nil {
				ev["type"] = "seriesMaster"
			}
			g.add(seg[2], ev)
			w.WriteHeader(201)
			write(clean(ev))
		case len(seg) == 4 && seg[1] == "events" && seg[3] == "instances":
			from, _ := time.Parse(time.RFC3339, q.Get("startDateTime"))
			to, _ := time.Parse(time.RFC3339, q.Get("endDateTime"))
			var val []any
			for k := 0; k < 30; k++ {
				st := seriesStart(k)
				if st.Before(from) || !st.Before(to) {
					continue
				}
				val = append(val, map[string]any{"id": fmt.Sprintf("%s-occ-%d", seg[2], k), "originalStart": st.Format(time.RFC3339)})
			}
			write(map[string]any{"value": val})
		case len(seg) == 3 && seg[1] == "events":
			id := seg[2]
			master, kText, isOcc := strings.Cut(id, "-occ-")
			if isOcc {
				k, _ := strconv.Atoi(kText)
				m := g.events[master]
				if m == nil {
					notFound()
					return
				}
				switch r.Method {
				case "DELETE":
					g.deletes = append(g.deletes, id)
					g.cancelled[master] = append(g.cancelled[master], "OID."+master+"."+seriesStart(k).Format("2006-01-02"))
					g.bump(m)
					w.WriteHeader(204)
				case "PATCH":
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					g.patches = append(g.patches, graphReq{ID: id, Body: body})
					x := map[string]any{"id": fmt.Sprintf("%s-exc-%d", master, k), "type": "exception", "originalStart": seriesStart(k).Format(time.RFC3339),
						"subject": m["subject"], "start": dt(seriesStart(k).Format("2006-01-02T15:04:05")), "end": dt(seriesStart(k).Add(15 * time.Minute).Format("2006-01-02T15:04:05")),
						"isOrganizer": true, "showAs": "busy", "sensitivity": "normal", "body": map[string]any{"contentType": "text", "content": ""}, "location": map[string]any{"displayName": ""}}
					for kk, v := range body {
						x[kk] = v
					}
					g.exc[master] = append(g.exc[master], x)
					g.bump(m)
					write(x)
				}
				return
			}
			ev := g.events[id]
			if ev == nil {
				notFound()
				return
			}
			switch r.Method {
			case "GET":
				sel := q.Get("$select")
				switch {
				case sel == "changeKey":
					write(map[string]any{"id": id, "changeKey": ev["changeKey"]})
				case strings.Contains(sel, "cancelledOccurrences"):
					if !strings.Contains(q.Get("$expand"), "exceptionOccurrences($select=") {
						w.WriteHeader(400)
						return
					}
					write(map[string]any{"id": id, "cancelledOccurrences": g.cancelled[id], "exceptionOccurrences": g.exc[id]})
				default:
					out := clean(ev)
					if v, ok := ev["_uid"]; ok && strings.Contains(q.Get("$expand"), "PocketCalendarUID") {
						out["singleValueExtendedProperties"] = []any{map[string]any{"id": msUIDProp, "value": v}}
					}
					write(out)
				}
			case "PATCH":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				g.patches = append(g.patches, graphReq{ID: id, Body: body})
				for k, v := range body {
					ev[k] = v
				}
				g.bump(ev)
				write(clean(ev))
			case "DELETE":
				g.deletes = append(g.deletes, id)
				delete(g.events, id)
				w.WriteHeader(204)
			}
		default:
			w.WriteHeader(400)
			_, _ = fmt.Fprintf(w, `{"error":{"code":"Test","message":"unexpected %s %s"}}`, r.Method, p)
		}
	}
	mux.HandleFunc("/graph/", graph)
	g.Server = httptest.NewServer(mux)
	// keep the UID a created event was given
	return g
}

func (g *fakeGraph) keepUIDs() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, ev := range g.events {
		if props, ok := ev["singleValueExtendedProperties"].([]any); ok {
			for _, p := range props {
				if m, ok := p.(map[string]any); ok && m["id"] == msUIDProp {
					ev["_uid"] = m["value"]
				}
			}
			delete(ev, "singleValueExtendedProperties")
		}
	}
}

func (g *fakeGraph) lastPatch(id string) map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := len(g.patches) - 1; i >= 0; i-- {
		if g.patches[i].ID == id {
			return g.patches[i].Body
		}
	}
	return nil
}

func keysOf(m map[string]any) string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return strings.Join(k, ",")
}

// ---------- the test ----------

func TestAccountMicrosoft(t *testing.T) {
	e := newAccEnv(t)
	ctx := context.Background()

	// not configured: a helpful 400
	code, b := e.call(e.annTk, "GET", "/api/v1/accounts/microsoft/start", nil)
	if code != 400 || !strings.Contains(string(b), "MICROSOFT_CLIENT_ID") || !strings.Contains(string(b), "/api/v1/accounts/microsoft/callback") {
		t.Fatalf("unconfigured start: %d %s", code, b)
	}
	if code, _ := e.call(e.annTk, "POST", "/api/v1/accounts", map[string]any{"kind": "microsoft"}); code != 400 {
		t.Fatalf("microsoft account created without sign-in: %d", code)
	}

	const email = "me@contoso.com"
	g := newFakeGraph(t, email)
	defer g.Close()
	saved := msAPI
	t.Cleanup(func() { msAPI = saved })
	msAPI.Login, msAPI.Graph = g.URL+"/login", g.URL+"/graph/v1.0"
	e.s.cfg.MicrosoftClientID, e.s.cfg.MicrosoftClientSecret = "mcid", "mcsec"
	e.s.cfg.BaseURL = "https://cal.example.com"

	var st map[string]any
	e.mustCall(e.annTk, "GET", "/api/v1/settings", nil, 200, &st)
	if st["microsoft_configured"] != true {
		t.Fatalf("settings: %v", st["microsoft_configured"])
	}

	// start: Office 365 → the organizations tenant, Outlook.com → consumers
	startURL := func(q string) *url.URL {
		var out struct {
			URL string `json:"url"`
		}
		e.mustCall(e.annTk, "GET", "/api/v1/accounts/microsoft/start?json=1&"+q, nil, 200, &out)
		u, _ := url.Parse(out.URL)
		return u
	}
	if u := startURL("type=personal"); !strings.HasPrefix(u.String(), g.URL+"/login/consumers/oauth2/v2.0/authorize?") {
		t.Fatalf("personal start = %s", u)
	}
	req := httptest.NewRequest("GET", "/api/v1/accounts/microsoft/start?type=work", nil)
	req.Header.Set("Authorization", "Bearer "+e.annTk)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != 302 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	q := loc.Query()
	if !strings.HasPrefix(loc.String(), g.URL+"/login/organizations/oauth2/v2.0/authorize?") || q.Get("client_id") != "mcid" ||
		q.Get("redirect_uri") != "https://cal.example.com/api/v1/accounts/microsoft/callback" ||
		!strings.Contains(q.Get("scope"), "Calendars.ReadWrite") || !strings.Contains(q.Get("scope"), "offline_access") || q.Get("state") == "" {
		t.Fatalf("auth URL = %s", loc)
	}
	var stateCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == msCookie {
			stateCookie = c
		}
	}
	if stateCookie == nil || !stateCookie.HttpOnly {
		t.Fatal("no state cookie")
	}
	session, err := e.st.CreateSession(ctx, e.ann.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	callback := func(query string) string {
		req := httptest.NewRequest("GET", "/api/v1/accounts/microsoft/callback?"+query, nil)
		req.AddCookie(stateCookie)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec.Header().Get("Location")
	}
	// an organisation that wants an admin to approve the app
	if l := callback("error=access_denied&error_description=" + url.QueryEscape("AADSTS90094: Admin consent is required.") + "&state=" + q.Get("state")); !strings.Contains(l, "error=") || !strings.Contains(l, "admin") {
		t.Fatalf("admin consent error: %s", l)
	}
	if l := callback("code=c&state=forged"); !strings.Contains(l, "error=") {
		t.Fatalf("forged state accepted: %s", l)
	}
	if l := callback("code=the-code&state=" + url.QueryEscape(q.Get("state"))); !strings.HasPrefix(l, "https://cal.example.com/settings?tab=accounts&connected=") {
		t.Fatalf("callback: %s", l)
	}
	if len(g.codes) != 1 || g.codes[0].Get("code") != "the-code" || g.tenants[len(g.tenants)-1] != "organizations" {
		t.Fatalf("code exchange = %+v %v", g.codes, g.tenants)
	}
	accs, _ := e.st.ListAccounts(ctx, e.ann.ID)
	if len(accs) != 1 || accs[0].Kind != "microsoft" || accs[0].Username != email || accs[0].Via != "work" {
		t.Fatalf("accounts = %+v", accs)
	}
	a := accs[0]
	if strings.Contains(a.OAuth, "rt-1") || !strings.HasPrefix(a.OAuth, sealPrefix) {
		t.Fatal("tokens not sealed")
	}
	if u := startURL(fmt.Sprintf("account=%d", a.ID)); u.Query().Get("login_hint") != email || !strings.Contains(u.Path, "/organizations/") {
		t.Fatalf("reconnect start = %s", u)
	}

	// first sync: calendars, events, a series with a moved and a cancelled occurrence
	e.sync(a.ID, false)
	main, hol := e.calendarByName(a.ID, "Calendar"), e.calendarByName(a.ID, "Holidays")
	if main == nil || hol == nil || main.ReadOnly || !hol.ReadOnly || main.Kind != "microsoft" || main.Color != "#0078d4" || hol.Color != "#87d28e" {
		t.Fatalf("calendars: %+v %+v", main, hol)
	}
	evs := e.events(main.ID)
	if len(evs) != 4 || len(e.events(hol.ID)) != 1 {
		t.Fatalf("events: %d / %d", len(evs), len(e.events(hol.ID)))
	}
	own, invite, series, allday := evs["uid-own"], evs["uid-invite"], evs["uid-series"], evs["uid-allday"]
	if own == nil || invite == nil || series == nil || allday == nil {
		t.Fatalf("events by UID: %v", keysOfRows(evs))
	}
	mustHave := func(what, ics string, parts ...string) {
		t.Helper()
		unfolded := strings.ReplaceAll(ics, "\r\n ", "")
		for _, p := range parts {
			if !strings.Contains(unfolded, p) {
				t.Fatalf("%s lacks %q:\n%s", what, p, ics)
			}
		}
	}
	mustHave("own", own.ICS, "SUMMARY:Dentist", "DESCRIPTION:Bring the card", "LOCATION:Clinic", "DTSTART;TZID=Europe/Budapest:20261216T090000", "TRIGGER:-PT15M")
	mustHave("invite", invite.ICS, "X-MICROSOFT-SKYPETEAMSMEETINGURL:https://teams.microsoft.com/l/meetup-join/abc", "ORGANIZER;CN=Boss:mailto:boss@contoso.com", "PARTSTAT=ACCEPTED")
	mustHave("series", series.ICS, "RRULE:FREQ=WEEKLY;BYDAY=MO;WKST=SU", "EXDATE;TZID=Europe/Budapest:20261228T093000",
		"RECURRENCE-ID;TZID=Europe/Budapest:20261221T093000", "SUMMARY:Standup (late)")
	mustHave("allday", allday.ICS, "DTSTART;VALUE=DATE:20261218", "DTEND;VALUE=DATE:20261219", "TRANSP:TRANSPARENT")

	var list struct {
		Events []occJSON `json:"events"`
	}
	e.mustCall(e.annTk, "GET", "/api/v1/events?from=2026-12-14&to=2027-01-05", nil, 200, &list)
	standups := []string{}
	for _, o := range list.Events {
		if strings.HasPrefix(o.Title, "Standup") {
			standups = append(standups, o.Title+"@"+o.Start)
		}
	}
	if len(standups) != 3 || !strings.Contains(strings.Join(standups, " "), "Standup (late)@2026-12-21T09:00") {
		t.Fatalf("standups: %v", standups)
	}

	// a second sync with nothing changed fetches nothing and changes nothing
	before := own.ICS
	e.sync(a.ID, false)
	if e.events(main.ID)["uid-own"].ICS != before {
		t.Fatal("an unchanged event was rewritten")
	}

	// an edit here sends only what changed
	e.mustCall(e.annTk, "PUT", fmt.Sprintf("/api/v1/events/%d", own.ID), map[string]any{"title": "Dentist (moved)"}, 200, nil)
	e.sync(a.ID, true)
	if p := g.lastPatch("ev-own"); p == nil || keysOf(p) != "subject" || p["subject"] != "Dentist (moved)" {
		t.Fatalf("own patch = %v", p)
	}
	if r := e.events(main.ID)["uid-own"]; r.Dirty || r.RemoteETag != g.events["ev-own"]["changeKey"] {
		t.Fatalf("after push: dirty %v etag %q", r.Dirty, r.RemoteETag)
	}

	// someone else's meeting: only the personal fields go; the rest comes back from Outlook
	e.mustCall(e.annTk, "PUT", fmt.Sprintf("/api/v1/events/%d", invite.ID), map[string]any{"title": "Renamed here", "alarms": []any{map[string]any{"trigger": "-PT30M"}}}, 200, nil)
	e.sync(a.ID, true)
	if p := g.lastPatch("ev-invite"); p == nil || keysOf(p) != "isReminderOn,reminderMinutesBeforeStart" || p["reminderMinutesBeforeStart"] != float64(30) {
		t.Fatalf("invite patch = %v", p)
	}
	e.sync(a.ID, false)
	if r := e.events(main.ID)["uid-invite"]; r.Summary != "Sprint review" {
		t.Fatalf("invite title after sync = %q", r.Summary)
	}

	// one occurrence deleted and one renamed here
	e.mustCall(e.annTk, "DELETE", fmt.Sprintf("/api/v1/events/%d:20270104T083000Z?scope=this", series.ID), nil, 200, nil)
	e.mustCall(e.annTk, "PUT", fmt.Sprintf("/api/v1/events/%d:20270111T083000Z?scope=this", series.ID), map[string]any{"title": "Standup + demo"}, 200, nil)
	e.sync(a.ID, true)
	g.mu.Lock()
	cancelled := strings.Join(g.cancelled["ev-series"], " ")
	g.mu.Unlock()
	if !strings.Contains(cancelled, "OID.ev-series.2027-01-04") {
		t.Fatalf("cancelled = %s (deletes %v)", cancelled, g.deletes)
	}
	if p := g.lastPatch("ev-series-occ-4"); p == nil || p["subject"] != "Standup + demo" || p["recurrence"] != nil {
		t.Fatalf("occurrence patch = %v", p)
	}
	if p := g.lastPatch("ev-series"); p != nil {
		t.Fatalf("the series itself was patched: %v", p)
	}
	e.sync(a.ID, false)
	mustHave("series after push", e.events(main.ID)["uid-series"].ICS, "EXDATE;TZID=Europe/Budapest:20270104T093000", "SUMMARY:Standup + demo")

	// a new event here is created over there with its UID kept
	var occ occJSON
	e.mustCall(e.annTk, "POST", "/api/v1/events", map[string]any{"calendar_id": main.ID, "title": "Lunch", "start": "2026-12-19T12:00", "end": "2026-12-19T13:00"}, 201, &occ)
	e.sync(a.ID, true)
	if len(g.posts) != 1 || g.posts[0].Body["subject"] != "Lunch" || !strings.Contains(fmt.Sprint(g.posts[0].Body["singleValueExtendedProperties"]), "PocketCalendarUID") {
		t.Fatalf("posts = %+v", g.posts)
	}
	g.keepUIDs()
	var lunchUID string
	for uid, r := range e.events(main.ID) {
		if r.Summary == "Lunch" {
			lunchUID = uid
		}
	}
	e.sync(a.ID, false)
	n := 0
	for uid, r := range e.events(main.ID) {
		if r.Summary == "Lunch" {
			n++
			if uid != lunchUID || r.RemoteHref != "/me/events/new-1" {
				t.Fatalf("lunch after sync: %s %s", uid, r.RemoteHref)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d lunches", n)
	}

	// a change in Outlook comes here
	g.mu.Lock()
	g.events["ev-allday"]["subject"] = "Team offsite (Vienna)"
	g.bump(g.events["ev-allday"])
	delete(g.events, "ev-hol")
	g.mu.Unlock()
	e.sync(a.ID, false)
	if r := e.events(main.ID)["uid-allday"]; r.Summary != "Team offsite (Vienna)" {
		t.Fatalf("remote edit not pulled: %q", r.Summary)
	}
	if len(e.events(hol.ID)) != 0 {
		t.Fatal("remote delete not pulled")
	}

	// deleted here → deleted there
	e.mustCall(e.annTk, "DELETE", fmt.Sprintf("/api/v1/events/%d", own.ID), nil, 200, nil)
	e.sync(a.ID, true)
	if !strings.Contains(strings.Join(g.deletes, " "), "ev-own") {
		t.Fatalf("deletes = %v", g.deletes)
	}

	// a rejected access token: signed in again with the (rotated) refresh token
	g.mu.Lock()
	g.access = "at-somewhere-else"
	g.refresh = "rt-1"
	g.mu.Unlock()
	e.sync(a.ID, false)
	if g.refreshes != 1 {
		t.Fatalf("refreshes = %d", g.refreshes)
	}
	acc, _ := e.st.GetAccount(ctx, 0, a.ID)
	raw, _ := e.s.open(acc.OAuth)
	if !strings.Contains(raw, `"rt-2"`) {
		t.Fatalf("rotated refresh token not stored: %s", raw)
	}
	// a revoked grant asks to sign in again
	g.mu.Lock()
	g.access, g.refresh = "gone", "rt-revoked"
	g.mu.Unlock()
	if err := e.s.syncAccount(ctx, a.ID, false); err == nil || !strings.Contains(err.Error(), "sign in again") {
		t.Fatalf("revoked grant: %v", err)
	}
}

func keysOfRows[T any](m map[string]T) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

func TestMSRecurrenceRoundTrip(t *testing.T) {
	g := &msGraph{loc: time.UTC}
	zone, _ := time.LoadLocation("Europe/Sarajevo")
	for _, rule := range []string{
		"FREQ=DAILY", "FREQ=DAILY;INTERVAL=2;COUNT=10", "FREQ=WEEKLY;BYDAY=MO,WE,FR;WKST=MO",
		"FREQ=MONTHLY;BYMONTHDAY=15", "FREQ=MONTHLY;BYDAY=TU;BYSETPOS=2", "FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=9",
		"FREQ=YEARLY;BYMONTH=11;BYDAY=TH;BYSETPOS=4", "FREQ=WEEKLY;INTERVAL=2;BYDAY=TH;WKST=MO;UNTIL=20270630T215959Z",
	} {
		ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTART;TZID=Europe/Sarajevo:20261215T100000\r\nDTEND;TZID=Europe/Sarajevo:20261215T110000\r\nRRULE:" + rule + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		c, err := parseOne(ics)
		if err != nil {
			t.Fatal(err)
		}
		f, err := g.msFields(c, true, false)
		if err != nil {
			t.Fatalf("%s: %v", rule, err)
		}
		b, _ := json.Marshal(f["recurrence"])
		var r msRecurrence
		_ = json.Unmarshal(b, &r)
		back := msRRule(&r, zone, false)
		if back != rule {
			t.Fatalf("%s → %s → %s", rule, b, back)
		}
	}
	for _, bad := range []string{"FREQ=HOURLY", "FREQ=MONTHLY;BYMONTHDAY=-1", "FREQ=MONTHLY;BYDAY=1MO,2TU", "FREQ=YEARLY;BYWEEKNO=20"} {
		ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTART:20261215T100000Z\r\nRRULE:" + bad + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		c, _ := parseOne(ics)
		if _, err := g.msFields(c, true, false); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	if got := msBodyText("html", "<div>One<br>Two &amp; three</div><p></p><p>Four</p>"); got != "One\nTwo & three\n\nFour" {
		t.Fatalf("body = %q", got)
	}
}

func parseOne(ics string) (*ical.Component, error) {
	c, err := ical.Parse(ics)
	if err != nil {
		return nil, err
	}
	return c.ChildrenNamed("VEVENT")[0], nil
}
