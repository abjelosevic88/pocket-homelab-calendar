package server

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/abjelosevic88/pocket-homelab-calendar/internal/ical"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// feedChange is one entry of GET /api/v1/pocket/changes as a reader sees it.
type feedChange struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Op     string `json:"op"`
	Record *struct {
		ICS string `json:"ics"`
	} `json:"record"`
}

type feedAnswer struct {
	Format  string         `json:"format"`
	Cursor  string         `json:"cursor"`
	Reset   bool           `json:"reset"`
	Full    bool           `json:"full"`
	More    bool           `json:"more"`
	Meta    map[string]any `json:"meta"`
	Changes []feedChange   `json:"changes"`
}

func readChanges(c *apiClient, query string) feedAnswer {
	c.t.Helper()
	var out feedAnswer
	c.json("GET", core.ChangesPath+"?"+query, nil, 200, &out)
	if out.Format != core.ChangesFormat || out.Cursor == "" || out.More {
		c.t.Fatalf("feed %s: %+v", query, out)
	}
	return out
}

// summary is "id:op" per change, upserts with their summaries.
func (a feedAnswer) summary() string {
	var p []string
	for _, ch := range a.Changes {
		s := ch.ID + ":" + ch.Op
		if ch.Record != nil {
			s += "(" + strings.Join(veventSummaries(ch.Record.ICS), "|") + ")"
		}
		p = append(p, s)
	}
	return strings.Join(p, " ")
}

func veventSummaries(ics string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`(?m)^SUMMARY:(.*)\r$`).FindAllStringSubmatch(ics, -1) {
		out = append(out, m[1])
	}
	return out
}

var veventRe = regexp.MustCompile(`(?s)BEGIN:VEVENT\r\n.*?END:VEVENT\r\n`)

// exportVEVENTs is every VEVENT of export.ics, as written.
func exportVEVENTs(t *testing.T, c *apiClient) (string, string) {
	t.Helper()
	code, b := c.call("GET", "/api/v1/export.ics", nil)
	if code != 200 {
		t.Fatalf("export: %d %s", code, b)
	}
	return string(b), strings.Join(veventRe.FindAllString(string(b), -1), "")
}

// changeFixture: alice (the person the move links act for) with two calendars
// of her own made by hand, a Work calendar from a Google file (a zone, a
// weekly series with an exception and a moved occurrence, an alarm), a weekly
// Gym with one occurrence changed, an event she wrote into Bob's calendar
// (shared with her, not hers), and Bob's own events.
type changeFixture struct {
	alice, bob, exp *apiClient
	home, trips     calJSON
	bobCal          calJSON
	gym, rome, tea  occJSON
}

func newChangeFixture(t *testing.T) (*Server, *changeFixture) {
	s, h := moveServer(t)
	f := &changeFixture{}
	f.alice = apiPerson(t, s, h, "alice@example.com", "Alice")
	f.bob = apiPerson(t, s, h, "bob@example.com", "Bob")
	f.exp = &apiClient{t: t, h: h, token: "pcx_export"}
	f.home = firstCal(f.alice)
	f.alice.json("POST", "/api/v1/calendars", map[string]any{"name": "Trips"}, 201, &f.trips)
	f.alice.json("POST", "/api/v1/events", map[string]any{"title": "Gym", "start": "2026-12-01T07:00", "end": "2026-12-01T08:00",
		"calendar_id": f.home.ID, "rrule": "FREQ=WEEKLY", "tz": "Europe/Sarajevo"}, 201, &f.gym)
	f.alice.json("POST", "/api/v1/events", map[string]any{"title": "Rome", "start": "2026-12-10", "end": "2026-12-14", "all_day": true, "calendar_id": f.trips.ID}, 201, &f.rome)
	f.alice.json("POST", "/api/v1/events", map[string]any{"title": "Tea", "start": "2026-12-03T16:00", "calendar_id": f.home.ID}, 201, &f.tea)
	if code, out := f.alice.importICS(googleICS); code != 200 || out.Imported != 4 {
		t.Fatalf("import: %d %+v", code, out)
	}
	// one Gym changed: an override (RECURRENCE-ID) in the same resource
	f.alice.json("PUT", "/api/v1/events/"+occOf(t, f.alice, f.gym.EventID, "2026-12-08")+"?scope=this", map[string]any{"title": "Gym (late)", "start": "2026-12-08T19:00", "end": "2026-12-08T20:00"}, 200, nil)

	f.bobCal = firstCal(f.bob)
	f.bob.json("POST", "/api/v1/events", map[string]any{"title": "Bob's dentist", "start": "2026-12-02T09:00", "calendar_id": f.bobCal.ID}, 201, nil)
	f.bob.json("POST", "/api/v1/calendars/"+itoa64(f.bobCal.ID)+"/shares", map[string]any{"user_id": f.alice.user.ID, "role": "write"}, 200, nil)
	f.alice.json("POST", "/api/v1/events", map[string]any{"title": "Alice in Bob's calendar", "start": "2026-12-04T12:00", "calendar_id": f.bobCal.ID}, 201, nil)
	return s, f
}

