package args

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestBindingPairsInterval(t *testing.T) {
	assert.Equal(t, 8*time.Hour, bindingPairsInterval(0), "invalid gets the default")
	assert.Equal(t, 8*time.Hour, bindingPairsInterval(-3))
	assert.Equal(t, 1*time.Hour, bindingPairsInterval(1))
	assert.Equal(t, 3*time.Hour, bindingPairsInterval(3))
	assert.Equal(t, 8*time.Hour, bindingPairsInterval(24)) // the rules expire after 24h, so 8h is the maximum
}
