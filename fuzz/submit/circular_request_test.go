package fuzzsubmit

import "testing"

func TestCircularRequestClause(t *testing.T) {
	const without = `(TARGET.Arch == "X") && (TARGET.HasFileTransfer)`
	const with = `(TARGET.Arch == "X") && (TARGET.GPUs >= RequestGPUs) && (TARGET.HasFileTransfer)`
	cases := []struct {
		name          string
		attrs         map[string]string
		cppReq, goReq string
		want          bool
	}{
		{"refers to itself", map[string]string{"RequestGpus": "RequestGpus % queue"}, with, without, true},
		{"through another attribute", map[string]string{"RequestGpus": "A + 1", "A": "requestgpus"}, with, without, true},
		{"not circular", map[string]string{"RequestGpus": "A + 1", "A": "1"}, with, without, false},
		{"only reaches a cycle", map[string]string{"RequestGpus": "A", "A": "A"}, with, without, false},
		{"another clause differs too", map[string]string{"RequestGpus": "RequestGpus"}, with, `(TARGET.Arch == "Y") && (TARGET.HasFileTransfer)`, false},
		{"Go has the clause and C++ does not", map[string]string{"RequestGpus": "RequestGpus"}, without, with, false},
		{"a different resource is circular", map[string]string{"RequestGpus": "1", "RequestFoo": "RequestFoo"}, with, without, false},
	}
	for _, tc := range cases {
		if got := circularRequestClause(tc.attrs, tc.cppReq, tc.goReq); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
