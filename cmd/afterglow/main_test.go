package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args     []string
		wantCode int
		wantOut  string
	}{
		{nil, 0, "usage:"},
		{[]string{"version"}, 0, "afterglow dev"},
		{[]string{"nope"}, 2, "unknown command"},
	}
	for _, tc := range cases {
		var out, errOut bytes.Buffer
		code := run(tc.args, &out, &errOut)
		if code != tc.wantCode || !strings.Contains(out.String()+errOut.String(), tc.wantOut) {
			t.Errorf("run(%v) = %d, %q%q", tc.args, code, out.String(), errOut.String())
		}
	}
}
