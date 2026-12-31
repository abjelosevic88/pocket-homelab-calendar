// Package server wires the HTTP API, the CalDAV server, external calendar
// accounts, Pocket app overlays, reminders, auth and the embedded SPA.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"golang.org/x/crypto/bcrypt"

	"github.com/abjelosevic88/pocket-homelab-calendar/internal/config"
	"github.com/abjelosevic88/pocket-homelab-calendar/internal/store"
	core "github.com/abjelosevic88/pocket-homelab-core/sdk"
)

// Version is injected at build time.
var Version = "dev"

// Server holds dependencies.
type Server struct {
	cfg   *config.Config
	store *store.Store
	log   *slog.Logger
	webFS fs.FS
	http  *http.Client

	started  time.Time
	requests atomic.Int64
	errors   atomic.Int64
	changed  atomic.Int64 // bumps on every write; GET /changes

	core    *core.Client
	coreMu  sync.Mutex
	coreOK  bool
	coreErr string

	oidc   *oidcProvider
	oidcMu sync.Mutex

	linkApps sync.Map // pcx_ token → acting app slug

	syncMu  sync.Mutex
	syncing map[int64]bool // account ids being synced
	syncNow chan int64     // account id to sync right away

	overlayMu    sync.Mutex
	overlayCache map[string]overlayCacheEntry

	contacts contactsCache // Pocket Contacts: how each person reaches it, guest lookups

	imipMu   sync.Mutex
	imipPoke chan struct{} // wakes the durable iMIP action worker
}

// New creates a server.
func New(cfg *config.Config, st *store.Store, log *slog.Logger, webFS fs.FS) *Server {
	ua := "PocketCalendar/" + Version + " (+https://github.com/abjelosevic88/pocket-homelab-calendar)"
	s := &Server{cfg: cfg, store: st, log: log, webFS: webFS, started: time.Now(), syncing: map[int64]bool{}, syncNow: make(chan int64, 64), overlayCache: map[string]overlayCacheEntry{}, imipPoke: make(chan struct{}, 1)}
	s.http = &http.Client{Timeout: 60 * time.Second}
	s.core = core.New(cfg.CoreURL, core.Options{DB: st.DB, TokenFile: cfg.DataDir + "/core.token", UserAgent: ua, ServiceCache: time.Minute, ServiceStale: 15 * time.Minute})
	s.oidc = &oidcProvider{issuerURL: cfg.OIDCIssuer}
	return s
}

// isOwner reports whether uid is the account the box was set up with.
func (s *Server) isOwner(ctx context.Context, uid int64) bool {
	return uid > 0 && uid == s.store.OwnerID(ctx)
}

// Bootstrap seeds the first admin (if configured), demo data and starts the workers.
func (s *Server) Bootstrap(ctx context.Context) error {
	// the change feed's journal and triggers, after the migrations (store.Open)
	if err := changeFeed.Install(ctx, s.store.DB); err != nil {
		return err
	}
	if err := s.core.Start(ctx); err != nil {
		return err
	}
	n, err := s.store.CountUsers(ctx)
	if err != nil {
		return err
	}
	if n == 0 && s.cfg.AuthMode == "local" && s.cfg.AdminEmail != "" && s.cfg.AdminPassword != "" {
		if len(s.cfg.AdminPassword) < 8 {
			return errors.New("ADMIN_PASSWORD must be at least 8 characters")
		}
		h, _ := bcrypt.GenerateFromPassword([]byte(s.cfg.AdminPassword), bcrypt.DefaultCost)
		u := &store.User{Email: s.cfg.AdminEmail, Name: s.cfg.AdminName, PasswordHash: string(h), Role: "admin"}
		if err := s.store.CreateUser(ctx, u); err != nil {
			return err
		}
		s.seedUser(ctx, u)
		st, _ := s.store.GetSettings(ctx, 0)
		st.SetupComplete = true
		if err := s.store.SaveBoxSettings(ctx, st); err != nil {
			return err
		}
		s.log.Info("admin user created from environment", "email", u.Email)
	}
	if s.cfg.DemoData {
		if err := s.seedDemo(ctx); err != nil {
			return err
		}
	}
	_ = s.store.PurgeSessions(ctx)
	s.changed.Store(time.Now().UnixNano())
	if err := s.loadSecretKey(); err != nil {
		return err
	}
	go s.housekeeping(ctx)
	go s.reminderLoop(ctx)
	go s.syncLoop(ctx)
	go s.imipActionLoop(ctx)
	if s.core.Configured() {
		go s.coreLoop(ctx)
	}
	return nil
}

