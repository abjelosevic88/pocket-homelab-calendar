package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/abjelosevic88/pocket-homelab-calendar/internal/store"
)

// Microsoft 365 (work or school) and Outlook.com (personal) calendars:
// OAuth 2.0 on the Microsoft identity platform (authorization code, offline
// access) with the box owner's own app registration, and Microsoft Graph for
// the calendars (msgraph.go adapts Graph to the sync engine). This is what
// BusyCal calls "Office 365 / Personal Outlook (Microsoft Graph)"; Exchange
// Web Services is retired and not offered.
//
// The two kinds share one account kind, "microsoft"; Via says which sign-in
// it used: "work" (tenant organizations) or "personal" (tenant consumers).

// msAPI holds Microsoft's endpoints (tests point them at fakes).
var msAPI = struct {
	Login string // https://login.microsoftonline.com — /{tenant}/oauth2/v2.0/{authorize,token} under it
	Graph string // Graph API root including the version
}{
	Login: "https://login.microsoftonline.com",
	Graph: "https://graph.microsoft.com/v1.0",
}

const msScope = "openid email profile offline_access User.Read Calendars.ReadWrite"

const msCookie = "pcal_ms"

var errMSReconnect = errors.New("Microsoft no longer accepts the sign-in of this account — sign in again (Settings → Accounts → ⋯ → Sign in again)")

var msMu sync.Mutex // one token refresh at a time

func (s *Server) msConfigured() bool {
	return s.cfg.MicrosoftClientID != "" && s.cfg.MicrosoftClientSecret != ""
}

// msTenant is the authority segment for an account type.
func msTenant(via string) string {
	if via == "personal" {
		return "consumers"
	}
	return "organizations"
}

func (s *Server) msRedirectURI(r *http.Request) string {
	return s.absURL(r, "/api/v1/accounts/microsoft/callback")
}

func (s *Server) msSetupHelp(r *http.Request) string {
	return "Office 365 and Outlook.com need an app registration of your own. In the Microsoft Entra admin center (entra.microsoft.com → App registrations → New registration; any free Microsoft account works): " +
		"1) supported account types: \"Accounts in any organizational directory and personal Microsoft accounts\"; " +
		"2) redirect URI: platform \"Web\", " + s.msRedirectURI(r) + " ; " +
		"3) Certificates & secrets → New client secret (note when it expires); " +
		"4) API permissions → Microsoft Graph → Delegated: Calendars.ReadWrite, User.Read, offline_access, openid, email, profile; " +
		"5) set MICROSOFT_CLIENT_ID (the Application (client) ID) and MICROSOFT_CLIENT_SECRET (the secret's Value) for Pocket Calendar and restart it. " +
		"A work account whose organisation only lets people approve verified apps needs an admin of that organisation to approve it once."
}

