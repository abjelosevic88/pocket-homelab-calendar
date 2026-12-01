package sdk

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Only what changed (docs/changes.md). An app that keeps its data in SQLite
// can offer, next to its full export, a feed of the records that changed
// since the last time a reader asked, deletions included:
//
//	GET /api/v1/pocket/changes?since=<cursor>
//
// SQLite triggers write every insert, update and delete of the listed tables
// into a journal (pocket_changes) inside the same transaction, so nothing is
// missed whatever code path made the change. The feed reads the journal for
// one person, loads the current state of each record it names through the
// app (in the same shape the app's export uses), and lists the ones that no
// longer exist (or the person no longer sees) as deletions.
//
// The feed is part of the export: it is reached with the same link scope,
// move:export, and carries only what the full export would carry. A cursor
// that the journal can no longer vouch for (pruned, a restored database, a
// different database, garbage) answers "reset": the reader takes the full
// export once more and keeps the cursor it was given.

// ChangesPath is where an app serves its change feed.
const ChangesPath = "/api/v1/pocket/changes"

// ChangesFormat names the feed's document format.
const ChangesFormat = "pocket-changes/1"

// ChangeSource is one table whose rows make up records of one kind. In ID
// and Owner, {row} stands for the row (NEW or OLD in the trigger):
//
//	{Kind: "transaction", Table: "transactions", ID: "{row}.id", Owner: "{row}.user_id"}
//	{Kind: "invoice", Table: "invoice_lines", ID: "{row}.invoice_id", Owner: "(SELECT user_id FROM invoices WHERE id = {row}.invoice_id)"}
//
// A child table names its parent's kind and id, so a changed line is a
// changed invoice. Owner is whatever the app's ChangeReader.Owner returns for
// the person (a user id as text, an email…); a row whose owner is NULL
// (a child whose parent is already gone) is not journalled: the parent's own
// delete is.
//
// Rows, instead of ID and Owner, fans one row out to many records: a SELECT
// with the columns owner and id, e.g. every event of a calendar that was
// renamed or deleted:
//
//	{Kind: "event", Table: "calendars", Columns: []string{"name", "user_id"},
//	 Rows: "SELECT {row}.user_id AS owner, e.id AS id FROM events e WHERE e.calendar_id = {row}.id"}
//
// Its delete trigger runs before the row goes, so rows that a foreign key
// cascades away are still there to be named.
//
// Columns, when set, limits the update trigger to changes of these columns
// (a sync token or a "last seen" that changes all the time is not a change
// of the record).
type ChangeSource struct {
	Kind    string
	Table   string
	ID      string
	Owner   string
	Rows    string
	Columns []string
}

// ChangeFeed is an app's change feed.
type ChangeFeed struct {
	Sources []ChangeSource
	// Keep is how long the journal remembers a change (default 35 days). A
	// reader whose cursor is older gets a reset and takes the full export.
	Keep time.Duration
	// PageSize is the most journal rows one answer covers (default 5000);
	// more are left for the next page ("more": true).
	PageSize int
}

// ChangeReader is the app's side of the feed, as the person the request
// acts for (a link token of theirs, or their session).
type ChangeReader struct {
	// Owner is the person's owner value, as the Sources' Owner expressions
	// give it.
	Owner func(r *http.Request) (string, error)
	// Meta are the export's top-level facts (format, version, schema
	// version, home currency…), sent with every answer.
	Meta func(r *http.Request) (map[string]any, error)
	// Load returns the records of one kind among ids that exist and that the
	// person sees, by id, each shaped as in the app's export. An id left out
	// is a deletion.
	Load func(r *http.Request, kind string, ids []string) (map[string]any, error)
	// IDs lists every record of one kind the person sees (the full mode:
	// ?full=1 sends them all, a complete inventory).
	IDs func(r *http.Request, kind string) ([]string, error)
}

// Change is one entry of the feed.
type Change struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Op     string `json:"op"` // upsert | delete
	Record any    `json:"record,omitempty"`
}

