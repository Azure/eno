package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestExecutorSource(t *testing.T) {
	self := "/eno-controller"

	assert.Equal(t, self, executorSource([]string{"--fips=true"}, self))
	assert.Equal(t, staticExecutorPath, executorSource([]string{"--fips=false"}, self))
	assert.Equal(t, staticExecutorPath, executorSource(nil, self), "older controllers pass no flag")
}
