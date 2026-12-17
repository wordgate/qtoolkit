package gen

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseField_Tags(t *testing.T) {
	cases := []struct{ arg, goType, tag string }{
		{"title:string:required,max=200", "string",
			`json:"title" gorm:"column:title;size:200;not null" crud:"write" binding:"required,max=200"`},
		{"credits:int", "int",
			`json:"credits" gorm:"column:credits;not null" crud:"write"`},
		{"level:string:oneof=a|b,default=a", "string",
			`json:"level" gorm:"column:level;size:255;not null;default:a" crud:"write" binding:"oneof=a b"`},
		{"openMode:string:oneof=external|webview,create", "string",
			`json:"openMode" gorm:"column:open_mode;size:255;not null" crud:"create" binding:"omitempty,oneof=external webview"`},
		{"note:text:readonly", "string",
			`json:"note" gorm:"column:note;type:text;not null"`},
		// A non-zero default on a non-string column needs a pointer.
		{"limit:int:default=5", "*int",
			`json:"limit" gorm:"column:limit;not null;default:5" crud:"write"`},
		{"active:bool:default=true", "*bool",
			`json:"active" gorm:"column:active;not null;default:true" crud:"write"`},
		{"hidden:bool:default=false", "bool",
			`json:"hidden" gorm:"column:hidden;not null;default:false" crud:"write"`},
		// required on a non-string column means "present", so it is a pointer.
		{"credits:int:required,min=1", "*int",
			`json:"credits" gorm:"column:credits;not null" crud:"write" binding:"required,min=1"`},
		{"startsAt:time:required", "*time.Time",
			`json:"startsAt" gorm:"column:starts_at;not null" crud:"write" binding:"required"`},
		// A zero time cannot be stored in a NOT NULL datetime.
		{"endsAt:time", "*time.Time",
			`json:"endsAt" gorm:"column:ends_at" crud:"write"`},
		{"extra:json", "json.RawMessage",
			`json:"extra" gorm:"column:extra;type:json" crud:"write"`},
		{"price:int64:min=0,index,filter", "int64",
			`json:"price" gorm:"column:price;not null;index" crud:"write" binding:"min=0"`},
		{"code:string:unique", "string",
			`json:"code" gorm:"column:code;size:255;not null;unique" crud:"write"`},
	}
	for _, c := range cases {
		t.Run(c.arg, func(t *testing.T) {
			f, err := parseField(c.arg)
			require.NoError(t, err)
			assert.Equal(t, c.goType, f.GoType)
			assert.Equal(t, c.tag, f.Tag())
		})
	}
}

func TestParseField_AcceptsWhatTheRulesAllow(t *testing.T) {
	for _, arg := range []string{
		"qty:int:min=1,default=3", "qty:int:min=1,required", "qty:int:min=0", "qty:int:oneof=0|1",
		"qty:int:max=5", "code:string:max=768,unique", "bio:string:max=2000", "code:string:unique",
	} {
		_, err := parseField(arg)
		assert.NoError(t, err, arg)
	}
}

func TestParseField_Filter(t *testing.T) {
	f, err := parseField("price:int64:filter")
	require.NoError(t, err)
	assert.True(t, f.Filter)
	assert.Equal(t, "price", f.Column)
}

