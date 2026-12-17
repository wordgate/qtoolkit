package announcement

import (
	"context"
	"regexp"

	"github.com/wordgate/qtoolkit/api"
	"gorm.io/gorm"
)

var version = regexp.MustCompile(`^\d+\.\d+\.\d+(-|$)`) // 1.2.3 or 1.2.3-beta.1

func checkVersions(_ context.Context, _ *gorm.DB, _, a *Announcement) error {
	bad := map[string]string{}
	for name, v := range map[string]string{"minVersion": a.MinVersion, "maxVersion": a.MaxVersion} {
		if v != "" && !version.MatchString(v) {
			bad[name] = "must be x.y.z"
		}
	}
	if len(bad) > 0 {
		return &api.Error{Code: 422, Message: "invalid argument", Fields: bad}
	}
	return nil
}
