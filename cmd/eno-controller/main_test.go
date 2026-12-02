package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutorSource(t *testing.T) {
	self := "/eno-controller"

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "fips", args: []string{"--fips=true"}, want: self},
		{name: "fips bare flag", args: []string{"--fips"}, want: self},
		{name: "fips single dash", args: []string{"-fips=1"}, want: self},
		{name: "static", args: []string{"--fips=false"}, want: staticExecutorPath},
		{name: "older controllers pass no flag", args: nil, want: staticExecutorPath},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := executorSource(tc.args, self)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	_, err := executorSource([]string{"--fips=maybe"}, self)
	assert.Error(t, err)
}
