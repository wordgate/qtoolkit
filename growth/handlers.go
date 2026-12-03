package growth

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type funnelJSON struct {
	Key         string     `json:"key"`
	Title       string     `json:"title"`
	Question    string     `json:"question"`
	WindowHours float64    `json:"windowHours"`
	Steps       []stepJSON `json:"steps"`
}

type stepJSON struct {
	Label  string       `json:"label"`
	Events []string     `json:"events"`
	Where  []filterJSON `json:"where"`
}

type filterJSON struct {
	Dim   string `json:"dim"`
	Value string `json:"value"`
}

// admin runs the Admin hook; without a hook every report request is forbidden.
// It returns the scopes the request may read (empty = every scope).
func admin(c *gin.Context, h Hooks) ([]string, bool) {
	if h.Admin == nil {
		return nil, false
	}
	return h.Admin(c)
}

func forbidden(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
}

func badRequest(c *gin.Context, msg string) {
	c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": msg})
}

func listFunnels(h Hooks) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := admin(c, h); !ok {
			forbidden(c)
			return
		}
		out := []funnelJSON{}
		for _, f := range funnels() {
			fj := funnelJSON{Key: f.Key, Title: f.Title, Question: f.Question, WindowHours: f.Window.Hours(), Steps: []stepJSON{}}
			for _, s := range f.Steps {
				sj := stepJSON{Label: s.Label, Events: s.Events, Where: []filterJSON{}}
				for _, w := range s.Filters {
					sj.Where = append(sj.Where, filterJSON{Dim: w.Dim, Value: w.Value})
				}
				fj.Steps = append(fj.Steps, sj)
			}
			out = append(out, fj)
		}
		c.JSON(http.StatusOK, gin.H{"funnels": out, "dims": append(slices.Clone(dims), "source"), "dropped": droppedCounts()})
	}
}

// getReport serves GET /funnels/:key?from=&to=&scope=&filter=dim:v,dim:v&group=
func getReport(h Hooks) gin.HandlerFunc {
	return func(c *gin.Context) {
		allowed, ok := admin(c, h)
		if !ok {
			forbidden(c)
			return
		}
		q := Query{Scopes: allowed, Group: c.Query("group")}
		if s := c.Query("scope"); s != "" {
			if len(allowed) > 0 && !slices.Contains(allowed, s) {
				forbidden(c)
				return
			}
			q.Scopes = []string{s}
		}
		var err error
		if q.From, q.To, err = parseRange(c.Query("from"), c.Query("to"), time.Now()); err != nil {
			badRequest(c, err.Error())
			return
		}
		if q.Group != "" && !validDim(q.Group) {
			badRequest(c, "unknown group dimension: "+q.Group)
			return
		}
		if raw := c.Query("filter"); raw != "" {
			q.Filter = map[string]string{}
			for _, part := range strings.Split(raw, ",") {
				dim, v, ok := strings.Cut(part, ":")
				if !ok || !validDim(dim) {
					badRequest(c, "filter must be dim:value[,dim:value] with a known dimension")
					return
				}
				q.Filter[dim] = v
			}
		}
		res, err := Report(c.Request.Context(), c.Param("key"), q)
		switch {
		case errors.Is(err, ErrNotFound):
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": err.Error()})
		case errors.Is(err, ErrBadRange), errors.Is(err, ErrRangeTooLarge), errors.Is(err, ErrNoUsers):
			badRequest(c, err.Error())
		case err != nil:
			_ = c.Error(err)
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "report failed"})
		default:
			c.JSON(http.StatusOK, res)
		}
	}
}
