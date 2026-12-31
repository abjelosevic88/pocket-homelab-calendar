package sdk

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"net/url"
	"strings"
)

// MeetingServiceType is the catalog type of the box's video meetings server
// (Jitsi Meet, BigBlueButton, or any URL-based room server).
const MeetingServiceType = "meetings"

// MeetingServiceUse declares that an app reads the box's video meetings address
// from Core (Services → Video meetings).
func MeetingServiceUse(reason string) ServiceUse {
	if strings.TrimSpace(reason) == "" {
		reason = "Create video meeting links on your meeting server"
	}
	return ServiceUse{Type: MeetingServiceType, Reason: reason}
}

// MeetingURLFor returns the public base URL of the video meetings service for
// email (or "" / *LinkError when not configured or switched off).
func (c *Client) MeetingURLFor(ctx context.Context, email string) (string, error) {
	cred, err := c.ServiceFor(ctx, email, MeetingServiceType)
	if err != nil {
		return "", err
	}
	u := strings.TrimRight(strings.TrimSpace(cred.PublicURL), "/")
	if u == "" {
		u = strings.TrimRight(strings.TrimSpace(cred.URL), "/")
	}
	return u, nil
}

// NormalizeMeetingBase validates a meeting server base URL (http or https with
// a host) and returns it without a trailing slash, or "" when invalid.
func NormalizeMeetingBase(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	return strings.TrimRight(u.String(), "/")
}

var roomEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewMeetingURL builds a fresh, hard-to-guess room link (128 bits of random
// entropy from crypto/rand) under baseURL. Returns "" if baseURL is invalid.
func NewMeetingURL(baseURL, prefix string) string {
	base := NormalizeMeetingBase(baseURL)
	if base == "" {
		return ""
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	room := strings.ToLower(roomEncoding.EncodeToString(b[:]))
	if p := cleanMeetingPrefix(prefix); p != "" {
		room = p + "-" + room
	}
	return base + "/" + room
}

func cleanMeetingPrefix(s string) string {
	var out strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			out.WriteRune(r)
			dash = false
		} else if !dash && out.Len() > 0 {
			out.WriteByte('-')
			dash = true
		}
		if out.Len() >= 18 {
			break
		}
	}
	return strings.Trim(out.String(), "-")
}