// occOf is the id of an event's occurrence on a day.
func occOf(t *testing.T, c *apiClient, eventID int64, day string) string {
	t.Helper()
	var list struct {
		Events []occJSON `json:"events"`
	}
	d, _ := time.Parse("2006-01-02", day)
	c.json("GET", "/api/v1/events?from="+day+"&to="+d.AddDate(0, 0, 1).Format("2006-01-02"), nil, 200, &list)
	for _, o := range list.Events {
		if o.EventID == eventID {
			return o.ID
		}
	}
	t.Fatalf("no occurrence of %d on %s: %+v", eventID, day, list.Events)
	return ""
}

func TestChangeFeedFullIsTheExport(t *testing.T) {
	_, f := newChangeFixture(t)
	full := readChanges(f.exp, "full=1")
	export, vevents := exportVEVENTs(t, f.exp)
	if !full.Full || full.Reset {
		t.Fatalf("full: %+v", full)
	}
	// the records, one after the other, are the export's VEVENTs as written
	var got strings.Builder
	ids := map[string]bool{}
	for _, ch := range full.Changes {
		if ch.Kind != "event" || ch.Op != "upsert" || ch.Record == nil || ids[ch.ID] {
			t.Fatalf("change: %+v", ch)
		}
		ids[ch.ID] = true
		if !strings.HasPrefix(ch.Record.ICS, "BEGIN:VEVENT\r\n") || !strings.HasSuffix(ch.Record.ICS, "END:VEVENT\r\n") || strings.Contains(strings.ReplaceAll(ch.Record.ICS, "\r\n", ""), "\n") {
			t.Fatalf("record %s is not CRLF VEVENTs: %q", ch.ID, ch.Record.ICS)
		}
		got.WriteString(ch.Record.ICS)
	}
	if got.String() != vevents {
		t.Fatalf("the records are not the export's VEVENTs:\n--- records\n%s\n--- export\n%s", got.String(), vevents)
	}
	// alice's own: Gym (with its override), Tea, Rome, the Google file's four;
	// nothing of Bob's calendar, not even what alice wrote into it
	if len(full.Changes) != 7 {
		t.Errorf("%d records: %s", len(full.Changes), full.summary())
	}
	for _, w := range []string{"Gym|Gym (late)", "Tea", "Rome", "Standup|Standup (late)", "Thanksgiving", "Family dinner", "No uid"} {
		if !strings.Contains(full.summary(), "("+w+")") {
			t.Errorf("missing %s: %s", w, full.summary())
		}
	}
	if strings.Contains(full.summary(), "Bob") || strings.Contains(vevents, "Bob") {
		t.Errorf("Bob's calendar leaked: %s", full.summary())
	}
	// every VEVENT names its calendar
	for _, ch := range full.Changes {
		n := strings.Count(ch.Record.ICS, "BEGIN:VEVENT")
		if strings.Count(ch.Record.ICS, "\r\nX-WR-CALNAME:") != n {
			t.Errorf("record %s: X-WR-CALNAME on every VEVENT: %s", ch.ID, ch.Record.ICS)
		}
	}
	// meta: the export's PRODID, and no schema (the export writes none)
	top, err := ical.Parse(export)
	if err != nil {
		t.Fatal(err)
	}
	if full.Meta["prodid"] != top.Value("PRODID") || top.Value("PRODID") == "" || len(full.Meta) != 1 || top.Get("X-POCKET-SCHEMA") != nil {
		t.Errorf("meta %v, export PRODID %q", full.Meta, top.Value("PRODID"))
	}
	// what Pocket Insights rebuilds from the feed reads as the same events
	synth := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:" + full.Meta["prodid"].(string) + "\r\n" + got.String() + "END:VCALENDAR\r\n"
	back, err := ical.Parse(synth)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := componentsText(back.ChildrenNamed("VEVENT")), componentsText(top.ChildrenNamed("VEVENT")); a != b {
		t.Errorf("rebuilt:\n%s\nexport:\n%s", a, b)
	}
}

