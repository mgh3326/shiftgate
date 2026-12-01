package haproxy

import "testing"

func TestParseInfoPID(t *testing.T) {
	for _, tc := range []struct {
		name string
		info string
		want int
		bad  bool
	}{
		{name: "pid field", info: "Name: HAProxy\nPid: 1234\nVersion: fake\n", want: 1234},
		{name: "missing pid", info: "Name: HAProxy\nVersion: fake\n", bad: true},
		{name: "invalid pid", info: "Pid: nope\n", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseInfoPID(tc.info)
			if tc.bad {
				if err == nil {
					t.Fatalf("parseInfoPID(%q) succeeded with %d", tc.info, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parseInfoPID(%q) = %d, %v; want %d, nil", tc.info, got, err, tc.want)
			}
		})
	}
}