// housekeeping prunes recently deleted events, the log and sessions once an hour.
func (s *Server) housekeeping(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		s.store.PurgeDeleted(ctx, 30)
		for _, uid := range s.store.UserIDs(ctx) {
			s.store.PruneActivity(ctx, uid, 3000)
		}
		_ = s.store.PurgeSessions(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// touch records that something changed (the UI polls /changes).
func (s *Server) touch() { s.changed.Store(time.Now().UnixNano()) }

func init() {
	for _, m := range []string{"PROPFIND", "PROPPATCH", "REPORT", "MKCALENDAR", "MKCOL", "MOVE", "COPY", "LOCK", "UNLOCK"} {
		chi.RegisterMethod(m)
	}
}

// Router builds the chi router.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	if s.cfg.TrustProxy {
		r.Use(middleware.RealIP)
	}
	r.Use(middleware.RequestID)
	r.Use(s.logging)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Compress(5, "application/json", "text/html", "text/css", "application/javascript", "text/plain", "text/calendar", "application/xml", "text/xml"))

	r.Get("/pocket-ask.js", s.core.AskWidget("calendar"))
	r.Get("/healthz", s.handleHealth)
	r.Get("/readyz", s.handleReady)
	r.Get("/api/health", s.handleHealth)
	if s.cfg.MetricsEnabled {
		r.Get("/metrics", s.handleMetrics)
	}

	// CalDAV: /dav/… and the Nextcloud-shaped alias; the well-known redirect.
	r.Handle("/.well-known/caldav", http.RedirectHandler("/dav/", http.StatusMovedPermanently))
	r.Handle("/.well-known/caldav/", http.RedirectHandler("/dav/", http.StatusMovedPermanently))
	r.Handle("/dav", http.HandlerFunc(s.handleDAV))
	r.Handle("/dav/*", http.HandlerFunc(s.handleDAV))
	r.Handle("/remote.php/dav", http.HandlerFunc(s.handleDAV))
	r.Handle("/remote.php/dav/*", http.HandlerFunc(s.handleDAV))
	r.Handle("/principals/*", http.HandlerFunc(s.handleDAV))

	// The secret calendar feeds.
	r.Get("/feed/cal/{token}", s.handleCalendarFeed)
	r.Get("/feed/user/{token}", s.handleUserFeed)

	r.Route("/api/v1", func(r chi.Router) {
		r.Use(middleware.Timeout(180 * time.Second))
		r.Post("/auth/login", s.handleLogin)
		r.Post("/auth/setup", s.handleSetup)
		r.Get("/auth/status", s.handleAuthStatus)
		r.Get("/auth/oidc/start", s.handleOIDCStart)
		r.Get("/auth/oidc/callback", s.handleOIDCCallback)
		r.Post("/client-error", s.handleClientError)
		s.publicAccountRoutes(r)

		r.Group(func(r chi.Router) {
			r.Use(s.requireAuth)
			r.Post("/auth/logout", s.handleLogout)
			r.Get("/auth/me", s.handleMe)
			r.Put("/auth/me", s.handleUpdateMe)
			r.Get("/changes", s.handleChanges)

			r.Get("/calendars", s.handleListCalendars)
			r.Post("/calendars", s.handleCreateCalendar)
			r.Post("/calendars/reorder", s.handleReorderCalendars)
			r.Put("/calendars/{id}", s.handleUpdateCalendar)
			r.Delete("/calendars/{id}", s.handleDeleteCalendar)
			r.Post("/calendars/{id}/leave", s.handleLeaveCalendar)
			r.Post("/calendars/{id}/feed/rotate", s.handleRotateCalendarFeed)
			r.Get("/calendars/{id}/shares", s.handleListShares)
			r.Post("/calendars/{id}/shares", s.handleCreateShare)
			r.Put("/shares/{sid}", s.handleUpdateShare)
			r.Delete("/shares/{sid}", s.handleDeleteShare)
			r.Get("/calendars/{id}/export.ics", s.handleExportCalendar)
			r.Post("/calendars/{id}/import", s.handleImport)

			r.Get("/events", s.handleListEvents)
			r.Post("/events", s.handleCreateEvent)
			r.Post("/events/quick", s.handleQuickAdd)
			r.Post("/events/imip", s.handleIMIP)
			r.Post("/meetings/new", s.handleNewMeeting)
			r.Get("/integrations", s.handleIntegrations)
			r.Put("/integrations/{id}", s.handleSaveIntegration)
			r.Get("/events/{id}", s.handleGetEvent)
			r.Put("/events/{id}", s.handleUpdateEvent)
			r.Delete("/events/{id}", s.handleDeleteEvent)
			r.Post("/events/{id}/rsvp", s.handleRSVP)
			r.Post("/events/{id}/duplicate", s.handleDuplicateEvent)
			r.Get("/events/{id}/ics", s.handleEventICS)
			r.Get("/invitations", s.handleInvitations)
			r.Get("/search", s.handleSearch)
			r.Get("/people", s.handlePeople)
			r.Get("/freebusy", s.handleFreeBusy)
			r.Get("/deleted", s.handleListDeleted)
			r.Post("/deleted/{id}/restore", s.handleRestoreDeleted)
			r.Delete("/deleted/{id}", s.handleForgetDeleted)
			r.Get("/activity", s.handleActivity)

			s.overlayRoutes(r)
			s.contactsRoutes(r)
			s.accountRoutes(r)

			r.Get("/feeds", s.handleFeeds)
			r.Post("/feeds/rotate", s.handleRotateFeed)

			r.Get("/users", s.handleListUsers)
			r.Post("/users", s.handleCreateUser)
			r.Put("/users/{id}", s.handleUpdateUser)
			r.Delete("/users/{id}", s.handleDeleteUser)

			r.Get("/settings", s.handleGetSettings)
			r.Put("/settings", s.handlePutSettings)
			r.Get("/settings/system", s.handleSystemInfo)
			r.Post("/notify/test", s.handleTestNotify)

			r.Get("/tokens", s.handleListTokens)
			r.Post("/tokens", s.handleCreateToken)
			r.Delete("/tokens/{id}", s.handleDeleteToken)

			r.Get("/backup", s.handleBackup)
			r.Get("/export.ics", s.handleExportAll)
			r.Post("/import", s.handleImportAny)
			r.Get(strings.TrimPrefix(core.PortablePath, "/api/v1"), portable.Handler())
			r.Get(strings.TrimPrefix(core.ChangesPath, "/api/v1"), changeFeed.Handler(s.store.DB, s.changeReader()))

			r.Get("/pocket/search", core.SearchHandler(s.pocketSearch))
			r.Get("/pocket/day/{date}", core.DayHandler(s.pocketDay))
			r.Get("/pocket/widget", core.WidgetHandler(s.pocketWidget))
			r.Post("/pocket/capture", capabilities.Capture.CaptureHandler(s.pocketCapture))
		})
	})

	r.NotFound(s.handleSPA)
	return r
}

