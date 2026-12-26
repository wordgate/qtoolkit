package growth

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wordgate/qtoolkit/db"
)

// eventRow is a growth_events row.
type eventRow struct {
	ID          uint64    `gorm:"primaryKey"`
	At          time.Time `gorm:"type:datetime(3);not null;index:idx_growth_name_at,priority:2"`
	ReceivedAt  time.Time `gorm:"type:datetime(3);not null;index:idx_growth_received_at"`
	EID         *string   `gorm:"column:eid;type:varchar(36);uniqueIndex:uniq_growth_eid"`
	Scope       string    `gorm:"type:varchar(32);not null;default:''"`
	Name        string    `gorm:"type:varchar(48);not null;index:idx_growth_name_at,priority:1"`
	Client      string    `gorm:"type:varchar(16);not null;default:''"`
	AnonID      string    `gorm:"type:varchar(64);not null;default:'';index:idx_growth_anon_id"`
	UserID      string    `gorm:"type:varchar(64);not null;default:'';index:idx_growth_user_id"`
	Value       int64     `gorm:"not null;default:0"`
	Path        string    `gorm:"type:varchar(255);not null;default:''"`
	RefHost     string    `gorm:"type:varchar(128);not null;default:''"`
	UtmSource   string    `gorm:"type:varchar(64);not null;default:''"`
	UtmMedium   string    `gorm:"type:varchar(64);not null;default:''"`
	UtmCampaign string    `gorm:"type:varchar(64);not null;default:''"`
	Country     string    `gorm:"type:varchar(2);not null;default:''"`
	Device      string    `gorm:"type:varchar(16);not null;default:''"`
	OS          string    `gorm:"column:os;type:varchar(16);not null;default:''"`
	AppVersion  string    `gorm:"type:varchar(32);not null;default:''"`
	Props       *string   `gorm:"type:json"`
}

func (eventRow) TableName() string { return "growth_events" }

// linkRow is a growth_links row: an anonymous id seen together with a user.
type linkRow struct {
	ID        uint64    `gorm:"primaryKey"`
	AnonID    string    `gorm:"type:varchar(64);not null;uniqueIndex:uniq_growth_link,priority:1"`
	UserID    string    `gorm:"type:varchar(64);not null;uniqueIndex:uniq_growth_link,priority:2;index:idx_growth_link_user_id"`
	Scope     string    `gorm:"type:varchar(32);not null;default:''"`
	CreatedAt time.Time `gorm:"type:datetime(3);not null"`
}

func (linkRow) TableName() string { return "growth_links" }

// forgottenRow is a growth_forgotten row, written by Forget and applied by every writer to
// its batch: the user (AnonID empty), or a browser that was the user's alone.
type forgottenRow struct {
	UserID string    `gorm:"type:varchar(64);primaryKey"`
	AnonID string    `gorm:"type:varchar(64);primaryKey;index:idx_growth_forgotten_anon_id"`
	At     time.Time `gorm:"type:datetime(3);not null;index:idx_growth_forgotten_at"`
}

func (forgottenRow) TableName() string { return "growth_forgotten" }

// Migrate creates or updates the growth tables. Run it before a new version starts: without
// its tables every write fails.
func Migrate() error {
	return db.Get().AutoMigrate(&eventRow{}, &linkRow{}, &forgottenRow{})
}

const maxPropsBytes = 1024

// cut makes s valid UTF-8 and at most n bytes, cutting at a rune boundary.
func cut(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// toRow sanitizes e into a row that always fits its columns, so one bad
// event can never fail a batch.
func toRow(e *Event, received time.Time) eventRow {
	r := eventRow{
		At:          e.At,
		ReceivedAt:  received,
		Scope:       cut(e.Scope, 32),
		Name:        cut(e.Name, 48),
		Client:      cut(e.Client, 16),
		AnonID:      cut(e.AnonID, 64),
		UserID:      cut(e.UserID, 64),
		Value:       e.Value,
		Path:        cut(e.Path, 255),
		RefHost:     cut(e.RefHost, 128),
		UtmSource:   cut(e.UtmSource, 64),
		UtmMedium:   cut(e.UtmMedium, 64),
		UtmCampaign: cut(e.UtmCampaign, 64),
		Country:     cut(e.Country, 2),
		Device:      cut(e.Device, 16),
		OS:          cut(e.OS, 16),
		AppVersion:  cut(e.AppVersion, 32),
	}
	if e.EID != "" {
		eid := cut(e.EID, 36)
		r.EID = &eid
	}
	if len(e.Props) > 0 {
		if b, err := json.Marshal(e.Props); err == nil && len(b) <= maxPropsBytes && utf8.Valid(b) {
			s := string(b)
			r.Props = &s
		}
	}
	return r
}

// toEvent converts a stored row back into an Event.
func (r *eventRow) toEvent() Event {
	e := Event{
		ID: r.ID, At: r.At, Scope: r.Scope, Name: r.Name, Client: r.Client, AnonID: r.AnonID, UserID: r.UserID,
		Value: r.Value, Path: r.Path, RefHost: r.RefHost, UtmSource: r.UtmSource, UtmMedium: r.UtmMedium,
		UtmCampaign: r.UtmCampaign, Country: r.Country, Device: r.Device, OS: r.OS, AppVersion: r.AppVersion,
	}
	if r.EID != nil {
		e.EID = *r.EID
	}
	if r.Props != nil {
		_ = json.Unmarshal([]byte(*r.Props), &e.Props)
	}
	return e
}
