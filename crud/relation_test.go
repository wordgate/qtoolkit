package crud_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/crud"
	"github.com/wordgate/qtoolkit/crud/crudtest"
	"github.com/wordgate/qtoolkit/tenant"
)

type course struct {
	ID        uint64         `json:"id" gorm:"primaryKey"`
	TenantID  int64          `json:"-" gorm:"not null;index;index:idx_courses_teacher_id,priority:1"`
	DeletedAt gorm.DeletedAt `json:"-"`
	TeacherID uint64         `json:"teacherId" gorm:"not null;index:idx_courses_teacher_id,priority:2"`
	Title     string         `json:"title" gorm:"size:100;not null"`
}

type lesson struct {
	ID       uint64  `json:"id" gorm:"primaryKey"`
	TenantID int64   `json:"-" gorm:"not null;index;index:idx_lessons_course_id,priority:1"`
	CourseID uint64  `json:"courseId" gorm:"not null;index:idx_lessons_course_id,priority:2" crud:"write" binding:"required"`
	Course   *course `json:"course,omitempty" gorm:"-:migration"`
	Title    string  `json:"title" gorm:"size:100;not null" crud:"write"`
}

// A course is optional here, and only the server sets the second one.
type note struct {
	ID       uint64  `json:"id" gorm:"primaryKey"`
	TenantID int64   `json:"-" gorm:"not null;index"`
	CourseID *uint64 `json:"courseId" crud:"write"`
	Course   *course `json:"-" gorm:"-:migration"`
	SeenID   *uint64 `json:"seenId" gorm:"default:99"`
	Seen     *course `json:"-" gorm:"-:migration"`
}

// courseRef is the part of a course that a lesson shows.
type courseRef struct {
	ID        uint64         `json:"id"`
	TenantID  int64          `json:"-"`
	DeletedAt gorm.DeletedAt `json:"-"`
	Title     string         `json:"title"`
}

func (courseRef) TableName() string { return "courses" }

type shortLesson struct {
	ID       uint64     `json:"id" gorm:"primaryKey"`
	TenantID int64      `json:"-" gorm:"not null;index"`
	CourseID uint64     `json:"courseId" gorm:"not null" crud:"write" binding:"required"`
	Course   *courseRef `json:"course,omitempty" gorm:"-:migration"`
}

func (shortLesson) TableName() string { return "lessons" }

type enrollment struct {
	ID       uint64  `json:"id" gorm:"primaryKey"`
	TenantID int64   `json:"-" gorm:"not null;index;uniqueIndex:idx_enrollment,priority:1;index:idx_enrollments_member_id,priority:1"`
	CourseID uint64  `json:"courseId" gorm:"not null;uniqueIndex:idx_enrollment,priority:2" crud:"create" binding:"required"`
	Course   *course `json:"course,omitempty" gorm:"-:migration"`
	MemberID uint64  `json:"memberId" gorm:"not null;uniqueIndex:idx_enrollment,priority:3;index:idx_enrollments_member_id,priority:2" crud:"create" binding:"required"`
}

// statements is a logger that keeps the SQL.
type statements struct {
	logger.Interface
	sql []string
}

func (s *statements) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	s.sql = append(s.sql, sql)
}

// school serves requests of tenant 1 on a guarded handle.
type school struct {
	*client
	log *statements
}

func newSchool(t *testing.T) *school {
	tx := crudtest.DB(t, &course{}, &lesson{}, &note{}, &enrollment{})
	s := &school{log: &statements{Interface: logger.Discard}}
	shared, err := gorm.Open(mysql.New(mysql.Config{Conn: tx.Statement.ConnPool}), &gorm.Config{Logger: s.log})
	require.NoError(t, err)
	db, err := tenant.Guard(shared)
	require.NoError(t, err)
	h := gin.New()
	h.Use(tenant.Bind(func(*gin.Context) (any, error) { return 1, nil }))
	s.client = &client{t, db, h}
	return s
}

