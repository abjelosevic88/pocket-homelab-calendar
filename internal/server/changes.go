package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/abjelosevic88/pocket-homelab-calendar/internal/ical"
	"github.com/abjelosevic88/pocket-homelab-calendar/internal/store"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// Only what changed (docs/changes.md in pocket-homelab-core): GET
// /api/v1/pocket/changes lists the events of the person's own calendars that
// changed since a cursor, each exactly as export.ics writes it, and the ones
// gone (deleted, moved to someone else's calendar, their calendar deleted or
// given away) as deletions. Pocket Insights reads it every night instead of
// the whole export. Same link scope as the export: move:export.
//
// One kind, "event": the id is the events row id (one .ics resource), the
// record {"ics": …} is that row's VEVENTs (the master, then its overrides)
// with X-WR-CALNAME, CRLF line ends. The export's header (PRODID) is the
// feed's meta, its VTIMEZONEs are not part of a record.
var changeFeed = &core.ChangeFeed{Sources: []core.ChangeSource{
	// an event: its ics, or the calendar it is in (another X-WR-CALNAME,
	// maybe another person's). Sync bookkeeping (etag, remote_etag, dirty)
	// does not change what the export writes.
	{Kind: "event", Table: "events", ID: "{row}.id", Owner: "(SELECT user_id FROM calendars WHERE id = {row}.calendar_id)",
		Columns: []string{"ics", "calendar_id"}},
	// a calendar renamed (X-WR-CALNAME), given to another person or deleted
	// (the trigger runs before the cascade): every event of it. Its sync
	// tokens, ctag and seq change all the time and change no event.
	{Kind: "event", Table: "calendars", Columns: []string{"name", "user_id"},
		Rows: "SELECT {row}.user_id AS owner, e.id AS id FROM events e WHERE e.calendar_id = {row}.id"},
}}

// changeReader is the person's side of the feed: their own calendars
// (OwnCalendars, as export.ics), their user id as the owner.
func (s *Server) changeReader() core.ChangeReader {
	return core.ChangeReader{
		Owner: func(r *http.Request) (string, error) {
			return strconv.FormatInt(userFrom(r.Context()).ID, 10), nil
		},
		Meta: func(r *http.Request) (map[string]any, error) {
			return map[string]any{"prodid": exportProdID()}, nil
		},
		Load: func(r *http.Request, kind string, ids []string) (map[string]any, error) {
			var want []int64
			for _, id := range ids {
				if n, err := strconv.ParseInt(id, 10, 64); err == nil {
					want = append(want, n)
				}
			}
			ctx := r.Context()
			rows, err := s.store.EventsByIDs(ctx, want)
			if err != nil {
				return nil, err
			}
			byCal := map[int64][]*store.EventRow{}
			for _, row := range rows {
				byCal[row.CalendarID] = append(byCal[row.CalendarID], row)
			}
			out := map[string]any{}
			err = s.ownEventRecords(ctx, userFrom(ctx).ID, func(c *store.Calendar) ([]*store.EventRow, error) {
				return byCal[c.ID], nil
			}, func(id int64, ics string) { out[strconv.FormatInt(id, 10)] = map[string]any{"ics": ics} })
			return out, err
		},
		IDs: func(r *http.Request, kind string) ([]string, error) {
			ctx := r.Context()
			var ids []string
			err := s.ownEventRecords(ctx, userFrom(ctx).ID, func(c *store.Calendar) ([]*store.EventRow, error) {
				return s.store.ListEvents(ctx, c.ID)
			}, func(id int64, _ string) { ids = append(ids, strconv.FormatInt(id, 10)) })
			return ids, err
		},
	}
}

// ownEventRecords renders the events rows of the person's own calendars
// that rowsOf gives, each through exportCalendar as export.ics writes it,
// in the export's order. A row the export leaves out (no VEVENT in it) gives
// no record.
func (s *Server) ownEventRecords(ctx context.Context, uid int64, rowsOf func(*store.Calendar) ([]*store.EventRow, error), record func(id int64, ics string)) error {
	own, err := s.store.OwnCalendars(ctx, uid)
	if err != nil {
		return err
	}
	for _, c := range own {
		rows, err := rowsOf(c)
		if err != nil {
			return err
		}
		byRow := s.exportCalendar(ical.NewCalendar(), c, rows)
		for _, row := range rows {
			evs := byRow[row.ID]
			if len(evs) == 0 {
				continue
			}
			var b strings.Builder
			for _, ev := range evs {
				b.WriteString(ev.String())
			}
			record(row.ID, b.String())
		}
	}
	return nil
}
