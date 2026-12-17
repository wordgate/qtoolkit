package main

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The login skill shows code and settings of this service, so they cannot go stale.
func TestSkill_ShowsThisService(t *testing.T) {
	var source string
	for _, name := range []string{"login.go", "main_test.go", "example_config.yml"} {
		b, err := os.ReadFile(name)
		require.NoError(t, err)
		source += string(b)
	}
	skill, err := os.ReadFile("../plugin/skills/login/SKILL.md")
	require.NoError(t, err)
	blocks := regexp.MustCompile("(?s)```(?:go|yaml)\n(.*?)```").FindAllStringSubmatch(string(skill), -1)
	require.NotEmpty(t, blocks)
	for _, b := range blocks {
		assert.Contains(t, source, b[1])
	}
}
