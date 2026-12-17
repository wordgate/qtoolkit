package course

import (
	"testing"

	"github.com/wordgate/qtoolkit/crud/crudtest"
	"github.com/wordgate/qtoolkit/example/internal/access"
)

// TestResource checks every endpoint and rule the declaration promises.
func TestResource(t *testing.T) {
	crudtest.Run(t, Resource, valid, crudtest.With(access.As("admin")), crudtest.Tenants(uint64(1), uint64(2)))
}

// TODO: one test per business rule in hooks.go.
