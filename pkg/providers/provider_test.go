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
		// Default is OFF (0): unset/empty/invalid keep the built-in default.
		{name: "unset/empty defaults to off (0)", env: "", want: 0},
		{name: "whitespace defaults to off (0)", env: "   ", want: 0},
		{name: "explicit zero means off (0)", env: "0", want: 0},
		{name: "valid override wins", env: "1234", want: 1234 * time.Millisecond},
		{name: "300s override (previous default) still works", env: "300000", want: 300 * time.Second},
		{name: "120s override still works", env: "120000", want: 120 * time.Second},
		{name: "invalid falls back to off (0)", env: "abc", want: 0},
		{name: "negative falls back to off (0)", env: "-100", want: 0},
		{name: "non-integer falls back to off (0)", env: "12.5", want: 0},
		{name: "exactly 1h is kept", env: "3600000", want: time.Hour},
		{name: "just above 1h clamps to 1h", env: "3600001", want: time.Hour},
		{name: "max int64 clamps to 1h instead of wrapping", env: "9223372036854775807", want: time.Hour},
		{name: "max int64-1 clamps to 1h instead of wrapping", env: "9223372036854775806", want: time.Hour},
		{name: "huge int64 value clamps to 1h", env: "9223372036854770000", want: time.Hour},
		{name: "beyond int64 falls back to off (0)", env: "99999999999999999999", want: 0},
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
		// Default is OFF (0) for both variables.
		{name: "unset/empty defaults to off (0)", slowEnv: "", cliEnv: "", want: 0},
		{name: "whitespace defaults to off (0)", slowEnv: "", cliEnv: "   ", want: 0},
		{name: "valid cli override wins", slowEnv: "", cliEnv: "4567", want: 4567 * time.Millisecond},
		{name: "valid cli override wins over global", slowEnv: "1234", cliEnv: "4567", want: 4567 * time.Millisecond},
		{name: "valid cli override wins over zero (off) global", slowEnv: "0", cliEnv: "4567", want: 4567 * time.Millisecond},
		{name: "unset cli inherits valid global", slowEnv: "1234", cliEnv: "", want: 1234 * time.Millisecond},
		{name: "invalid cli inherits valid global", slowEnv: "1234", cliEnv: "abc", want: 1234 * time.Millisecond},
		// Explicit 0 is a setting, not "unset": cli off wins over positive global.
		{name: "zero cli means off and wins over valid global", slowEnv: "1234", cliEnv: "0", want: 0},
		{name: "negative cli inherits valid global", slowEnv: "1234", cliEnv: "-100", want: 1234 * time.Millisecond},
		{name: "invalid falls back to off (0)", slowEnv: "", cliEnv: "abc", want: 0},
		{name: "zero cli with unset global is off (0)", slowEnv: "", cliEnv: "0", want: 0},
		{name: "negative falls back to off (0)", slowEnv: "", cliEnv: "-100", want: 0},
		{name: "non-integer falls back to off (0)", slowEnv: "", cliEnv: "12.5", want: 0},
		{name: "invalid global falls back to off (0)", slowEnv: "abc", cliEnv: "", want: 0},
		{name: "zero global with unset cli is off (0)", slowEnv: "0", cliEnv: "", want: 0},
		{name: "negative global falls back to off (0)", slowEnv: "-100", cliEnv: "", want: 0},
		{name: "120s global inherited when cli unset", slowEnv: "120000", cliEnv: "", want: 120 * time.Second},
		{name: "max int64 cli clamps to 1h", slowEnv: "", cliEnv: "9223372036854775807", want: time.Hour},
		{name: "max int64-1 cli clamps to 1h", slowEnv: "", cliEnv: "9223372036854775806", want: time.Hour},
		{name: "max int64 global clamps to 1h when cli unset", slowEnv: "9223372036854775807", cliEnv: "", want: time.Hour},
		{name: "beyond int64 cli inherits valid global", slowEnv: "1234", cliEnv: "99999999999999999999", want: 1234 * time.Millisecond},
		{name: "beyond int64 global falls back to off (0)", slowEnv: "99999999999999999999", cliEnv: "", want: 0},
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