func (s *school) as(id int) *gorm.DB { return s.db.WithContext(tenant.With(context.Background(), id)) }

func (s *school) course(tenant int, c course) uint64 {
	s.t.Helper()
	require.NoError(s.t, s.as(tenant).Create(&c).Error)
	return c.ID
}

func (s *school) statements(method, path, body string) (reply, int) {
	s.log.sql = nil
	w := httptest.NewRecorder()
	s.h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	r := reply{Status: w.Code}
	require.NoError(s.t, json.Unmarshal(w.Body.Bytes(), &r), "%s", w.Body)
	r.Status = w.Code
	return r, len(s.log.sql)
}

func TestParent_MustExist(t *testing.T) {
	s := newSchool(t)
	own, gone, foreign := s.course(1, course{}), s.course(1, course{}), s.course(2, course{})
	require.NoError(t, s.as(1).Delete(&course{ID: gone}).Error)
	crud.New[lesson]().BeforeSave(func(_ context.Context, _ *gorm.DB, _, l *lesson) error {
		assert.Equal(t, own, l.CourseID, "the hook sees only courses that exist")
		return nil
	}).Mount(s.h, "/lessons", s.db)
	stored := lesson{CourseID: own, Title: "a"}
	require.NoError(t, s.as(1).Create(&stored).Error)

	for name, id := range map[string]uint64{"missing": 1 << 40, "deleted": gone, "foreign": foreign} {
		for method, path := range map[string]string{"POST": "/lessons", "PATCH": fmt.Sprint("/lessons/", stored.ID)} {
			r, _ := s.statements(method, path, fmt.Sprintf(`{"courseId":%d}`, id))
			assert.Equal(t, 422, r.Status, "%s %s", method, name)
			assert.Equal(t, map[string]string{"courseId": "not found"}, r.Fields, "%s %s", method, name)
		}
	}
	var rows []lesson
	require.NoError(t, s.as(1).Find(&rows).Error)
	assert.Equal(t, []lesson{stored}, rows)

	r, _ := s.statements("POST", "/lessons", fmt.Sprintf(`{"courseId":%d}`, own))
	assert.Equal(t, 200, r.Status, r.Fields)
}

// A lesson of a deleted course can still be changed, and costs no look-up.
func TestParent_OnlyReadWhenItChanges(t *testing.T) {
	s := newSchool(t)
	crud.New[lesson]().Mount(s.h, "/lessons", s.db)
	gone := s.course(1, course{})
	l := lesson{CourseID: gone, Title: "a"}
	require.NoError(t, s.as(1).Create(&l).Error)
	require.NoError(t, s.as(1).Delete(&course{ID: gone}).Error)
	r, _ := s.statements("PATCH", fmt.Sprint("/lessons/", l.ID), fmt.Sprintf(`{"title":"b","courseId":%d}`, gone))
	assert.Equal(t, 200, r.Status, r.Fields)
	for _, sql := range s.log.sql {
		assert.NotContains(t, sql, "`courses`")
	}
}

func TestParent_EmptyOrNotWritableIsNotChecked(t *testing.T) {
	s := newSchool(t)
	crud.New[note]().Mount(s.h, "/notes", s.db)
	for _, body := range []string{`{}`, `{"courseId":null}`} {
		r, _ := s.statements("POST", "/notes", body)
		assert.Equal(t, 200, r.Status, "%s %v", body, r.Fields)
	}
	r, _ := s.statements("POST", "/notes", `{"courseId":1099511627776}`)
	assert.Equal(t, 422, r.Status)
}

// The examples of the README.

