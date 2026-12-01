package haproxy

import "testing"

func TestParseRuntimeInfo(t *testing.T) {
	for _, tc := range []struct {
		name string
		info string
		want RuntimeInfo
		bad  bool
	}{
		{name: "process identity", info: "Name: HAProxy\nPid: 1234\nUptime_sec: 42\nVersion: fake\n", want: RuntimeInfo{PID: 1234, UptimeSec: 42}},
		{name: "missing fields", info: "Name: HAProxy\nVersion: fake\n", bad: true},
		{name: "invalid pid", info: "Pid: nope\nUptime_sec: 42\n", bad: true},
		{name: "invalid uptime", info: "Pid: 1234\nUptime_sec: old\n", bad: true},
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