func TestParseField_Errors(t *testing.T) {
	bad := []struct{ arg, want string }{
		{"title", "name:type"},
		{"title:varchar", "unknown type"},
		{"title:string:shiny", "unknown rule"},
		{"title:string:required,required", "twice"},
		{"type:string", "keyword"},
		{"1abc:string", "invalid name"},
		{"na-me:string", "invalid name"},
		{"id:int", "reserved"},
		{"created_at:time", "reserved"},
		{"tenantId:int", "reserved"},
		{"tableName:string", "reserved"},
		{"flag:bool:max=3", "max"},
		{"title:string:max=x", "max"},
		{"title:string:max=5000", "text"},
		{"body:text:unique", "unique"},
		{"body:text:filter", "filter"},
		{"title:string:oneof=a|b c", "oneof"},
		{"title:string:oneof=a|b,default=z", "default"},
		{"title:string:default=it's", "default"},
		{"title:string:default=a;b", "default"},
		{"title:string:default=a`b", "default"},
		{"qty:int:default=x", "default"},
		{"on:bool:default=maybe", "default"},
		{"at:time:default=now", "default"},
		{"title:string:create,readonly", "create"},
		// Without a client value the field is 0, and 0 fails these rules.
		{"qty:int:min=1", "required or default"},
		{"qty:int:max=-1", "required or default"},
		{"qty:int64:oneof=1|2", "required or default"},
		{"qty:int:min=1,default=0", "required or default"},
		// MariaDB indexes at most 3072 bytes: 768 utf8mb4 characters.
		{"code:string:max=769,unique", "768"},
		{"code:string:max=800,index", "768"},
	}
	for _, c := range bad {
		t.Run(c.arg, func(t *testing.T) {
			_, err := parseField(c.arg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.arg, "the error names the argument")
			assert.Contains(t, err.Error(), c.want)
		})
	}
}

func TestBuild_Errors(t *testing.T) {
	bad := []struct {
		name string
		o    Options
		want string
	}{
		{"duplicate field", Options{Name: "Course", Fields: []string{"title:string", "title:int"}}, "title:int"},
		{"same column", Options{Name: "Course", Fields: []string{"openMode:string", "open_mode:string"}}, "open_mode:string"},
		{"no name", Options{}, "name"},
		{"keyword package", Options{Name: "Select"}, "keyword"},
		{"bad name", Options{Name: "../x"}, "name"},
		{"reserved type", Options{Name: "Resource"}, "reserved"},
		{"fields and table", Options{Name: "Course", Fields: []string{"a:int"}, Table: "courses"}, "table"},
		{"action is an op", Options{Name: "Course", Actions: []string{"delete"}}, "delete"},
		{"action twice", Options{Name: "Course", Actions: []string{"publish", "publish"}}, "publish"},
		{"action not identifier", Options{Name: "Course", Actions: []string{"pub-lish"}}, "pub-lish"},
		{"action keyword", Options{Name: "Course", Actions: []string{"go"}}, "go"},
		{"action reserved", Options{Name: "Course", Actions: []string{"valid"}}, "valid"},
		{"package main", Options{Name: "Main"}, "main"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			_, err := build(c.o)
			require.Error(t, err)
			assert.True(t, strings.Contains(err.Error(), c.want), err.Error())
		})
	}
}

// An action is a package-level function in the generated package.
func TestBuild_ActionNamesThatDoNotCompile(t *testing.T) {
	for _, a := range []string{
		"init", "error", "string", "any", "nil", "true", "len", "new", "int", "make",
		"context", "gorm", "crud", "time", "json", "fmt", "atomic", "testing", "crudtest",
	} {
		_, err := build(Options{Name: "Course", Actions: []string{a}})
		require.Error(t, err, a)
		assert.Contains(t, err.Error(), a)
	}
}

// A unique value is unique within a tenant: a global unique index would tell a
// tenant that another one holds the value.
func TestBuild_TenantUniqueIsPerTenant(t *testing.T) {
	m, err := build(Options{Name: "Course", Tenant: true, Fields: []string{"title:string:required,max=200,unique", "code:string:unique", "level:string:index"}})
	require.NoError(t, err)
	tags := map[string]string{}
	for _, f := range m.Fields {
		tags[f.Name] = f.Tag()
	}
	assert.Equal(t, `json:"-" gorm:"column:tenant_id;not null;uniqueIndex:uni_courses_title,priority:1;uniqueIndex:uni_courses_code,priority:1;index:idx_courses_created_at,priority:1"`, tags["TenantID"])
	assert.Equal(t, `json:"title" gorm:"column:title;size:200;not null;uniqueIndex:uni_courses_title,priority:2" crud:"write" binding:"required,max=200"`, tags["Title"])
	assert.Contains(t, tags["Code"], "uniqueIndex:uni_courses_code,priority:2")
	assert.NotContains(t, tags["Code"], ";unique;")
	assert.Contains(t, tags["Level"], ";index")
	for name, tag := range tags {
		assert.NotRegexp(t, `;unique($|;)`, tag, name)
	}

	files, err := render("internal", m)
	require.NoError(t, err)
	var test string
	for _, f := range files {
		if strings.HasSuffix(f.Path, "api_test.go") {
			test = f.Content
		}
	}
	assert.Contains(t, test, "crudtest.Run(t, Resource, valid, crudtest.Tenants(uint64(1), uint64(2)))")
	for _, f := range files {
		if strings.HasSuffix(f.Path, "resource.go") {
			assert.Contains(t, f.Content, "tenant.Guard(db)")
			assert.Contains(t, f.Content, `Resource.Mount(api, "/courses", s)`)
			assert.NotContains(t, f.Content, "Mount(router")
		}
	}
}

