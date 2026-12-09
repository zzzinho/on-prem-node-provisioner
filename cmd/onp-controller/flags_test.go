package main

import (
	"flag"
	"io"
	"testing"
	"time"
)

func TestPowerOnRetryTimeoutFlagRejectsNonPositive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		arg     string
		want    time.Duration
		wantErr bool
	}{
		{arg: "45m", want: 45 * time.Minute},
		{arg: "0", wantErr: true},
		{arg: "0s", wantErr: true},
		{arg: "-1m", wantErr: true},
		{arg: "soon", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.arg, func(t *testing.T) {
			t.Parallel()
			fs := flag.NewFlagSet("onp-controller", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			d := positiveDuration(30 * time.Minute)
			fs.Var(&d, "power-on-retry-timeout", "")

			err := fs.Parse([]string{"--power-on-retry-timeout=" + tt.arg})
			if tt.wantErr {
				if err == nil {
					t.Errorf("Parse(%q) = nil, want an error", tt.arg)
				}
				return
			}
			if err != nil || time.Duration(d) != tt.want {
				t.Errorf("Parse(%q) = %v, value %v; want nil, %v", tt.arg, err, time.Duration(d), tt.want)
			}
		})
	}
}