// ---------- helpers ----------

func (s *Server) logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.requests.Add(1)
		if ww.Status() >= 500 {
			s.errors.Add(1)
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			return
		}
		s.log.Debug("http", "method", r.Method, "path", r.URL.Path, "status", ww.Status(), "dur", time.Since(start).String(), "ip", r.RemoteAddr)
	})
}

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: msg})
}

type userError struct{ msg string }

func (e userError) Error() string { return e.msg }

func badRequest(msg string) error { return userError{msg} }

func (s *Server) fail(w http.ResponseWriter, err error, context string) {
	var ue userError
	var fb forbidden
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, store.ErrConflict):
		writeErr(w, http.StatusConflict, "already there")
		return
	case errors.As(err, &ue):
		writeErr(w, http.StatusBadRequest, ue.msg)
		return
	case errors.As(err, &fb):
		writeErr(w, http.StatusForbidden, fb.msg)
		return
	case errors.Is(err, store.ErrPrecondition):
		writeErr(w, http.StatusPreconditionFailed, "the event changed meanwhile — reload it")
		return
	case errors.Is(err, store.ErrUIDTaken):
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	s.log.Error(context, "err", err)
	writeErr(w, http.StatusInternalServerError, context+": "+err.Error())
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 16<<20))
	return dec.Decode(v)
}

