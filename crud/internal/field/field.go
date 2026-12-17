// Package field holds what crud and crudtest both read from a column's tags.
package field

import (
	"strings"

	"gorm.io/gorm/schema"
)

// JSONName is the name encoding/json gives the field, or "" if it hides it.
func JSONName(f *schema.Field) string {
	switch name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name {
	case "":
		return f.Name
	case "-":
		return ""
	default:
		return name
	}
}
