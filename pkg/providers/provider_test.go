package providers

import (
	"testing"
	"time"
)

func TestOpenCodeCLIGenerationTimeout(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want time.Duration
	}{
		{name: "unset/empty defaults to 300s", env: "", want: 300 * time.Second},
		{name: "whitespace defaults to 300s", env: "   ", want: 300 * time.Second},
		{name: "valid override wins", env: "4567", want: 4567 * time.Millisecond},
		{name: "invalid falls back to 300s", env: "abc", want: 300 * time.Second},
		{name: "zero falls back to 300s", env: "0", want: 300 * time.Second},
		{name: "negative falls back to 300s", env: "-100", want: 300 * time.Second},
		{name: "non-integer falls back to 300s", env: "12.5", want: 300 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", tc.env)
			if got := OpenCodeCLIGenerationTimeout(); got != tc.want {
				t.Errorf("OpenCodeCLIGenerationTimeout() = %v, want %v", got, tc.want)
			}
		})
	}
}
