package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
)

// MaxBody is the largest request body Bind reads.
const MaxBody = 1 << 20

// A separate instance, so that the JSON names do not leak into gin's global
// validator.
var validate = func() *validator.Validate {
	v := validator.New(validator.WithRequiredStructEnabled())
	v.SetTagName("binding")
	v.RegisterTagNameFunc(func(f reflect.StructField) string {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			return ""
		}
		return name
	})
	return v
}()

// Validate checks the `binding` tags of a struct. The error is a 422 whose
// Fields map JSON names to the broken rule, such as "required" or "max=200".
func Validate(v any) error {
	err := validate.Struct(v)
	var ve validator.ValidationErrors
	if !errors.As(err, &ve) {
		return err
	}
	root := reflect.Indirect(reflect.ValueOf(v)).Type().Name() + "."
	fields := make(map[string]string, len(ve))
	for _, fe := range ve {
		rule := fe.Tag()
		if fe.Param() != "" {
			rule += "=" + fe.Param()
		}
		fields[strings.TrimPrefix(fe.Namespace(), root)] = rule
	}
	return invalid(fields)
}

// Bind reads a JSON body of at most MaxBody into v and validates it.
func Bind(c *gin.Context, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, MaxBody))
	err := d.Decode(v)
	if err == nil {
		if err = d.Decode(&struct{}{}); err == io.EOF {
			return Validate(v)
		}
	}
	var big *http.MaxBytesError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &big):
		return Invalid("body", "larger than 1 MiB")
	case errors.As(err, &typ) && typ.Field != "":
		return Invalid(typ.Field, "must be "+typ.Type.String())
	}
	return Invalid("body", "invalid JSON")
}