func idParam(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return n
}

func queryInt(r *http.Request, name string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(name))
	return n
}

func queryInt64(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(r.URL.Query().Get(name), 10, 64)
	return n
}

func queryBool(r *http.Request, name string) bool {
	v := strings.ToLower(r.URL.Query().Get(name))
	return v == "1" || v == "true" || v == "yes"
}

func me(r *http.Request) int64 { return actorID(r.Context()) }

// ---------- Pocket Core ----------

// coreLoop registers with Core on start (retrying until it answers) and
// re-registers every 30 minutes so version and last-seen stay fresh.
func (s *Server) coreLoop(ctx context.Context) {
	wait := 5 * time.Second
	for {
		err := s.registerWithCore(ctx)
		s.coreMu.Lock()
		s.coreOK, s.coreErr = err == nil, ""
		if err != nil {
			s.coreErr = err.Error()
		}
		s.coreMu.Unlock()
		if err != nil {
			s.log.Warn("pocket core: registration failed, retrying", "err", err, "in", wait.String())
		} else {
			wait = 30 * time.Minute
			s.reportModes(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err != nil && wait < 5*time.Minute {
			wait *= 2
		}
	}
}

// manifest is what Calendar tells Pocket Core about itself.
func (s *Server) manifest() core.Manifest {
	m := core.Manifest{
		Slug: "calendar", Name: "Pocket Calendar", Category: "Everyday",
		Description: "A shared family calendar: day, week, month, year and agenda views, calendars shared with people on the box, invitations with RSVP, free/busy, reminders pushed from the server, a CalDAV server for phones, iCloud/Google/Nextcloud/CalDAV accounts and ICS feeds, and your tasks, trips, habits and bills from the other Pocket apps on the same grid.",
		Icon:        "/favicon.svg", Version: Version,
		URL: s.cfg.CoreAppURL, PublicURL: s.cfg.BaseURL, HealthPath: "/healthz", EnvPrefix: "CALENDAR",
		Publishes: []string{"calendar.created", "calendar.updated", "calendar.deleted", "calendar.invited", "calendar.rsvp", "calendar.reminder"},
		Offers:    linkOffers,
		Uses: append(overlayUses(), core.Use{
			App: "mail", Scopes: []string{"mail:send"},
			Reason: "Send .ics calendar invitations, updates and cancellations to external guests from your own mail account",
		}),
		Services:  serviceUses,
		Portable:  portable,
		// what Search, Day and Hub may ask (the pocket:* offers come with it)
		Capabilities: capabilities,
	}
	if s.cfg.BaseURL != "" {
		m.OIDC = &core.OIDCRequest{RedirectURIs: []string{s.cfg.BaseURL + "/api/v1/auth/oidc/callback"}}
	}
	return m
}

func (s *Server) registerWithCore(ctx context.Context) error {
	reg, err := s.core.Register(ctx, s.cfg.CoreRegistrationKey, s.manifest())
	if err != nil {
		return err
	}
	if reg.Token != "" {
		s.log.Info("pocket core: registered, app token stored", "core", s.cfg.CoreURL)
	} else {
		s.log.Debug("pocket core: re-registered", "core", s.cfg.CoreURL)
	}
	return nil
}

// publish persists an event locally; the SDK retries network delivery.

// coreStatus summarises the Pocket Core link for the About page.
func (s *Server) coreStatus() map[string]any {
	s.coreMu.Lock()
	defer s.coreMu.Unlock()
	return map[string]any{"configured": s.core.Configured(), "url": s.cfg.CoreURL, "registered": s.coreOK, "error": s.coreErr}
}

// handleClientError writes a crash of the web app into the server's log.
func (s *Server) handleClientError(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Message, Stack, Component, URL, Where, Agent string
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	who := ""
	if u, err := s.resolveUser(r); err == nil && u != nil {
		who = u.Email
	}
	s.log.Warn("web app crashed", "user", who, "where", in.Where, "url", in.URL, "message", in.Message, "stack", in.Stack, "component", in.Component, "agent", in.Agent)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"stamp": s.changed.Load()})
}

