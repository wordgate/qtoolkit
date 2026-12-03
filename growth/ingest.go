package growth

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	maxBody         = 64 << 10
	maxPerRequest   = 50
	perIPPerMinute  = 120
	globalPerMinute = 6000
	maxClientSkew   = 7 * 24 * time.Hour
)

// wireEvent is one item of POST /t. User and scope never come from the body.
type wireEvent struct {
	EID    string `json:"eid"`
	Name   string `json:"name"`
	Anon   string `json:"anon"`
	At     int64  `json:"at"` // unix milliseconds; 0 = now
	Client string `json:"client"`
	Path   string `json:"path"` // page path with query; utm_* are read from it
	Ref    string `json:"ref"`  // referrer URL; only its host is kept
	Props  Props  `json:"props"`
}

var (
	botUA  = regexp.MustCompile(`(?i)bot|crawler|spider|headless|preview|monitor`)
	uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func ingest(h Hooks) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer c.Status(http.StatusNoContent)
		ua := c.GetHeader("User-Agent")
		if ua == "" || botUA.MatchString(ua) {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBody))
		if err != nil {
			return
		}
		var req struct {
			Events []wireEvent `json:"events"`
		}
		if json.Unmarshal(raw, &req) != nil {
			return
		}
		items := req.Events[:min(len(req.Events), maxPerRequest)]
		var valid []wireEvent
		for _, w := range items {
			if uuidRE.MatchString(w.EID) && eventAllowedFromClient(w.Name) {
				valid = append(valid, w)
			}
		}
		if len(valid) == 0 {
			return
		}
		valid = valid[:limiter.take(c.ClientIP(), len(valid), time.Now())]
		if len(valid) == 0 {
			return
		}

		gpc := c.GetHeader("Sec-GPC") == "1"
		var scope, user string
		if h.Scope != nil {
			scope = h.Scope(c)
		}
		if h.UserID != nil && !gpc {
			user = h.UserID(c)
		}
		device, os := parseUA(ua)
		now := time.Now()
		for _, w := range valid {
			e := Event{
				EID: w.EID, Name: w.Name, Scope: scope, Client: w.Client, AnonID: w.Anon, UserID: user,
				At: clampAt(w.At, now), Device: device, OS: os, Props: w.Props,
			}
			if gpc {
				e.AnonID = ""
			}
			if u, err := url.Parse(w.Path); err == nil {
				e.Path = u.Path
				qs := u.Query()
				e.UtmSource, e.UtmMedium, e.UtmCampaign = qs.Get("utm_source"), qs.Get("utm_medium"), qs.Get("utm_campaign")
			}
			if u, err := url.Parse(w.Ref); err == nil {
				e.RefHost = strings.ToLower(u.Hostname())
			}
			if h.Enrich != nil {
				h.Enrich(c, &e)
			}
			enqueue(toRow(&e, now))
		}
	}
}

func clampAt(ms int64, now time.Time) time.Time {
	if ms == 0 {
		return now
	}
	at := time.UnixMilli(ms)
	if at.After(now) {
		return now
	}
	if lo := now.Add(-maxClientSkew); at.Before(lo) {
		return lo
	}
	return at
}

func parseUA(ua string) (device, os string) {
	switch {
	case strings.Contains(ua, "iPad"):
		return "tablet", "ios"
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPod"):
		return "mobile", "ios"
	case strings.Contains(ua, "Android"):
		if strings.Contains(ua, "Mobile") {
			return "mobile", "android"
		}
		return "tablet", "android"
	case strings.Contains(ua, "Windows"):
		return "desktop", "windows"
	case strings.Contains(ua, "Mac OS X"), strings.Contains(ua, "Macintosh"):
		return "desktop", "macos"
	case strings.Contains(ua, "CrOS"):
		return "desktop", "chromeos"
	case strings.Contains(ua, "Linux"):
		return "desktop", "linux"
	}
	return "", ""
}

// rateLimiter counts accepted events per IP and in total, in fixed one-minute windows.
type rateLimiter struct {
	mu     sync.Mutex
	window time.Time
	total  int
	perIP  map[string]int
}

var limiter = &rateLimiter{perIP: map[string]int{}}

// take returns how many of n events from ip may be accepted now.
func (l *rateLimiter) take(ip string, n int, now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w := now.Truncate(time.Minute); !w.Equal(l.window) {
		l.window, l.total, l.perIP = w, 0, map[string]int{}
	}
	n = min(n, perIPPerMinute-l.perIP[ip], globalPerMinute-l.total)
	if n <= 0 {
		return 0
	}
	l.perIP[ip] += n
	l.total += n
	return n
}

func resetLimiter() {
	limiter.mu.Lock()
	limiter.window, limiter.total, limiter.perIP = time.Time{}, 0, map[string]int{}
	limiter.mu.Unlock()
}