// Changes is one answer of the feed.
type Changes struct {
	Format string `json:"format"`
	// Since is the cursor asked for; Cursor is the one to ask with next.
	Since  string `json:"since"`
	Cursor string `json:"cursor"`
	// Reset: the feed cannot say what changed since Since (none given,
	// pruned, restored, another database). Changes is empty; take the full
	// export, then ask with Cursor.
	Reset  bool   `json:"reset"`
	Reason string `json:"reason,omitempty"`
	// Full: asked with full=1, Changes is every record the person has
	// (all upserts): anything a reader holds that is not listed is gone.
	Full bool `json:"full"`
	// More: there are more changes; ask again with Cursor at once.
	More    bool           `json:"more"`
	Meta    map[string]any `json:"meta,omitempty"`
	Changes []Change       `json:"changes"`
}

var sqlIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

const (
	changeOpUpsert = "upsert"
	changeOpDelete = "delete"
)

// Install creates the journal and (re)creates one trigger per table and
// operation. Call it at every start, after the app's migrations: a migration
// that rebuilds a table drops its triggers, and Install puts them back.
func (f *ChangeFeed) Install(ctx context.Context, db *sql.DB) error {
	if f == nil || db == nil {
		return errors.New("changes: no feed or no database")
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS pocket_changes (
			seq   INTEGER PRIMARY KEY AUTOINCREMENT,
			owner TEXT NOT NULL,
			kind  TEXT NOT NULL,
			id    TEXT NOT NULL,
			at    INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS pocket_changes_owner ON pocket_changes(owner, seq)`,
		`CREATE TABLE IF NOT EXISTS pocket_changes_meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`,
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("changes: %w", err)
		}
	}
	// The journal's identity: a cursor from another database is never taken.
	var b [8]byte
	_, _ = rand.Read(b[:])
	if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO pocket_changes_meta(k, v) VALUES ('log', ?), ('pruned', '0')`, hex.EncodeToString(b[:])); err != nil {
		return fmt.Errorf("changes: %w", err)
	}
	// Drop the triggers of sources no longer listed, then (re)create the rest.
	want := map[string]bool{}
	for _, src := range f.Sources {
		if !sqlIdent.MatchString(src.Table) || src.Kind == "" || (src.Rows == "") == (src.ID == "" || src.Owner == "") {
			return fmt.Errorf("changes: source %+v needs a table, a kind, and either ID and Owner or Rows", src)
		}
		for _, c := range src.Columns {
			if !sqlIdent.MatchString(c) {
				return fmt.Errorf("changes: source %s: column %q", src.Table, c)
			}
		}
		for _, op := range []string{"ins", "upd", "del"} {
			want[triggerName(src, op)] = true
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'pocket_changes_%'`)
	if err != nil {
		return fmt.Errorf("changes: %w", err)
	}
	var stale []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil && !want[n] {
			stale = append(stale, n)
		}
	}
	rows.Close()
	for _, n := range stale {
		if _, err := db.ExecContext(ctx, `DROP TRIGGER IF EXISTS "`+n+`"`); err != nil {
			return fmt.Errorf("changes: %w", err)
		}
	}
	for _, src := range f.Sources {
		for _, s := range triggerSQL(src) {
			if _, err := db.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("changes: trigger on %s: %w", src.Table, err)
			}
		}
	}
	// the journal is also pruned when it is read; at every start too, so it
	// stays small when nobody reads it
	_ = f.Prune(ctx, db, time.Now())
	return nil
}

// DropChangeTriggers removes the feed's triggers (the journal stays). Call
// it before the app's migrations run: a migration that rebuilds a table
// (CREATE new, DROP old, RENAME) fails while another table's trigger names
// the old one ("error in trigger …: no such table"). Install puts the
// triggers back after the migrations; changes made by the migrations
// themselves are not journalled (a reader's next full listing covers them).
func DropChangeTriggers(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}) error {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'pocket\_changes\_%' ESCAPE '\'`)
	if err != nil {
		return fmt.Errorf("changes: %w", err)
	}
	var names []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			names = append(names, n)
		}
	}
	rows.Close()
	for _, n := range names {
		if _, err := db.ExecContext(ctx, `DROP TRIGGER IF EXISTS "`+strings.ReplaceAll(n, `"`, `""`)+`"`); err != nil {
			return fmt.Errorf("changes: %w", err)
		}
	}
	return nil
}

