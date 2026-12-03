package growth

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEID_Vectors(t *testing.T) {
	assert.Equal(t, "9d446c97-8365-5b75-944b-3d41c99588dd", EID("paid", "order-1001"))
	assert.Equal(t, "b9247dcd-4457-561e-baa3-f5b3076e3f3d", EID("paid", "order-1002"))
	assert.Equal(t, "6aa62d51-2f61-54d9-a66e-b63ff1f2a34c", EID("signup", "42"))
	assert.Regexp(t, uuidRE, EID("x", ""))
}