// handleMSStart sends the browser to Microsoft's sign-in.
// ?type=work|personal picks the account type; ?account=<id> signs an
// existing account in again; ?json=1 answers {url} instead of redirecting.
func (s *Server) handleMSStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := userFrom(ctx)
	if !s.msConfigured() {
		writeErr(w, http.StatusBadRequest, s.msSetupHelp(r))
		return
	}
	via := "work"
	if t := strings.ToLower(r.URL.Query().Get("type")); t == "personal" || t == "outlook" || t == "consumers" {
		via = "personal"
	}
	hint := ""
	accID := queryInt64(r, "account")
	if accID > 0 {
		a, err := s.store.GetAccount(ctx, u.ID, accID)
		if err != nil || a.Kind != "microsoft" {
			writeErr(w, http.StatusNotFound, "not found")
			return
		}
		via, hint = a.Via, a.Username
	}
	state := store.RandomToken(16)
	payload := fmt.Sprintf("%s|%d|%d|%d|%s", state, u.ID, accID, time.Now().Unix(), via)
	http.SetCookie(w, &http.Cookie{
		Name: msCookie, Value: base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + s.sign(payload),
		Path: "/api/v1/accounts/microsoft", HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: 900,
	})
	q := url.Values{}
	q.Set("client_id", s.cfg.MicrosoftClientID)
	q.Set("redirect_uri", s.msRedirectURI(r))
	q.Set("response_type", "code")
	q.Set("response_mode", "query")
	q.Set("scope", msScope)
	q.Set("state", state)
	q.Set("prompt", "select_account")
	if strings.Contains(hint, "@") {
		q.Set("login_hint", hint)
	}
	target := msAPI.Login + "/" + msTenant(via) + "/oauth2/v2.0/authorize?" + q.Encode()
	if queryBool(r, "json") {
		writeJSON(w, http.StatusOK, map[string]string{"url": target})
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// readMSState checks the state cookie against the answer from Microsoft.
func (s *Server) readMSState(r *http.Request) (userID, accountID int64, via string, err error) {
	bad := errors.New("the sign-in with Microsoft could not be verified — try again")
	c, err := r.Cookie(msCookie)
	if err != nil {
		return 0, 0, "", errors.New("the sign-in with Microsoft took too long or started in another browser — try again")
	}
	val, sig, ok := strings.Cut(c.Value, ".")
	raw, derr := base64.RawURLEncoding.DecodeString(val)
	if !ok || derr != nil || sig == "" || s.sign(string(raw)) != sig {
		return 0, 0, "", bad
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 5 {
		return 0, 0, "", bad
	}
	at, _ := strconv.ParseInt(parts[3], 10, 64)
	if time.Since(time.Unix(at, 0)) > 15*time.Minute {
		return 0, 0, "", errors.New("the sign-in with Microsoft took too long — try again")
	}
	if parts[0] != r.URL.Query().Get("state") {
		return 0, 0, "", errors.New("the answer from Microsoft does not belong to this sign-in — try again")
	}
	userID, _ = strconv.ParseInt(parts[1], 10, 64)
	accountID, _ = strconv.ParseInt(parts[2], 10, 64)
	return userID, accountID, parts[4], nil
}

// msAuthError turns an error Microsoft sent back into something a person can act on.
func msAuthError(code, desc string) string {
	d := desc
	if i := strings.IndexAny(d, "\r\n"); i > 0 {
		d = d[:i]
	}
	switch {
	case strings.Contains(desc, "AADSTS90094"), strings.Contains(desc, "AADSTS90095"), strings.Contains(desc, "AADSTS65001"),
		strings.Contains(desc, "AADSTS900941"), strings.Contains(strings.ToLower(desc), "admin approval"), strings.Contains(strings.ToLower(desc), "needs permission"):
		return "Microsoft: your organisation needs an admin to approve Pocket Calendar before you can sign in with this work account. Ask your IT admin to grant consent (they see the request in Entra → Enterprise applications → Admin consent requests), or use “Subscribe to a URL” with a calendar published from Outlook for a read-only copy."
	case strings.Contains(desc, "AADSTS50020"), strings.Contains(desc, "AADSTS50194"), strings.Contains(desc, "AADSTS700016"):
		return "Microsoft: this app registration does not accept this kind of account — set its supported account types to “Accounts in any organizational directory and personal Microsoft accounts”. (" + d + ")"
	case strings.Contains(desc, "AADSTS50011"):
		return "Microsoft: the redirect URI of the app registration does not match this box — add it under Authentication (Web). (" + d + ")"
	case strings.Contains(desc, "AADSTS7000215"), strings.Contains(desc, "AADSTS7000222"):
		return "Microsoft: the client secret is wrong or has expired — make a new one and update MICROSOFT_CLIENT_SECRET. (" + d + ")"
	case code == "access_denied":
		return "Microsoft: access was not granted"
	}
	return "Microsoft: " + firstNonEmpty(d, code)
}

// handleMSCallback finishes the sign-in and stores the account.
func (s *Server) handleMSCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	back := func(msg string) { http.Redirect(w, r, s.settingsURL(msg), http.StatusFound) }
	uid, accID, via, err := s.readMSState(r)
	http.SetCookie(w, &http.Cookie{Name: msCookie, Value: "", Path: "/api/v1/accounts/microsoft", MaxAge: -1, HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode})
	if e := r.URL.Query().Get("error"); e != "" {
		back(msAuthError(e, r.URL.Query().Get("error_description")))
		return
	}
	if err != nil {
		back(err.Error())
		return
	}
	u, err := s.resolveUser(r)
	if err != nil || u == nil || u.ID != uid {
		back("sign in to Pocket Calendar first, then connect Microsoft again")
		return
	}
	if !s.msConfigured() {
		back("Microsoft is not set up on this box (MICROSOFT_CLIENT_ID / MICROSOFT_CLIENT_SECRET)")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		back("Microsoft did not send an authorization code")
		return
	}
	tok, idToken, err := s.msTokenRequest(ctx, via, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {s.msRedirectURI(r)}, "scope": {msScope},
		"client_id": {s.cfg.MicrosoftClientID}, "client_secret": {s.cfg.MicrosoftClientSecret},
	})
	if err != nil {
		back(err.Error())
		return
	}
	email := msEmailFromIDToken(idToken)
	if email == "" {
		email, _ = s.msUserEmail(ctx, tok.AccessToken)
	}
	if email == "" {
		back("Microsoft did not say which account this is")
		return
	}
	email = strings.ToLower(email)

	var a *store.Account
	if accID > 0 {
		if acc, err := s.store.GetAccount(ctx, u.ID, accID); err == nil && acc.Kind == "microsoft" {
			a = acc
		}
	}
	if a == nil {
		if accs, err := s.store.ListAccounts(ctx, u.ID); err == nil {
			for _, acc := range accs {
				if acc.Kind == "microsoft" && strings.EqualFold(acc.Username, email) {
					a = acc
				}
			}
		}
	}
	if tok.RefreshToken == "" {
		back("Microsoft did not hand out offline access (the offline_access permission is needed) — connect again")
		return
	}
	b, _ := json.Marshal(tok)
	sealed, err := s.seal(string(b))
	if err != nil {
		back(err.Error())
		return
	}
	created := a == nil
	if created {
		a = &store.Account{UserID: u.ID, Kind: "microsoft", Name: email, SyncMinutes: 15, Enabled: true}
	}
	a.URL, a.Username, a.OAuth, a.Via, a.Secret = msAPI.Graph, email, sealed, via, ""
	if err := s.store.SaveAccount(ctx, a); err != nil {
		back("saving the account: " + err.Error())
		return
	}
	if created {
		s.store.AddActivity(ctx, u.ID, nil, nil, "account_added", a.Name, "microsoft")
	}
	s.touch()
	s.kickSync(a.ID)
	http.Redirect(w, r, s.settingsURL("")+"&connected="+strconv.FormatInt(a.ID, 10), http.StatusFound)
}

