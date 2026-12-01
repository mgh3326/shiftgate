package haproxy

import "testing"

func TestParseRuntimeInfo(t *testing.T) {
	for _, tc := range []struct {
		name string
		info string
		want RuntimeInfo
		bad  bool
	}{
		{name: "pid field", info: "Name: HAProxy\nPid: 1234\nVersion: fake\n", want: RuntimeInfo{PID: 1234}},
		{name: "missing pid", info: "Name: HAProxy\nVersion: fake\n", bad: true},
		{name: "invalid pid", info: "Pid: nope\n", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRuntimeInfo(tc.info)
			if tc.bad {
				if err == nil {
					t.Fatalf("parseRuntimeInfo(%q) succeeded with %+v", tc.info, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parseRuntimeInfo(%q) = %+v, %v; want %+v, nil", tc.info, got, err, tc.want)
			}
		})
	}
}
