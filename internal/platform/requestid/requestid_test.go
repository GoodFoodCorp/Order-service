package requestid

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWithAndFrom(t *testing.T) {
	ctx := With(context.Background(), "req-42")
	assert.Equal(t, "req-42", From(ctx))
}

func TestFromWithoutIDIsEmpty(t *testing.T) {
	assert.Equal(t, "", From(context.Background()))
}
