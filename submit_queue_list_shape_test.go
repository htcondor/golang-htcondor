package htcondor

import (
	"errors"
	"slices"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
)

// condor_submit expands the queue line before it looks for the parentheses of
// the item list. Every case was checked against HTCondor 26.3.1.
func TestQueueListShapeComesFromExpandedText(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want []string
	}{
		{"L = (a b)\nqueue B in $(L)\n", []string{"a", "b"}},
		{"L = a b\nqueue B in $(L)\n", []string{"a", "b"}},
		{"queue B in (a b)$(none)\n", []string{"a", "b"}},
		{"E = c)\nqueue B in (a b $(E)\n", []string{"a", "b", "c"}},
		{"queue B from (a)$(none)\n", []string{"a"}},
		{"queue B in ((a b)$(none)\nc\n)\n", []string{"a", "b", "c"}},
		{"queue B in ($(none)\nc\n)\n", []string{"c"}},
		{"X = a b\nqueue B in ($(X)\nc\n)\n", []string{"a", "b", "c"}},
		{"X = a b\nqueue B from ($(X)\nc\n)\n", []string{"a b", "c"}},
		{"queue B in (0 $($()))\n", []string{"0"}},
		{"queue B in (0 $(x$()) 1)\n", []string{"0", "1"}},
	} {
		got, err := queuedArgs(t, "arguments = $(B)\n"+tc.src)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%q: got %q, %v; want %q", tc.src, got, err, tc.want)
		}
	}
	for _, src := range []string{
		// The list is complete on the queue line, so the rest is extra data.
		"queue B in ()$(none)\n)\n",
		"queue B in (a)$(none)\nb\n)\n",
		"queue B from (00)$(none)\n)\n",
		"E = c)\nqueue B in (a b $(E)\nd\n)\n",
		// The list is not complete, and there is no more of it.
		"L = (a b\nqueue B in $(L)\n",
		"queue B in (a b) $(none)\n",
	} {
		if got, err := queuedArgs(t, "arguments = $(B)\n"+src); err == nil {
			t.Errorf("%q: got %q, want an error", src, got)
		}
	}
	src := "foo = $(bar)\nbar = $(foo)\nqueue B in (0 $(foo))\n"
	if got, err := queuedArgs(t, src); !errors.Is(err, config.ErrMacroLoop) {
		t.Errorf("%q: got %q, %v; want ErrMacroLoop", src, got, err)
	}
}
