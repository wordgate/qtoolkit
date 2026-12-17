// Package announcement is an example resource: the announcement admin API of a
// real service, which took 298 lines by hand.
package announcement

import "github.com/wordgate/qtoolkit/crud"

var Resource = crud.New[Announcement]().
	Filter("brand").
	Sort("-created_at").
	BeforeSave(checkVersions).
	Action("activate", activate).
	Action("deactivate", deactivate)
