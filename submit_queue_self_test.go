package htcondor

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
)

func queuedArgs(t *testing.T, src string) ([]string, error) {
	t.Helper()
	sf, err := ParseSubmitFile(strings.NewReader("executable = /bin/sleep\n" + src))
	if err != nil {
		return nil, err
	}
	result, err := sf.Submit(1)
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, len(result.ProcAds))
	for _, ad := range result.ProcAds {
		v, _ := ad.EvaluateAttrString("Args")
		args = append(args, v)
	}
	return args, nil
}

// A second "queue" on a queue line is a loop variable's name.
func TestQueueVariableNamedQueue(t *testing.T) {
	for _, tc := range []struct {
		queue string
		want  []string
	}{
		{"queue queue in 0 00\n", []string{"0", "00"}},
		{"queue queue in (a b)\n", []string{"a", "b"}},
		{"queue 2 Queue in (a b)\n", []string{"a", "a", "b", "b"}},
		{"queue x, queue in (a b)\n", []string{"", ""}},
		{"queue queue from (\na\nb\n)\n", []string{"a", "b"}},
	} {
		got, err := queuedArgs(t, "arguments = $(queue)\n"+tc.queue)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%q: got %q, %v; want %q", tc.queue, got, err, tc.want)
		}
	}
	for _, queue := range []string{"queue queue\n", "queue queue 2\n"} {
		if got, err := queuedArgs(t, queue); err == nil {
			t.Errorf("%q: got %d jobs, want an error", queue, len(got))
		}
	}
}

// A row that names its own variable used to pick up the previous row's value.
func TestQueueRowNamingItsOwnVariable(t *testing.T) {
	for _, src := range []string{
		"arguments = $(B)\nqueue B in (\n0 $(B)0\n)\n",
		"arguments = $(B)\nqueue B in (\n$(b)0\n)\n",
		"arguments = $(B)\nB = q\nqueue B in (\n0 $(B)0\n)\n",
		"arguments = $(Item)\nqueue in (\n0 0$(Item)\n)\n",
		"arguments = $(A)\nqueue A, B from (\n0 1\n$(B) $(A)\n)\n",
		"arguments = 1\n+X = $(B)\nqueue B in (\n0 $(B)0\n)\n",
		"arguments = $(foo)\nfoo = $(bar)\nbar = $(foo)\nqueue\n",
	} {
		if got, err := queuedArgs(t, src); !errors.Is(err, config.ErrMacroLoop) {
			t.Errorf("%q: got %q, %v; want ErrMacroLoop", src, got, err)
		}
	}
	for _, tc := range []struct {
		src  string
		want []string
	}{
		// Nothing in the job uses the variable.
		{"arguments = 1\nqueue B in (\n0 $(B)0\n)\n", []string{"1", "1"}},
		// The other column's variable has a value.
		{"arguments = $(A)\nqueue A, B from (\n0 1\n$(B)2 3\n)\n", []string{"0", "32"}},
		// On the queue line itself the reference is expanded before the
		// variable is bound.
		{"arguments = $(B)\nqueue B in (0 $(B)1)\n", []string{"0", "1"}},
	} {
		if got, err := queuedArgs(t, tc.src); err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%q: got %q, %v; want %q", tc.src, got, err, tc.want)
		}
	}
}