// ---------- health / metrics ----------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	pending, retrying := s.imipActionHealth(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"core_outbox": s.coreOutboxHealth(r.Context()), "actions_pending": pending, "actions_retrying": retrying,
		"status": "ok", "version": Version, "uptime": time.Since(s.started).Round(time.Second).String(),
	})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DB.PingContext(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	counts := s.store.Counts(ctx)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# HELP pocket_calendar_info Build info.\n# TYPE pocket_calendar_info gauge\npocket_calendar_info{version=%q} 1\n", Version)
	fmt.Fprintf(w, "# HELP pocket_calendar_uptime_seconds Process uptime.\n# TYPE pocket_calendar_uptime_seconds gauge\npocket_calendar_uptime_seconds %d\n", int(time.Since(s.started).Seconds()))
	fmt.Fprintf(w, "# HELP pocket_calendar_http_requests_total HTTP requests served.\n# TYPE pocket_calendar_http_requests_total counter\npocket_calendar_http_requests_total %d\n", s.requests.Load())
	fmt.Fprintf(w, "# HELP pocket_calendar_http_errors_total HTTP 5xx responses.\n# TYPE pocket_calendar_http_errors_total counter\npocket_calendar_http_errors_total %d\n", s.errors.Load())
	fmt.Fprintf(w, "# HELP pocket_calendar_rows Rows per table.\n# TYPE pocket_calendar_rows gauge\n")
	for k, v := range counts {
		fmt.Fprintf(w, "pocket_calendar_rows{table=%q} %d\n", k, v)
	}
}

// ---------- static / SPA ----------

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/dav") || strings.HasPrefix(r.URL.Path, "/remote.php/") || strings.HasPrefix(r.URL.Path, "/feed/") || strings.HasPrefix(r.URL.Path, "/principals/") {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if s.webFS == nil {
		http.Error(w, "web UI not built (run `make web`)", http.StatusNotFound)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	if f, err := s.webFS.Open(path); err == nil {
		f.Close()
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.FileServerFS(s.webFS).ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	r.URL.Path = "/"
	http.FileServerFS(s.webFS).ServeHTTP(w, r)
}

// loc returns the person's time zone (their choice, else the box's).
func (s *Server) loc(ctx context.Context, uid int64) *time.Location {
	if tz := s.store.UserSetting(ctx, uid, "timezone"); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			return l
		}
	}
	l, err := time.LoadLocation(s.cfg.Timezone)
	if err != nil {
		return time.UTC
	}
	return l
}
