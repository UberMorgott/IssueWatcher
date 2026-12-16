// Package modkit holds what the mod-platform providers share (Nexus Mods,
// CurseForge, Factorio): titles, times, page-1 fingerprints for the change
// check, safe page URLs and the read-back of a write whose answer was lost.
package modkit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/UberMorgott/issuewatcher/internal/provider"
)

// ErrUnknownOutcome: a write may or may not have landed and a read-back did
// not find it (never re-sent).
var ErrUnknownOutcome = errors.New("исход неизвестен — проверьте страницу")

// Title is the first non-empty line of body, at most 80 characters.
func Title(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > 80 {
			r := []rune(line)
			return strings.TrimSpace(string(r[:79])) + "…"
		}
		return line
	}
	return "(empty)"
}

// Time parses an ISO-8601 timestamp; nil or bad → zero.
func Time(s *string) time.Time {
	if s == nil || *s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// Number is a numeric id as an int (0 when not numeric).
func Number(id string) int {
	n, err := strconv.Atoi(id)
	if err != nil {
		return 0
	}
	return n
}

// Latest returns the latest of ts.
func Latest(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// Signature hashes parts (a page-1 fingerprint for the change check).
func Signature(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:12])
}

// PageChanged requests a full read for missing or changed fingerprints
// and periodically for older pages. A scheduled reconcile records only
// its time. The next check may already include newer replies.
func PageChanged(st *provider.PollState, key, sig string, now time.Time, every time.Duration) bool {
	if st.ETags == nil {
		st.ETags = map[string]string{}
	}
	// Older builds could save a new fingerprint without storing its replies.
	_, unverified := st.ETags[key+"@at"]
	delete(st.ETags, key+"@at")
	delete(st.ETags, key+"@full")
	due := every > 0 && now.Sub(st.FullAt) >= every
	if !unverified && !due && st.ETags[key] == sig {
		return false
	}
	st.ETags[key] = sig
	st.FullAt = now
	return true
}

// HTTPS returns u when it is an absolute https URL, else fallback: a page URL
// from a third party (CFWidget, a server) ends up in the dashboard's href, where
// a javascript: URL would run.
func HTTPS(u, fallback string) string {
	p, err := url.Parse(strings.TrimSpace(u))
	if err != nil || !strings.EqualFold(p.Scheme, "https") || p.Host == "" {
		return fallback
	}
	return p.String()
}

// SameText compares two bodies ignoring whitespace differences (read-back).
func SameText(a, b string) bool {
	return strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
}

// bbTagRe matches one BBCode tag: [b], [/b], [url=...], [*], [color=#fff].
var bbTagRe = regexp.MustCompile(`\[/?[A-Za-z*][A-Za-z0-9*]*(?:=[^\]\n]*)?\]`)

// PlainBBCode drops the BBCode tags of s and keeps their text, as a site
// renders it ([url=https://x]GitHub Issues[/url] → "GitHub Issues").
func PlainBBCode(s string) string {
	return bbTagRe.ReplaceAllString(s, "")
}

// SameRendered compares a body read back from a site that renders BBCode
// (got: the shown text) with the BBCode that was sent.
func SameRendered(got, sent string) bool {
	return SameText(got, sent) || SameText(got, PlainBBCode(sent))
}

// ReadBackSkew is how much older than the send time a found reply may look
// (clock differences) and still count as the one just posted.
const ReadBackSkew = 5 * time.Minute

// Match is the read-back filter of a write: the account's reply with the same
// text that was not there before the post and (when the site gives a time) is
// not older than the send.
type Match struct {
	Account, Body string
	Before        map[string]bool
	Sent          time.Time
	// Same compares a found body with the sent one (default SameText).
	Same func(got, sent string) bool
}

// OK reports whether a found reply is the one just posted.
func (m Match) OK(id, author, body string, created time.Time) bool {
	same := m.Same
	if same == nil {
		same = SameText
	}
	return !m.Before[id] && author == m.Account && same(body, m.Body) &&
		(created.IsZero() || !created.Before(m.Sent.Add(-ReadBackSkew)))
}

// Newest returns the highest numeric id ("" = none).
func Newest(ids []string) string {
	best, bestN := "", -1
	for _, id := range ids {
		if n := Number(id); n > bestN {
			best, bestN = id, n
		}
	}
	return best
}

// Sleep waits d unless ctx ends first.
func Sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
