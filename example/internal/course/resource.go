package course

import (
	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/example/internal/access"
)

// Resource serves the endpoints of Course. Mount it on a router:
//
//	s, err := tenant.Guard(db) // the shared db refuses tenant models
//	api := router.Group("/api", signIn, tenant.Bind(tenantOfUser))
//	Resource.Mount(api, "/courses", s)
var Resource = crud.New[Course]().
	Sort("-created_at").
	Use(crud.Delete, access.Require("admin")).
	BeforeSave(beforeSave)