// msTokenRequest posts to the token endpoint of the account type's tenant.
func (s *Server) msTokenRequest(ctx context.Context, via string, form url.Values) (*googleToken, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, msAPI.Login+"/"+msTenant(via)+"/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", s.userAgent())
	res, err := s.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var out struct {
		AccessToken  string `json:"access_token"`
		ExpiresIn    int64  `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	_ = json.Unmarshal(raw, &out)
	if res.StatusCode != http.StatusOK || out.AccessToken == "" {
		if form.Get("grant_type") == "refresh_token" && (out.Error == "invalid_grant" || out.Error == "interaction_required") {
			if strings.Contains(out.Description, "AADSTS7000215") || strings.Contains(out.Description, "AADSTS7000222") {
				return nil, "", errors.New(msAuthError(out.Error, out.Description))
			}
			return nil, "", errMSReconnect
		}
		if out.Error == "" && out.Description == "" {
			return nil, "", fmt.Errorf("Microsoft: token request refused: HTTP %d", res.StatusCode)
		}
		return nil, "", errors.New(msAuthError(out.Error, out.Description))
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 3600
	}
	return &googleToken{AccessToken: out.AccessToken, RefreshToken: out.RefreshToken,
		Expiry: time.Now().Add(time.Duration(out.ExpiresIn) * time.Second).UTC()}, out.IDToken, nil
}

// msEmailFromIDToken reads who signed in from the ID token Microsoft just
// handed over directly (TLS, so it needs no signature check here).
func msEmailFromIDToken(tok string) string {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return ""
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
	}
	if json.Unmarshal(b, &claims) != nil {
		return ""
	}
	if strings.Contains(claims.Email, "@") {
		return claims.Email
	}
	if strings.Contains(claims.PreferredUsername, "@") {
		return claims.PreferredUsername
	}
	return ""
}

func (s *Server) msUserEmail(ctx context.Context, access string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, msAPI.Graph+"/me?$select=mail,userPrincipalName", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Accept", "application/json")
	res, err := s.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out struct {
		Mail string `json:"mail"`
		UPN  string `json:"userPrincipalName"`
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Microsoft: HTTP %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return "", err
	}
	return firstNonEmpty(out.Mail, out.UPN), nil
}

// msAccessToken returns a valid access token for an account, refreshing (and
// storing the new refresh token, which Microsoft rotates) when it is about
// to expire or when force is set (a 401 from Graph).
func (s *Server) msAccessToken(ctx context.Context, accountID int64, force bool) (string, error) {
	msMu.Lock()
	defer msMu.Unlock()
	a, err := s.store.GetAccount(ctx, 0, accountID)
	if err != nil {
		return "", err
	}
	raw, err := s.open(a.OAuth)
	if err != nil {
		return "", err
	}
	var t googleToken
	if raw == "" || json.Unmarshal([]byte(raw), &t) != nil {
		return "", errMSReconnect
	}
	if !force && t.AccessToken != "" && time.Until(t.Expiry) > 2*time.Minute {
		return t.AccessToken, nil
	}
	if t.RefreshToken == "" {
		return "", errMSReconnect
	}
	if !s.msConfigured() {
		return "", errors.New("Microsoft is not set up on this box any more (MICROSOFT_CLIENT_ID / MICROSOFT_CLIENT_SECRET)")
	}
	nt, _, err := s.msTokenRequest(ctx, a.Via, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {t.RefreshToken}, "scope": {msScope},
		"client_id": {s.cfg.MicrosoftClientID}, "client_secret": {s.cfg.MicrosoftClientSecret},
	})
	if err != nil {
		return "", err
	}
	t.AccessToken, t.Expiry = nt.AccessToken, nt.Expiry
	if nt.RefreshToken != "" {
		t.RefreshToken = nt.RefreshToken
	}
	b, _ := json.Marshal(t)
	sealed, err := s.seal(string(b))
	if err != nil {
		return "", err
	}
	if _, err := s.store.DB.ExecContext(ctx, `UPDATE accounts SET oauth = ? WHERE id = ?`, sealed, accountID); err != nil {
		return "", err
	}
	return t.AccessToken, nil
}
