//go:build integration
// +build integration

package testlib

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRegionCodesAtOffset(t *testing.T) {
	regions := []platformRegion{
		{Code: "ams"},
		{Code: "iad"},
		{Code: "ord"},
		{Code: "dfw"},
	}

	assert.Equal(t, []string{"ams", "iad"}, regionCodesAtOffset(regions, 2, 0))
	assert.Equal(t, []string{"iad", "ord"}, regionCodesAtOffset(regions, 2, 1))
	assert.Equal(t, []string{"dfw", "ams"}, regionCodesAtOffset(regions, 2, 3))
	assert.Equal(t, []string{"iad", "ord"}, regionCodesAtOffset(regions, 2, 5))
	assert.Equal(t, []string{"ams", "iad", "ord", "dfw"}, regionCodesAtOffset(regions, 8, 0))
	assert.Nil(t, regionCodesAtOffset(nil, 2, 0))
}
