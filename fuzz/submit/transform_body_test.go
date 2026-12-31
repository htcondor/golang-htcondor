package fuzzsubmit

import "testing"

func TestSameTransformBody(t *testing.T) {
	const req = `"REQUIREMENTS x == 1\036EVALSET RequestMemory `
	cases := []struct {
		name, attr, cpp, goVal string
		want                   bool
	}{
		{"a selection from a number", "transformbody_requestmemory", req + `0.A"`, req + `0 .A"`, true},
		{"inside an expression", "transformbody_requestmemory", req + `1 + 0.A"`, req + `1 + 0 .A"`, true},
		{"the blank on the C++ side", "transformbody_requestmemory", req + `0 .A"`, req + `0.A"`, false},
		{"another name", "transformbody_requestmemory", req + `0.A"`, req + `0 .B"`, false},
		{"another target", "transformbody_requestmemory", `"EVALSET RequestDisk 0.A"`, `"EVALSET RequestMemory 0 .A"`, false},
		{"a selection from a real", "transformbody_requestmemory", req + `0.0.A"`, req + `0.0 .A"`, true},
		{"a negated zero", "transformbody_requestmemory", req + ` + - - - -0 % x"`, req + ` + - - -0 % x"`, true},
		{"a negated zero at the front", "transformbody_requestmemory", req + ` -0 + x"`, req + `0 + x"`, true},
		{"a negated zero after an operator", "transformbody_requestmemory", req + ` ! -0 % x"`, req + ` !0 % x"`, true},
		{"a negated zero on the right", "transformbody_requestmemory", req + `0 %  -0 % x"`, req + `0 % 0 % x"`, true},
		{"a blank before a negative number", "transformbody_requestmemory", req + ` ! -1 % x"`, req + ` !-1 % x"`, true},
		{"another negative number", "transformbody_requestmemory", req + ` ! -1 % x"`, req + ` !-2 % x"`, false},
		{"another number of operators", "transformbody_requestmemory", req + ` ! ! -0"`, req + ` !0"`, false},
		{"a negated one", "transformbody_requestmemory", req + ` -1 + x"`, req + `1 + x"`, false},
		{"a negated zero and a respelled real", "transformbody_requestmemory", req + ` -0 + 1.0"`, req + `0 + 1.000000000000000E+00"`, false},
		{"a real spelled differently", "transformbody_requestmemory", req + `1.0"`, req + `1.000000000000000E+00"`, false},
		{"a statement missing", "transformbody_requestmemory", `"EVALSET RequestMemory 0.A"`, req + `0 .A"`, false},
		{"another attribute", "args", `"EVALSET RequestMemory 0.A"`, `"EVALSET RequestMemory 0 .A"`, false},
		{"not a string", "transformbody_requestmemory", `0.A`, `0 .A`, false},
	}
	for _, tc := range cases {
		if got := sameTransformBody(tc.attr, tc.cpp, tc.goVal); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