func triggerName(src ChangeSource, op string) string {
	k := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, src.Kind)
	return "pocket_changes_" + src.Table + "_" + k + "_" + op
}

func triggerSQL(src ChangeSource) []string {
	at := `CAST((julianday('now') - 2440587.5) * 86400000000 AS INTEGER)` // µs since 1970
	expr := func(e, row string) string { return strings.ReplaceAll(e, "{row}", row) }
	ins := func(row, also string) string {
		if src.Rows != "" {
			return fmt.Sprintf(`INSERT INTO pocket_changes(owner, kind, id, at) SELECT CAST(owner AS TEXT), %s, CAST(id AS TEXT), %s FROM (%s) WHERE owner IS NOT NULL AND id IS NOT NULL;`,
				sqlQuote(src.Kind), at, expr(src.Rows, row))
		}
		return fmt.Sprintf(`INSERT INTO pocket_changes(owner, kind, id, at) SELECT CAST(o AS TEXT), %s, CAST(i AS TEXT), %s FROM (SELECT (%s) AS o, (%s) AS i) WHERE o IS NOT NULL AND i IS NOT NULL%s;`,
			sqlQuote(src.Kind), at, expr(src.Owner, row), expr(src.ID, row), also)
	}
	// An update journals the row as it is now and, when its owner or id
	// moved, as it was (the old owner sees it go). A fan-out journals both.
	old := ins("OLD", fmt.Sprintf(" AND ((%s) IS NOT (%s) OR (%s) IS NOT (%s))",
		expr(src.Owner, "OLD"), expr(src.Owner, "NEW"), expr(src.ID, "OLD"), expr(src.ID, "NEW")))
	del := "AFTER"
	if src.Rows != "" {
		old, del = ins("OLD", ""), "BEFORE"
	}
	of := ""
	if len(src.Columns) > 0 {
		of = ` OF "` + strings.Join(src.Columns, `", "`) + `"`
	}
	var out []string
	for _, op := range []string{"ins", "upd", "del"} {
		out = append(out, `DROP TRIGGER IF EXISTS "`+triggerName(src, op)+`"`)
	}
	out = append(out,
		fmt.Sprintf(`CREATE TRIGGER "%s" AFTER INSERT ON "%s" BEGIN %s END`, triggerName(src, "ins"), src.Table, ins("NEW", "")),
		fmt.Sprintf(`CREATE TRIGGER "%s" AFTER UPDATE%s ON "%s" BEGIN %s %s END`, triggerName(src, "upd"), of, src.Table, ins("NEW", ""), old),
		fmt.Sprintf(`CREATE TRIGGER "%s" %s DELETE ON "%s" BEGIN %s END`, triggerName(src, "del"), del, src.Table, ins("OLD", "")),
	)
	return out
}

func sqlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// cursor: v1.<log>.<seq>.<at>. The seq is the last journal row covered; its
// at proves the row is the one the reader saw (a restored database reuses
// seq numbers for other changes).
type changeCursor struct {
	log string
	seq int64
	at  int64
}

func (c changeCursor) String() string {
	return fmt.Sprintf("v1.%s.%d.%d", c.log, c.seq, c.at)
}

func parseChangeCursor(s string) (changeCursor, bool) {
	p := strings.Split(s, ".")
	if len(p) != 4 || p[0] != "v1" || p[1] == "" {
		return changeCursor{}, false
	}
	seq, err1 := strconv.ParseInt(p[2], 10, 64)
	at, err2 := strconv.ParseInt(p[3], 10, 64)
	if err1 != nil || err2 != nil || seq < 0 {
		return changeCursor{}, false
	}
	return changeCursor{log: p[1], seq: seq, at: at}, true
}

// head is the cursor at the journal's newest row.
func changeHead(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, log string) (changeCursor, error) {
	c := changeCursor{log: log}
	err := q.QueryRowContext(ctx, `SELECT seq, at FROM pocket_changes ORDER BY seq DESC LIMIT 1`).Scan(&c.seq, &c.at)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	return c, err
}

