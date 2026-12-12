package providers

import (
	"testing"
	"time"
)

func TestSlowResponseTimeout(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want time.Duration
	}{
		{name: "unset/empty defaults to 300s", env: "", want: 300 * time.Second},
		{name: "whitespace defaults to 300s", env: "   ", want: 300 * time.Second},
		{name: "valid override wins", env: "1234", want: 1234 * time.Millisecond},
		{name: "invalid falls back to 300s", env: "abc", want: 300 * time.Second},
		{name: "zero falls back to 300s", env: "0", want: 300 * time.Second},
		{name: "negative falls back to 300s", env: "-100", want: 300 * time.Second},
		{name: "non-integer falls back to 300s", env: "12.5", want: 300 * time.Second},
		{name: "exactly 1h is kept", env: "3600000", want: time.Hour},
		{name: "just above 1h clamps to 1h", env: "3600001", want: time.Hour},
		{name: "max int64 clamps to 1h instead of wrapping", env: "9223372036854775807", want: time.Hour},
		{name: "max int64-1 clamps to 1h instead of wrapping", env: "9223372036854775806", want: time.Hour},
		{name: "huge int64 value clamps to 1h", env: "9223372036854770000", want: time.Hour},
		{name: "beyond int64 falls back to 300s", env: "99999999999999999999", want: 300 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOROUTE_SLOW_RESPONSE_MS", tc.env)
			if got := SlowResponseTimeout(); got != tc.want {
				t.Errorf("SlowResponseTimeout() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpenCodeCLIGenerationTimeout(t *testing.T) {
	tests := []struct {
		name    string
		slowEnv string
		cliEnv  string
		want    time.Duration
	}{
		{name: "unset/empty defaults to 300s", slowEnv: "", cliEnv: "", want: 300 * time.Second},
		{name: "whitespace defaults to 300s", slowEnv: "", cliEnv: "   ", want: 300 * time.Second},
		{name: "valid cli override wins", slowEnv: "", cliEnv: "4567", want: 4567 * time.Millisecond},
		{name: "valid cli override wins over global", slowEnv: "1234", cliEnv: "4567", want: 4567 * time.Millisecond},
		{name: "unset cli inherits valid global", slowEnv: "1234", cliEnv: "", want: 1234 * time.Millisecond},
		{name: "invalid cli inherits valid global", slowEnv: "1234", cliEnv: "abc", want: 1234 * time.Millisecond},
		{name: "zero cli inherits valid global", slowEnv: "1234", cliEnv: "0", want: 1234 * time.Millisecond},
		{name: "negative cli inherits valid global", slowEnv: "1234", cliEnv: "-100", want: 1234 * time.Millisecond},
		{name: "invalid falls back to 300s", slowEnv: "", cliEnv: "abc", want: 300 * time.Second},
		{name: "zero falls back to 300s", slowEnv: "", cliEnv: "0", want: 300 * time.Second},
		{name: "negative falls back to 300s", slowEnv: "", cliEnv: "-100", want: 300 * time.Second},
		{name: "non-integer falls back to 300s", slowEnv: "", cliEnv: "12.5", want: 300 * time.Second},
		{name: "invalid global falls back to 300s", slowEnv: "abc", cliEnv: "", want: 300 * time.Second},
		{name: "zero global falls back to 300s", slowEnv: "0", cliEnv: "", want: 300 * time.Second},
		{name: "negative global falls back to 300s", slowEnv: "-100", cliEnv: "", want: 300 * time.Second},
		{name: "max int64 cli clamps to 1h", slowEnv: "", cliEnv: "9223372036854775807", want: time.Hour},
		{name: "max int64-1 cli clamps to 1h", slowEnv: "", cliEnv: "9223372036854775806", want: time.Hour},
		{name: "max int64 global clamps to 1h when cli unset", slowEnv: "9223372036854775807", cliEnv: "", want: time.Hour},
		{name: "beyond int64 cli inherits valid global", slowEnv: "1234", cliEnv: "99999999999999999999", want: 1234 * time.Millisecond},
		{name: "beyond int64 global falls back to 300s", slowEnv: "99999999999999999999", cliEnv: "", want: 300 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOROUTE_SLOW_RESPONSE_MS", tc.slowEnv)
			t.Setenv("GOROUTE_OPENCODE_CLI_TIMEOUT_MS", tc.cliEnv)
			if got := OpenCodeCLIGenerationTimeout(); got != tc.want {
				t.Errorf("OpenCodeCLIGenerationTimeout() = %v, want %v", got, tc.want)
			}
		})
	}
}
