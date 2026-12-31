package htcondor

import (
	"strings"
	"testing"
)

// A backslash that ends the line inside a `+Attr` name joins the next line on.
func TestAttributeNameContinues(t *testing.T) {
	for _, tc := range []struct{ line, attr string }{
		{"+a\\\n=1", "a"},
		{"+a\\  \n  b=1", "ab"},
		{"+a\\\r\n=1\r", "a"},
		{"+a\\\n#c=\n1", ""}, // the line is "+a=", and "1" has no operator
		{"+a\\\n#c\\\n=1", "a"},
		{"+a\\\n\\\n=1", "a"},
		{"+a\\b=1", "a\\b"},
		{"+a\\ =1", "a\\"},
	} {
		sf, err := ParseSubmitFile(strings.NewReader("executable = /bin/true\n" + tc.line + "\nqueue\n"))
		if tc.attr == "" {
			if err == nil {
				t.Errorf("%q: accepted, want a parse error", tc.line)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.line, err)
			continue
		}
		ad, err := sf.MakeJobAd(JobID{Cluster: 1}, nil)
		if err != nil {
			t.Errorf("%q: %v", tc.line, err)
			continue
		}
		if n, ok := ad.EvaluateAttrInt(tc.attr); !ok || n != 1 {
			t.Errorf("%q: no attribute %q = 1 in %v", tc.line, tc.attr, ad.GetAttributes())
		}
	}
}

// `.Capability` names the GPU's own property, so no bound is added for it.
func TestRequireGPUsAbsoluteReference(t *testing.T) {
	for _, tc := range []struct {
		expr  string
		bound bool
	}{
		{".Capability > 5", false},
		{"MY.Capability > 5", false},
		{"[ a = .Capability ].a > 5", false},
		{"[ a = MY.Capability ].a > 5", true},
		{"[ b = .Capability ].a > 5", true},
		{"{ [ b = .Capability ] }[0].b > 5", false},
		{".Other > 5", true},
		// A selection from a number stops the search for references.
		{"Capability.x", true},
		{".Capability.x + Capability", true},
		{"TARGET.x.y + Capability", false},
	} {
		ad := adFor(t, "executable = /bin/true\nrequest_gpus = 1\nrequire_gpus = "+tc.expr+
			"\ngpus_minimum_capability = 7.5\nqueue\n")
		if got := strings.Contains(ad["RequireGPUs"], "GPUsMinCapability"); got != tc.bound {
			t.Errorf("require_gpus = %s gave %s, want a bound added: %v", tc.expr, ad["RequireGPUs"], tc.bound)
		}
	}
}

// An ec2_parameter_* command with an empty value is still a parameter.
func TestEC2ParameterWithEmptyValue(t *testing.T) {
	ad := adFor(t, "universe = grid\ngrid_resource = ec2 https://ec2.example.com/\nexecutable = myjob\n"+
		"ec2_access_key_id = FROM INSTANCE\nec2_ami_id = ami-dead\n"+
		"X = 1\nec2_parameter_Alpha =\nec2_parameter_Beta = $(X)\nqueue\n")
	for attr, want := range map[string]string{
		"EC2Param_Alpha": `""`,
		"EC2Param_Beta":  `"1"`,
		"EC2ParamNames":  `"Alpha, Beta"`,
	} {
		if got := ad[attr]; !strings.EqualFold(got, want) {
			t.Errorf("%s = %s, want %s", attr, got, want)
		}
	}
}