// Cursor is the feed's current head: what a reader keeps after taking the
// full export (taken before the export, so nothing in between is missed).
func (f *ChangeFeed) Cursor(ctx context.Context, db *sql.DB) (string, error) {
	var log string
	if err := db.QueryRowContext(ctx, `SELECT v FROM pocket_changes_meta WHERE k = 'log'`).Scan(&log); err != nil {
		return "", fmt.Errorf("changes: %w", err)
	}
	c, err := changeHead(ctx, db, log)
	if err != nil {
		return "", err
	}
	return c.String(), nil
}

// Prune forgets changes older than Keep, always keeping the newest row (the
// head cursor stays checkable).
func (f *ChangeFeed) Prune(ctx context.Context, db *sql.DB, now time.Time) error {
	keep := f.Keep
	if keep <= 0 {
		keep = 35 * 24 * time.Hour
	}
	cut := now.Add(-keep).UnixMicro()
	var upto sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MAX(seq) FROM pocket_changes WHERE at < ? AND seq < (SELECT MAX(seq) FROM pocket_changes)`, cut).Scan(&upto); err != nil || !upto.Valid {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM pocket_changes WHERE seq <= ?`, upto.Int64); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pocket_changes_meta SET v = CAST(MAX(CAST(v AS INTEGER), ?) AS TEXT) WHERE k = 'pruned'`, upto.Int64); err != nil {
		return err
	}
	return tx.Commit()
}

// Read answers one request of the feed (Handler writes it as JSON).
func (f *ChangeFeed) Read(r *http.Request, db *sql.DB, rd ChangeReader) (*Changes, error) {
	ctx := r.Context()
	since := r.URL.Query().Get("since")
	out := &Changes{Format: ChangesFormat, Since: since, Changes: []Change{}}
	owner, err := rd.Owner(r)
	if err != nil {
		return nil, err
	}
	if rd.Meta != nil {
		if out.Meta, err = rd.Meta(r); err != nil {
			return nil, err
		}
	}
	page := f.PageSize
	if page <= 0 {
		page = 5000
	}
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n < page {
		page = n
	}
	if rand2() == 0 { // now and then, and never in the reader's way
		_ = f.Prune(ctx, db, time.Now())
	}

	// One read transaction: the head, the check of the cursor and the
	// journal rows all see the same state.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var log, prunedS string
	if err := tx.QueryRowContext(ctx, `SELECT v FROM pocket_changes_meta WHERE k = 'log'`).Scan(&log); err != nil {
		return nil, fmt.Errorf("changes: the journal is not installed: %w", err)
	}
	_ = tx.QueryRowContext(ctx, `SELECT v FROM pocket_changes_meta WHERE k = 'pruned'`).Scan(&prunedS)
	pruned, _ := strconv.ParseInt(prunedS, 10, 64)
	head, err := changeHead(ctx, tx, log)
	if err != nil {
		return nil, err
	}
	reset := func(why string) (*Changes, error) {
		out.Reset, out.Reason, out.Cursor = true, why, head.String()
		return out, nil
	}
	if r.URL.Query().Get("full") == "1" {
		if rd.IDs == nil {
			return nil, errors.New("changes: the app has no full mode")
		}
		out.Full, out.Cursor = true, head.String()
		_ = tx.Rollback()
		return out, f.loadAll(r, rd, out)
	}
	if since == "" {
		return reset("no cursor: take the full export (or ask with full=1), then ask with this cursor")
	}
	c, ok := parseChangeCursor(since)
	switch {
	case !ok:
		return reset("the cursor is not one this feed gave")
	case c.log != log:
		return reset("the cursor is from another database")
	case c.seq > head.seq:
		return reset("the cursor is ahead of the journal (the database was restored)")
	case pruned > 0 && c.seq <= pruned:
		return reset("the changes since the cursor are no longer kept")
	case c.seq > 0:
		var at int64
		err := tx.QueryRowContext(ctx, `SELECT at FROM pocket_changes WHERE seq = ?`, c.seq).Scan(&at)
		if err != nil || at != c.at {
			return reset("the cursor does not match the journal (the database was restored)")
		}
	}

	rows, err := tx.QueryContext(ctx, `SELECT seq, at, kind, id FROM pocket_changes WHERE owner = ? AND seq > ? AND seq <= ? ORDER BY seq LIMIT ?`,
		owner, c.seq, head.seq, page+1)
	if err != nil {
		return nil, err
	}
	type key struct{ kind, id string }
	seen := map[key]bool{}
	var order []key
	next := head
	n := 0
	for rows.Next() {
		var seq, at int64
		var k key
		if err := rows.Scan(&seq, &at, &k.kind, &k.id); err != nil {
			rows.Close()
			return nil, err
		}
		n++
		if n > page {
			out.More = true
			break
		}
		next = changeCursor{log: log, seq: seq, at: at}
		if !seen[k] {
			seen[k] = true
			order = append(order, k)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !out.More {
		next = head
	}
	out.Cursor = next.String()
	_ = tx.Rollback()

	// The records as they are now, one kind at a time.
	byKind := map[string][]string{}
	var kinds []string
	for _, k := range order {
		if byKind[k.kind] == nil {
			kinds = append(kinds, k.kind)
		}
		byKind[k.kind] = append(byKind[k.kind], k.id)
	}
	sort.Strings(kinds)
	have := map[key]any{}
	for _, kind := range kinds {
		for ids := byKind[kind]; len(ids) > 0; {
			n := min(len(ids), 500)
			recs, err := rd.Load(r, kind, ids[:n])
			if err != nil {
				return nil, fmt.Errorf("changes: loading %s: %w", kind, err)
			}
			for id, rec := range recs {
				have[key{kind, id}] = rec
			}
			ids = ids[n:]
		}
	}
	for _, k := range order {
		if rec, ok := have[k]; ok {
			out.Changes = append(out.Changes, Change{Kind: k.kind, ID: k.id, Op: changeOpUpsert, Record: rec})
		} else {
			out.Changes = append(out.Changes, Change{Kind: k.kind, ID: k.id, Op: changeOpDelete})
		}
	}
	return out, nil
}

// Kinds are the feed's kinds, in the order the sources first name them.
func (f *ChangeFeed) Kinds() []string {
	var out []string
	seen := map[string]bool{}
	for _, src := range f.Sources {
		if !seen[src.Kind] {
			seen[src.Kind] = true
			out = append(out, src.Kind)
		}
	}
	return out
}

// loadAll is the full mode: every record of every kind, in id order.
func (f *ChangeFeed) loadAll(r *http.Request, rd ChangeReader, out *Changes) error {
	for _, kind := range f.Kinds() {
		ids, err := rd.IDs(r, kind)
		if err != nil {
			return fmt.Errorf("changes: listing %s: %w", kind, err)
		}
		for len(ids) > 0 {
			n := min(len(ids), 500)
			recs, err := rd.Load(r, kind, ids[:n])
			if err != nil {
				return fmt.Errorf("changes: loading %s: %w", kind, err)
			}
			for _, id := range ids[:n] {
				if rec, ok := recs[id]; ok {
					out.Changes = append(out.Changes, Change{Kind: kind, ID: id, Op: changeOpUpsert, Record: rec})
				}
			}
			ids = ids[n:]
		}
	}
	return nil
}

// Handler serves the feed at ChangesPath. Mount it behind the app's normal
// auth; a link token reaches it through LinkAllows (move:export).
func (f *ChangeFeed) Handler(db *sql.DB, rd ChangeReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := f.Read(r, db, rd)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "the change feed could not be read"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(out)
	}
}

// LinkAllows reports whether a link token with these scopes may read the
// feed: GET ChangesPath with move:export, nothing else.
func (f *ChangeFeed) LinkAllows(scopes []string, r *http.Request) bool {
	if f == nil || r == nil || r.URL.Path != ChangesPath || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	for _, s := range scopes {
		if s == ScopeMoveExport {
			return true
		}
	}
	return false
}

// rand2 is 0 about one time in 50.
func rand2() int {
	var b [1]byte
	_, _ = rand.Read(b[:])
	return int(b[0]) % 50
}
