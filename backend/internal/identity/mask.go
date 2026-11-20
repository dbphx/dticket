package identity

import (
	"errors"
	"github.com/dticket/backend/internal/platform"
	"regexp"
	"strings"
)

// Channels and purposes accepted by POST /v1/auth/otp/request (only login for now).
const (
	ChannelEmail = "email"
	ChannelSMS   = "sms"
	PurposeLogin = "login"
)

var (
	emailRe = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
	// VN numbers in E.164: +84 then 9 digits (SMS is only sent to +84, spec 04 §4.3).
	vnPhoneRe = regexp.MustCompile(`^\+84[1-9][0-9]{8}$`)
)

// NormalizeDestination returns the canonical destination for a channel: a lower-cased email, or a +84
// E.164 phone (national 0xxxxxxxxx and 84xxxxxxxxx forms are accepted; anything outside +84 is refused).
func NormalizeDestination(channel, raw string) (string, error) {
	// SEC-B1: a NUL (or any control character / invalid UTF-8) failed the PG insert with 22021 → 500, after
	// the rate limit had already counted the request. Refused here, before any limit or write.
	if !platform.PlainText(strings.TrimSpace(raw)) {
		return "", errors.New("destination contains invalid characters")
	}
	switch channel {
	case ChannelEmail:
		e := strings.ToLower(strings.TrimSpace(raw))
		if len(e) > 254 || !emailRe.MatchString(e) {
			return "", errors.New("invalid email address")
		}
		return e, nil
	case ChannelSMS:
		p := strings.Map(func(r rune) rune {
			switch r {
			case ' ', '-', '.', '(', ')':
				return -1
			}
			return r
		}, strings.TrimSpace(raw))
		switch {
		case strings.HasPrefix(p, "0") && len(p) == 10:
			p = "+84" + p[1:]
		case strings.HasPrefix(p, "84") && len(p) == 11:
			p = "+" + p
		}
		if !vnPhoneRe.MatchString(p) {
			return "", errors.New("sms is only sent to Vietnamese (+84) mobile numbers")
		}
		return p, nil
	}
	return "", errors.New("channel must be email or sms")
}

// MaskDestination: "a***@gmail.com", "+84 91*** **78" (spec 04 §4.6 destination_masked).
func MaskDestination(channel, dest string) string {
	if channel == ChannelEmail {
		local, domain, _ := strings.Cut(dest, "@")
		first := ""
		for _, r := range local { // first rune, not first byte (a cut multi-byte char is invalid UTF-8)
			first = string(r)
			break
		}
		return first + "***@" + domain
	}
	// +84 then 9 digits
	if len(dest) == 12 {
		return dest[:3] + " " + dest[3:5] + "*** **" + dest[10:]
	}
	return "***"
}