func TestBuild_WithoutTenantThereIsNoTenantID(t *testing.T) {
	m, err := build(Options{Name: "Course", Fields: []string{"title:string:unique"}})
	require.NoError(t, err)
	for _, f := range m.Fields {
		assert.NotEqual(t, "TenantID", f.Name)
	}
}

// A blank line would detach the comment from the variable.
func TestRender_ResourceKeepsItsDocComment(t *testing.T) {
	for _, tenant := range []bool{false, true} {
		m, err := build(Options{Name: "Course", Tenant: tenant})
		require.NoError(t, err)
		files, err := render("internal", m)
		require.NoError(t, err)
		for _, f := range files {
			if strings.HasSuffix(f.Path, "resource.go") {
				assert.Regexp(t, `(?m)^//\tResource\.Mount\(.*\)\nvar Resource = `, f.Content)
			}
		}
	}
}

func tagsOf(t *testing.T, o Options) map[string]string {
	t.Helper()
	m, err := build(o)
	require.NoError(t, err)
	tags := map[string]string{}
	for _, f := range m.Fields {
		tags[f.Name] = f.Tag()
	}
	return tags
}

// The list sorts by created_at, so the index on it carries the tenant in front
// and the filter columns in the middle.
func TestBuild_IndexesFitTheQueries(t *testing.T) {
	tags := tagsOf(t, Options{Name: "Course", Tenant: true, Fields: []string{"status:string:max=20,filter", "kind:string:max=20,filter,unique", "note:string:max=20,index"}})
	assert.Contains(t, tags["TenantID"], "index:idx_courses_created_at,priority:1")
	assert.Contains(t, tags["CreatedAt"], "index:idx_courses_created_at,priority:2")
	assert.Contains(t, tags["TenantID"], "index:idx_courses_status,priority:1")
	assert.Contains(t, tags["Status"], "index:idx_courses_status,priority:2")
	assert.Contains(t, tags["CreatedAt"], "index:idx_courses_status,priority:3")
	assert.NotRegexp(t, `;index([;" ]|$)`, tags["Status"], "no plain index next to the composite one")
	assert.NotContains(t, tags["Kind"], "idx_courses_kind", "a unique index already starts with tenant_id, kind")
	assert.Regexp(t, `;index([;" ]|$)`, tags["Note"], "an index rule that is not a filter stays as asked")
	assert.Regexp(t, `;index([;" ]|$)`, tags["DeletedAt"])

	tags = tagsOf(t, Options{Name: "Course", Fields: []string{"status:string:max=20,filter", "ok:bool:filter"}})
	assert.Contains(t, tags["CreatedAt"], "index:idx_courses_created_at,priority:1")
	assert.Contains(t, tags["Status"], "index:idx_courses_status,priority:1")
	assert.Contains(t, tags["CreatedAt"], "index:idx_courses_status,priority:2")
	assert.Contains(t, tags["Ok"], "index:idx_courses_ok,priority:1")
	assert.NotContains(t, tags["TenantID"], "index")
}

func TestBuild_FilterOnALongStringCannotBeIndexed(t *testing.T) {
	_, err := build(Options{Name: "Course", Fields: []string{"title:string:max=1000,filter"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be indexed")
}
