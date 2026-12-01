package htcondor

import (
	"context"
	"errors"
	"testing"
)

// A read through a nil *Schedd -- a caller that holds none -- is an
// error, not a panic.
func TestReadsThroughANilScheddError(t *testing.T) {
	var s *Schedd
	ctx := context.Background()
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrNoSchedd) {
			t.Errorf("%s: err = %v, want ErrNoSchedd", name, err)
		}
	}
	_, err := s.Query(ctx, "true", nil)
	check("Query", err)
	_, _, err = s.QueryWithOptions(ctx, "true", nil)
	check("QueryWithOptions", err)
	_, err = s.QueryStream(ctx, "true", nil, nil)
	check("QueryStream", err)
	_, err = s.QueryHistory(ctx, "true", nil)
	check("QueryHistory", err)
	_, err = s.QueryHistoryWithOptions(ctx, "true", &HistoryQueryOptions{})
	check("QueryHistoryWithOptions", err)
	_, err = s.QueryHistoryStream(ctx, "true", &HistoryQueryOptions{}, nil)
	check("QueryHistoryStream", err)
	_, err = s.AggregateJobs(ctx, "true", nil, nil)
	check("AggregateJobs", err)
}
