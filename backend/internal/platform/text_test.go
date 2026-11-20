package platform

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidText(t *testing.T) {
	require.True(t, ValidText("Xin chào\nbạn\t"))
	require.False(t, ValidText("a\x00b"))
	require.False(t, ValidText("a\xffb"))
	require.True(t, PlainText("élise@x.vn"))
	require.False(t, PlainText("a\nb"))
	require.False(t, PlainText("a\x00b"))
	require.False(t, PlainText("a\u0085b"))
	require.False(t, PlainText("a\xffb"))
}
