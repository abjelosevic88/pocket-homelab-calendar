package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestMeetingsAndIMIPFlow(t *testing.T) {
	// Mock Pocket Mail server capturing outbound iMIP requests.
	var mu sync.Mutex
	var sent []map[string]any
	var idempKeys []string
	mailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/send" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		sent = append(sent, body)
		idempKeys = append(idempKeys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"draft_id":1,"status":"queued"}`))
	}))
	defer mailSrv.Close()

	s, h := apiServer(t)
	alice := apiPerson(t, s, h, "alice@apolyx.com", "Alice")

	// Configure Direct meetings server and Direct Pocket Mail.
	alice.json("PUT", "/api/v1/integrations/meetings", map[string]any{
		"mode": "direct", "url": "https://meeting.apolyx.com/",
	}, 200, nil)
	alice.json("PUT", "/api/v1/integrations/mail", map[string]any{
		"mode": "direct", "url": mailSrv.URL, "token": "mail-tok",
	}, 200, nil)

	// 1. Settings reports meeting_enabled and /meetings/new produces a hard-to-guess link.
	var sr map[string]any
	alice.json("GET", "/api/v1/settings", nil, 200, &sr)
	if sr["meeting_enabled"] != true || sr["meeting_base_url"] != "https://meeting.apolyx.com" {
		t.Fatalf("unexpected meeting settings: %+v", sr)
	}
	var meetResp struct {
		URL string `json:"url"`
	}
	alice.json("POST", "/api/v1/meetings/new", map[string]any{"title": "Sprint Sync"}, 200, &meetResp)
	if !strings.HasPrefix(meetResp.URL, "https://meeting.apolyx.com/sprint-sync-") || len(meetResp.URL) < 55 {
		t.Fatalf("unexpected meeting url: %q", meetResp.URL)
	}

	// 2. Create an event with create_meeting=true and an external Gmail attendee.
	var created map[string]any
	alice.json("POST", "/api/v1/events", map[string]any{
		"title":          "Tuesday Demo",
		"start":          "2026-12-01T10:00:00Z",
		"end":            "2026-12-01T11:00:00Z",
		"create_meeting": true,
		"attendees":      []map[string]any{{"email": "bob@gmail.com", "name": "Bob"}},
	}, 201, &created)
	evID := int64(created["event_id"].(float64))
	uid := created["uid"].(string)
	conf := created["conference"].(string)
	if !strings.HasPrefix(conf, "https://meeting.apolyx.com/tuesday-demo-") {
		t.Fatalf("expected auto-created meeting link, got %q", conf)
	}

	// Verify CalDAV-stored ICS has RFC 7986 CONFERENCE, URL and LOCATION.
	row, err := s.store.GetEvent(context.Background(), evID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"CONFERENCE;VALUE=URI;FEATURE=VIDEO;LABEL=Video meeting:" + conf, "URL:" + conf, "LOCATION:" + conf} {
		// ICS lines may fold at 75 octets; unfold before checking.
		unfolded := strings.ReplaceAll(strings.ReplaceAll(row.ICS, "\r\n ", ""), "\r\n\t", "")
		if !strings.Contains(unfolded, want) {
			t.Fatalf("stored ICS missing %q:\n%s", want, unfolded)
		}
	}

	// Drain durable pocket_actions and confirm iMIP REQUEST was sent to Mail.
	s.drainIMIPActions(context.Background())
	mu.Lock()
	if len(sent) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 outbound iMIP email, got %d", len(sent))
	}
	req1 := sent[0]
	key1 := idempKeys[0]
	mu.Unlock()
	if req1["calendar_method"] != "REQUEST" || !strings.Contains(req1["calendar_ics"].(string), "METHOD:REQUEST") || !strings.HasPrefix(key1, "calendar-imip-") {
		t.Fatalf("unexpected iMIP REQUEST payload: %+v key=%q", req1, key1)
	}

	// 3. Inbound METHOD:REPLY from Gmail updates Bob's PARTSTAT to ACCEPTED.
	replyICS := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTART:20261201T100000Z\r\nDTEND:20261201T110000Z\r\nORGANIZER:mailto:alice@apolyx.com\r\nATTENDEE;CN=Bob;PARTSTAT=ACCEPTED:mailto:bob@gmail.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	var replyOut map[string]any
	alice.json("POST", "/api/v1/events/imip", map[string]any{"ics": replyICS, "from": "bob@gmail.com"}, 200, &replyOut)
	if replyOut["matched"] != true || replyOut["status"] != "ACCEPTED" {
		t.Fatalf("unexpected reply result: %+v", replyOut)
	}
	var detail map[string]any
	alice.json("GET", "/api/v1/events/"+created["id"].(string), nil, 200, &detail)
	atts := detail["event"].(map[string]any)["attendees"].([]any)
	if len(atts) != 1 || atts[0].(map[string]any)["status"] != "ACCEPTED" {
		t.Fatalf("expected Bob ACCEPTED in event, got %+v", atts)
	}

	// 4. Deleting the event queues and sends METHOD:CANCEL to Bob.
	alice.json("DELETE", "/api/v1/events/"+created["id"].(string), nil, 200, nil)
	s.drainIMIPActions(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 || sent[1]["calendar_method"] != "CANCEL" || !strings.Contains(sent[1]["calendar_ics"].(string), "STATUS:CANCELLED") {
		t.Fatalf("expected METHOD:CANCEL email, got %+v", sent)
	}
}