func TestScope_PreloadsTheRelatedRow(t *testing.T) {
	s := newSchool(t)
	crud.New[lesson]().
		Scope(func(c *gin.Context, q *gorm.DB) *gorm.DB { return q.Preload("Course") }).
		Mount(s.h, "/lessons", s.db)
	for i := range 20 {
		require.NoError(t, s.as(1).Create(&lesson{CourseID: s.course(1, course{Title: fmt.Sprint("c", i)})}).Error)
	}
	for _, n := range []int{1, 20} {
		r, sql := s.statements("GET", fmt.Sprint("/lessons?pageSize=", n), "")
		assert.Equal(t, 3, sql, "count, page, courses: %v", s.log.sql)
		var p struct{ Items []lesson }
		require.NoError(t, json.Unmarshal(r.Data, &p))
		require.Len(t, p.Items, n)
		for i, l := range p.Items {
			require.NotNil(t, l.Course)
			assert.Equal(t, fmt.Sprint("c", i), l.Course.Title)
		}
	}
}

func TestScope_PreloadsASmallerType(t *testing.T) {
	s := newSchool(t)
	crud.New[shortLesson]().
		Scope(func(c *gin.Context, q *gorm.DB) *gorm.DB { return q.Preload("Course") }).
		Mount(s.h, "/lessons", s.db)
	own, gone := s.course(1, course{Title: "Go", TeacherID: 5}), s.course(1, course{})
	require.NoError(t, s.as(1).Delete(&course{ID: gone}).Error)
	l := lesson{CourseID: own}
	require.NoError(t, s.as(1).Create(&l).Error)
	r, _ := s.statements("GET", fmt.Sprint("/lessons/", l.ID), "")
	assert.JSONEq(t, fmt.Sprintf(`{"id":%d,"courseId":%d,"course":{"id":%d,"title":"Go"}}`, l.ID, own, own), string(r.Data))
	r, _ = s.statements("POST", "/lessons", fmt.Sprintf(`{"courseId":%d}`, gone))
	assert.Equal(t, map[string]string{"courseId": "not found"}, r.Fields)
}

func TestScope_FiltersOverTwoRelations(t *testing.T) {
	s := newSchool(t)
	db := s.db
	crud.New[lesson]().Scope(func(c *gin.Context, q *gorm.DB) *gorm.DB {
		if s, ok := c.GetQuery("teacherId"); ok {
			id, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				_ = q.AddError(api.Invalid("teacherId", "must be a number"))
				return q
			}
			courses := db.WithContext(c.Request.Context()).Model(&course{}).Select("id").Where("teacher_id = ?", id)
			q = q.Where("course_id IN (?)", courses)
		}
		return q
	}).Mount(s.h, "/lessons", s.db)
	for teacher := range uint64(3) {
		require.NoError(t, s.as(1).Create(&lesson{CourseID: s.course(1, course{TeacherID: teacher}), Title: fmt.Sprint(teacher)}).Error)
	}
	r, _ := s.statements("GET", "/lessons?teacherId=2", "")
	var p struct{ Items []lesson }
	require.NoError(t, json.Unmarshal(r.Data, &p))
	require.Len(t, p.Items, 1)
	assert.Equal(t, "2", p.Items[0].Title)

	r, _ = s.statements("GET", "/lessons?teacherId=abc", "")
	assert.Equal(t, 422, r.Status)
	assert.Equal(t, map[string]string{"teacherId": "must be a number"}, r.Fields)
}

func TestLinkTable(t *testing.T) {
	s := newSchool(t)
	crud.New[enrollment]().Only(crud.List, crud.Create, crud.Delete).Filter("course_id", "member_id").Mount(s.h, "/enrollments", s.db)
	join := fmt.Sprintf(`{"courseId":%d,"memberId":7}`, s.course(1, course{}))
	r, _ := s.statements("POST", "/enrollments", join)
	require.Equal(t, 200, r.Status, r.Fields)
	var e enrollment
	require.NoError(t, json.Unmarshal(r.Data, &e))

	r, _ = s.statements("POST", "/enrollments", join)
	assert.Equal(t, 409, r.Status, "joined already")
	r, _ = s.statements("DELETE", fmt.Sprint("/enrollments/", e.ID), "")
	assert.Equal(t, 200, r.Status)
	r, _ = s.statements("POST", "/enrollments", join)
	assert.Equal(t, 200, r.Status, "joins again")
}
