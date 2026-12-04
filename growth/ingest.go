package growth

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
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
	Path   string `json:"path"` // page path; utm_* are read from its query, the rest is dropped
	Ref    string `json:"ref"`  // referrer URL; only its host is kept

	UtmSource   string `json:"utm_source"`
	UtmMedium   string `json:"utm_medium"`
	UtmCampaign string `json:"utm_campaign"`
	Props       Props  `json:"props"`
}

// ingestBody is the POST /t body. Sent is the client clock (unix ms) at send time.
type ingestBody struct {
	Sent   int64       `json:"sent"`
	GT     string      `json:"gt"`
	Events []wireEvent `json:"events"`
}

var (
	botUA   = regexp.MustCompile(`(?i)bot|crawler|spider|headless|preview|monitor`)
	eidV4RE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)
	uuidRE  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func ingest(h Hooks) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer c.Status(http.StatusNoContent)
		// Any page can POST here, and the browser attaches the visitor's ambient credentials
		// (cookies, cached Basic auth). A cross-site request gets a user only when it carries a
		// bearer token, which no other site can attach for the visitor (app webviews:
		// capacitor://localhost, Tauri); its cookies are removed so neither the UserID hook nor
		// growth (anon, touch) reads them. Session middleware that already ran is the app's
		// concern: the hook must authenticate the bearer token itself (see Hooks.UserID).
		crossSite := c.GetHeader("Sec-Fetch-Site") == "cross-site"
		if crossSite {
			c.Request.Header.Del("Cookie")
		}
		bearer := len(c.GetHeader("Authorization")) > 7 && strings.EqualFold(c.GetHeader("Authorization")[:7], "Bearer ")
		ua := c.GetHeader("User-Agent")
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBody))
		if err != nil {
			return
		}
		var req ingestBody
		if json.Unmarshal(raw, &req) != nil {
			dropInvalid.Add(1)
			return
		}
		if ua == "" || botUA.MatchString(ua) {
			dropBot.Add(int64(len(req.Events)))
			return
		}
		items := req.Events[:min(len(req.Events), maxPerRequest)]
		dropInvalid.Add(int64(len(req.Events) - len(items)))
		var valid []wireEvent
		for _, w := range items {
			if eidV4RE.MatchString(w.EID) && eventAllowedFromClient(w.Name) {
				valid = append(valid, w)
			} else {
				dropInvalid.Add(1)
			}
		}
		if len(valid) == 0 {
			return
		}
		accepted := limiter.take(c.ClientIP(), len(valid), time.Now())
		dropRateLimited.Add(int64(len(valid) - accepted))
		valid = valid[:accepted]
		if len(valid) == 0 {
			return
		}

		gpc := c.GetHeader("Sec-GPC") == "1"
		// Nor may a cross-site page plant an anon id or a campaign touch.
		writeCookies := !gpc && !crossSite
		var scope, user string
		if h.Scope != nil {
			scope = h.Scope(c)
		}
		if h.UserID != nil && !gpc && (!crossSite || bearer) {
			user = h.UserID(c)
		}
		device, os := parseUA(ua)
		now := time.Now()
		// A token joins exactly one browser: a batch carrying several anon ids is not trusted with it.
		if secret := []byte(viper.GetString("growth.secret")); !gpc && user == "" && req.GT != "" && len(secret) >= minSecret && oneAnon(valid) {
			if uid, ok := verifyToken(req.GT, now, secret); ok {
				user = uid
			}
		}
		shift := time.Duration(0)
		if req.Sent > 0 {
			shift = now.Sub(time.UnixMilli(req.Sent))
		}
		if first := valid[0].Anon; writeCookies && uuidRE.MatchString(first) && AnonID(c) == "" { // never overwrite an existing id
			setCookie(c, anonCookie, first, 400*24*3600)
		}
		domain := strings.ToLower(strings.TrimPrefix(viper.GetString("growth.cookie_domain"), "."))
		reqHost := strings.ToLower(c.Request.Host)
		if h, _, err := net.SplitHostPort(reqHost); err == nil {
			reqHost = h
		}
		var cur touch
		var have, started bool
		var reqTouch string
		if !gpc {
			cur, have = readTouch(c)
			if have {
				reqTouch = cur.encode()
			}
		}
		for _, w := range valid {
			e := Event{
				EID: w.EID, Name: w.Name, Scope: scope, Client: w.Client, AnonID: w.Anon, UserID: user,
				At: clampAt(time.UnixMilli(w.At).Add(shift).UnixMilli(), now), Device: device, OS: os, Props: w.Props,
			}
			if w.At == 0 {
				e.At = now
			}
			if gpc {
				e.AnonID = ""
			}
			e.UtmSource, e.UtmMedium, e.UtmCampaign = w.UtmSource, w.UtmMedium, w.UtmCampaign
			if u, err := url.Parse(w.Path); err == nil {
				e.Path = u.Path
				qs := u.Query()
				if e.UtmSource == "" {
					e.UtmSource = qs.Get("utm_source")
				}
				if e.UtmMedium == "" {
					e.UtmMedium = qs.Get("utm_medium")
				}
				if e.UtmCampaign == "" {
					e.UtmCampaign = qs.Get("utm_campaign")
				}
			}
			if u, err := url.Parse(w.Ref); err == nil {
				if rh := strings.ToLower(u.Hostname()); !internalHost(rh, reqHost, domain) {
					e.RefHost = rh
				}
			}
			if !gpc {
				if e.UtmSource != "" || e.UtmMedium != "" || e.UtmCampaign != "" || e.RefHost != "" {
					cur = touch{e.UtmSource, e.UtmMedium, e.UtmCampaign, e.RefHost}
					have, started = true, true
				} else if have {
					e.UtmSource, e.UtmMedium, e.UtmCampaign, e.RefHost = cur.Source, cur.Medium, cur.Campaign, cur.RefHost
				}
			}
			if h.Enrich != nil {
				h.Enrich(c, &e)
			}
			enqueue(toRow(&e, now))
		}
		if writeCookies && started && cur.encode() != reqTouch {
			setCookie(c, touchCookie, cur.encode(), 30*24*3600)
		}
	}
}

// internalHost reports whether a referrer host is this site: the request host or inside the cookie domain.
func internalHost(refHost, reqHost, domain string) bool {
	if refHost == "" {
		return false
	}
	if refHost == reqHost {
		return true
	}
	return domain != "" && (refHost == domain || strings.HasSuffix(refHost, "."+domain))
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

// oneAnon reports whether every item carries the same non-empty anon id.
func oneAnon(items []wireEvent) bool {
	for _, w := range items {
		if w.Anon == "" || w.Anon != items[0].Anon {
			return false
		}
	}
	return len(items) > 0
}