func componentsText(cs []*ical.Component) string {
	var b strings.Builder
	for _, c := range cs {
		b.WriteString(c.String())
	}
	return b.String()
}

func TestChangeFeedSinceACursor(t *testing.T) {
	s, f := newChangeFixture(t)
	ctx := context.Background()
	full := readChanges(f.exp, "full=1")
	mirror := map[string]string{}
	for _, ch := range full.Changes {
		mirror[ch.ID] = ch.Record.ICS
	}
	apply := func(a feedAnswer) {
		for _, ch := range a.Changes {
			if ch.Op == "delete" {
				delete(mirror, ch.ID)
			} else {
				mirror[ch.ID] = ch.Record.ICS
			}
		}
	}
	cur := full.Cursor
	id := func(n int64) string { return itoa64(n) }

	// nothing happened
	if a := readChanges(f.exp, "since="+cur); len(a.Changes) != 0 || a.Reset {
		t.Fatalf("nothing: %+v", a)
	}
	// someone else's change, and a sync that only moves a calendar's tokens
	// and an event's remote etag
	f.bob.json("POST", "/api/v1/events", map[string]any{"title": "Bob's lunch", "start": "2026-12-05T12:00", "calendar_id": f.bobCal.ID}, 201, nil)
	f.alice.json("POST", "/api/v1/events", map[string]any{"title": "Alice again in Bob's", "start": "2026-12-06T12:00", "calendar_id": f.bobCal.ID}, 201, nil)
	if _, err := s.store.DB.ExecContext(ctx, `UPDATE calendars SET remote_ctag = 'c2', remote_token = 't2' WHERE id = ?`, f.home.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.store.MarkPushed(ctx, f.tea.EventID, 1, "tea.ics", `"e2"`); err != nil {
		t.Fatal(err)
	}
	if a := readChanges(f.exp, "since="+cur); len(a.Changes) != 0 {
		t.Fatalf("other people's changes and sync tokens are listed: %s", a.summary())
	}

	// an event changed, one added, one deleted, an override added
	f.alice.json("PUT", "/api/v1/events/"+id(f.tea.EventID), map[string]any{"title": "Green tea"}, 200, nil)
	var dinner occJSON
	f.alice.json("POST", "/api/v1/events", map[string]any{"title": "Dinner", "start": "2026-12-07T19:00", "calendar_id": f.trips.ID}, 201, &dinner)
	f.alice.json("DELETE", "/api/v1/events/"+id(f.rome.EventID), nil, 200, nil)
	f.alice.json("PUT", "/api/v1/events/"+occOf(t, f.alice, f.gym.EventID, "2026-12-15")+"?scope=this", map[string]any{"title": "Gym (early)", "start": "2026-12-15T06:00", "end": "2026-12-15T07:00"}, 200, nil)
	a := readChanges(f.exp, "since="+cur)
	want := id(f.tea.EventID) + ":upsert(Green tea) " + id(dinner.EventID) + ":upsert(Dinner) " + id(f.rome.EventID) + ":delete " +
		id(f.gym.EventID) + ":upsert(Gym|Gym (late)|Gym (early))"
	if a.summary() != want {
		t.Fatalf("edits:\n got %s\nwant %s", a.summary(), want)
	}
	apply(a)
	cur = a.Cursor

	// a calendar renamed: its events, with the new name
	f.alice.json("PUT", "/api/v1/calendars/"+id(f.trips.ID), map[string]any{"name": "Journeys"}, 200, nil)
	a = readChanges(f.exp, "since="+cur)
	if a.summary() != id(dinner.EventID)+":upsert(Dinner)" || !strings.Contains(a.Changes[0].Record.ICS, "\r\nX-WR-CALNAME:Journeys\r\n") {
		t.Fatalf("rename: %s %+v", a.summary(), a.Changes)
	}
	apply(a)
	cur = a.Cursor

	// a calendar deleted: its events go
	own, _ := s.store.OwnCalendars(ctx, f.alice.user.ID)
	var work int64
	for _, c := range own {
		if c.Name == "Work" {
			work = c.ID
		}
	}
	workRows, _ := s.store.ListEvents(ctx, work)
	if work == 0 || len(workRows) != 3 {
		t.Fatalf("work calendar %d: %d events", work, len(workRows))
	}
	f.alice.json("DELETE", "/api/v1/calendars/"+id(work), nil, 204, nil)
	a = readChanges(f.exp, "since="+cur)
	var gone []string
	for _, r := range workRows {
		gone = append(gone, id(r.ID)+":delete")
	}
	if a.summary() != strings.Join(gone, " ") {
		t.Fatalf("calendar deleted:\n got %s\nwant %s", a.summary(), strings.Join(gone, " "))
	}
	apply(a)

	// Bob deletes his calendar (with alice's events in it): not hers
	f.bob.json("POST", "/api/v1/calendars", map[string]any{"name": "Spare"}, 201, nil)
	f.bob.json("DELETE", "/api/v1/calendars/"+id(f.bobCal.ID), nil, 204, nil)
	if b := readChanges(f.exp, "since="+a.Cursor); len(b.Changes) != 0 {
		t.Fatalf("bob's calendar: %s", b.summary())
	}

	// the mirror kept from the changes is the full listing (and so the export)
	now := readChanges(f.exp, "full=1")
	if len(now.Changes) != len(mirror) {
		t.Fatalf("mirror %d records, full %d: %s", len(mirror), len(now.Changes), now.summary())
	}
	for _, ch := range now.Changes {
		if mirror[ch.ID] != ch.Record.ICS {
			t.Errorf("record %s:\n mirror %q\n full   %q", ch.ID, mirror[ch.ID], ch.Record.ICS)
		}
	}
	// no cursor, or a broken one: a reset
	if r := readChanges(f.exp, ""); !r.Reset || len(r.Changes) != 0 {
		t.Errorf("no cursor: %+v", r)
	}
	if r := readChanges(f.exp, "since=v1.nope.1.2"); !r.Reset {
		t.Errorf("another database: %+v", r)
	}
}

func TestChangeFeedLinkScope(t *testing.T) {
	scopes := map[string]string{"pcx_export": core.ScopeMoveExport, "pcx_import": core.ScopeMoveImport, "pcx_read": "calendar:read", "pcx_search": "pocket:search calendar:write"}
	s, h := linkServer(t, "insights", scopes)
	alice := apiPerson(t, s, h, "alice@example.com", "Alice")
	alice.json("POST", "/api/v1/events", map[string]any{"title": "Dentist", "start": "2026-12-01T10:00", "calendar_id": firstCal(alice).ID}, 201, nil)
	tokens := make([]string, 0, len(scopes))
	for tok := range scopes {
		tokens = append(tokens, tok)
	}
	sort.Strings(tokens)
	for _, tok := range tokens {
		c := &apiClient{t: t, h: h, token: tok}
		code, b := c.call("GET", core.ChangesPath+"?full=1", nil)
		if want := map[bool]int{true: 200, false: 403}[tok == "pcx_export"]; code != want {
			t.Errorf("%s (%s): %d, want %d: %s", tok, scopes[tok], code, want, b)
		}
		if tok == "pcx_export" {
			var a feedAnswer
			if json.Unmarshal(b, &a) != nil || len(a.Changes) != 1 || !strings.Contains(a.Changes[0].Record.ICS, "SUMMARY:Dentist") {
				t.Errorf("export token: %s", b)
			}
		}
	}
	// only reading
	exp := &apiClient{t: t, h: h, token: "pcx_export"}
	if code, _ := exp.call("POST", core.ChangesPath, nil); code != 403 && code != 405 {
		t.Errorf("POST with move:export: %d", code)
	}
	// the person's own session reads it too
	if code, _ := alice.call("GET", core.ChangesPath+"?full=1", nil); code != 200 {
		t.Errorf("alice: %d", code)
	}
}
