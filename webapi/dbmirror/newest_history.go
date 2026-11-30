package dbmirror

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// HistoryTable is the mirror's completed-job archive.
const HistoryTable = "history"

// HistoryReader is the part of a dbrpc client a mirror history read uses.
type HistoryReader interface {
	QueryRawProject(ctx context.Context, table, constraint string, attrs []string, limit int) ([]string, error)
	TopK(ctx context.Context, table, constraint string, attrs []string, orderAttr string, desc bool, k int) ([]string, error)
}

// ReadNewestHistory reads the newest limit records matching constraint from the
// mirror's history archive, newest first, as the schedd's backwards scan would
// return them. more reports that further records matched. A decision with Use
// false means the mirror cannot answer faithfully and the schedd should; a
// served decision with a Note replaces the routing note in the provenance.
//
// A bounded probe (limit+1 rows) comes first. When it holds the whole match set,
// that set is ordered here. When it does not, the rows it holds are an arbitrary
// subset rather than the newest, so the mirror is asked again with server-side
// ordering (TopK on HistoryOrderAttr) -- see HistoryNewestDecision.
func ReadNewestHistory(ctx context.Context, dbc HistoryReader, constraint string, projection []string, limit int) ([]*classad.ClassAd, bool, Decision) {
	// Order by the same key in both branches. A projection that leaves the
	// order key out still needs it fetched to sort on; it is removed again
	// before the records go back.
	attrs, addedOrderAttr := withHistoryOrderAttr(projection)
	// A window on QDate or another job time is restated on the order key,
	// which the archive can prune on.
	constraint = WithHistoryFloor(constraint)

	rows, err := dbc.QueryRawProject(ctx, HistoryTable, constraint, attrs, limit+1)
	if err != nil {
		return nil, false, decline(ReasonQueryFailed, err.Error()) // query failed -> schedd
	}
	if len(rows) <= limit {
		records, d := parseMirrorRows(rows)
		if !d.Use {
			return nil, false, d
		}
		sortNewestFirst(records)
		dropHistoryOrderAttr(records, addedOrderAttr)
		return records, false, d
	}

	if len(attrs) == 0 {
		return readNewestWholeHistory(ctx, dbc, constraint, limit)
	}
	top, err := dbc.TopK(ctx, HistoryTable, constraint, attrs, HistoryOrderAttr, true, limit+1)
	if d := HistoryNewestDecision(err, len(top), limit); !d.Use {
		return nil, false, d
	}
	records, pd := parseMirrorRows(top[:limit])
	if !pd.Use {
		return nil, false, pd
	}
	// TopK returns its rows best first, so they are not re-sorted.
	dropHistoryOrderAttr(records, addedOrderAttr)
	return records, true, HistoryNewestDecision(nil, len(top), limit)
}

// readNewestWholeHistory is ReadNewestHistory's oversized branch for a caller
// that asked for every attribute. TopK returns only the attributes it is asked
// for, so it cannot carry whole ads; instead it finds the order-key value of the
// limit-th newest match, and the whole ads at or above that value are fetched in
// two bounded reads: everything strictly newer (fewer than limit rows), then as
// many rows tied at the boundary as are still needed.
func readNewestWholeHistory(ctx context.Context, dbc HistoryReader, constraint string, limit int) ([]*classad.ClassAd, bool, Decision) {
	key := HistoryOrderAttr
	top, err := dbc.TopK(ctx, HistoryTable, constraint, []string{key}, key, true, limit+1)
	if d := HistoryNewestDecision(err, len(top), limit); !d.Use {
		return nil, false, d
	}
	boundaryAd, perr := classad.ParseOld(top[limit-1])
	if perr != nil {
		return nil, false, decline(ReasonBadRow, perr.Error())
	}
	boundary, ok := boundaryAd.EvaluateAttrInt(key)
	if !ok {
		return nil, false, decline(ReasonBadRow, fmt.Sprintf("an ordered row carries no integer %s", key))
	}

	newerRows, err := dbc.QueryRawProject(ctx, HistoryTable,
		fmt.Sprintf("(%s) && %s > %d", constraint, key, boundary), nil, limit+1)
	if err != nil {
		return nil, false, decline(ReasonQueryFailed, err.Error())
	}
	if len(newerRows) > limit {
		// Records arrived between the two reads and outnumber the page;
		// which of them are newest is no longer known from this read.
		return nil, false, decline(ReasonOversized,
			fmt.Sprintf("more than %d matches arrived while the mirror was being read; the schedd's backwards scan picks the newest", limit))
	}
	rows := newerRows
	if need := limit - len(newerRows); need > 0 {
		tied, err := dbc.QueryRawProject(ctx, HistoryTable,
			fmt.Sprintf("(%s) && %s == %d", constraint, key, boundary), nil, need)
		if err != nil {
			return nil, false, decline(ReasonQueryFailed, err.Error())
		}
		rows = append(rows, tied...)
	}
	records, d := parseMirrorRows(rows)
	if !d.Use {
		return nil, false, d
	}
	sortNewestFirst(records)
	return records, true, HistoryNewestDecision(nil, len(top), limit)
}

// withHistoryOrderAttr returns the attributes to fetch for projection so the
// order key is among them, and whether it had to be added. A nil projection
// (every attribute) already includes it.
func withHistoryOrderAttr(projection []string) ([]string, bool) {
	if len(projection) == 0 {
		return nil, false
	}
	for _, a := range projection {
		if strings.EqualFold(a, HistoryOrderAttr) {
			return projection, false
		}
	}
	return append(slices.Clip(projection), HistoryOrderAttr), true
}

// parseMirrorRows parses old-ClassAd rows. A row that will not parse declines
// the whole read rather than dropping a record.
func parseMirrorRows(rows []string) ([]*classad.ClassAd, Decision) {
	records := make([]*classad.ClassAd, 0, len(rows))
	for _, r := range rows {
		ad, perr := classad.ParseOld(r)
		if perr != nil {
			return nil, decline(ReasonBadRow, perr.Error())
		}
		records = append(records, ad)
	}
	return records, serve("")
}

// dropHistoryOrderAttr removes the order key from records that fetched it only
// to be ordered by it, so the caller gets the projection it asked for.
func dropHistoryOrderAttr(records []*classad.ClassAd, added bool) {
	if !added {
		return
	}
	for _, ad := range records {
		ad.Delete(HistoryOrderAttr)
	}
}

// sortNewestFirst orders history records most recent first, the order of the
// schedd's backwards scan (opts.Backwards, the default).
func sortNewestFirst(records []*classad.ClassAd) {
	sort.SliceStable(records, func(i, j int) bool {
		return RecencyKey(records[i]) > RecencyKey(records[j])
	})
}
