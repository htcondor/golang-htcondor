package htcondor

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/htcondor/golang-htcondor/config"
)

// simpleIterator implements SubmitIterator for simple queue statements
type simpleIterator struct {
	count   int
	current int
}

func newSimpleIterator(count int) *simpleIterator {
	if count <= 0 {
		count = 1
	}
	return &simpleIterator{count: count}
}

func (s *simpleIterator) Next() bool {
	if s.current < s.count {
		s.current++
		return true
	}
	return false
}

// Values: a bare "queue N" iterates STEPS of a single item, not items.
//
// condor_submit derives both numbers from one counter --
// item_index = iter_index / step_size and step = iter_index % step_size,
// where step_size is the N of "queue N" (SubmitStepFromQArgs::next_impl).
// With no itemdata there is one item, so iter_index never reaches N and
// item_index stays 0 for every proc while step counts 0..N-1. Reporting
// the proc counter as ItemIndex instead made $(ItemIndex) and $(Row)
// count procs, which is what $(Process) is for.
func (s *simpleIterator) Values() map[string]string {
	return map[string]string{
		"ItemIndex": "0",
		"Step":      fmt.Sprintf("%d", s.current-1),
	}
}

func (s *simpleIterator) Count() int {
	return s.count
}

// listIterator implements SubmitIterator for "queue in (list)" statements
type listIterator struct {
	varNames []string
	items    []string
	count    int
	current  int
	itemIdx  int
	started  bool

	// live holds the loop variables' current values. It is updated in
	// place as rows are consumed rather than rebuilt per row, because a
	// row that supplies no value for a variable leaves that variable
	// alone -- see splitItemColumns.
	live map[string]string
	// liveIdx is the item index live reflects, so asking for the same
	// row's values twice does not advance anything.
	liveIdx int
}

func newListIterator(varNames []string, items []string, count int) *listIterator {
	if count <= 0 {
		count = 1
	}
	if len(varNames) == 0 {
		varNames = []string{"ITEM"}
	}
	live := make(map[string]string, len(varNames))
	for _, name := range varNames {
		live[name] = ""
	}
	return &listIterator{
		varNames: varNames,
		items:    items,
		count:    count,
		itemIdx:  -1, // Start at -1 so first Next() moves to 0
		current:  -1,
		live:     live,
		liveIdx:  -1,
	}
}

func (l *listIterator) Next() bool {
	// For "queue N var in (items)", we queue N jobs per item
	if !l.started {
		l.started = true
		l.current = 0
		l.itemIdx = 0
		return l.itemIdx < len(l.items)
	}

	l.current++
	if l.current >= l.count {
		l.current = 0
		l.itemIdx++
	}

	return l.itemIdx < len(l.items)
}

func (l *listIterator) Values() map[string]string {
	if l.itemIdx >= len(l.items) {
		return map[string]string{}
	}

	values := map[string]string{
		"ItemIndex": fmt.Sprintf("%d", l.itemIdx),
		"Step":      fmt.Sprintf("%d", l.current),
	}

	// Set the variable(s) to the current item.
	if l.liveIdx != l.itemIdx {
		for i, col := range splitItemColumns(l.items[l.itemIdx], len(l.varNames)) {
			l.live[l.varNames[i]] = col
		}
		l.liveIdx = l.itemIdx
	}
	for name, v := range l.live {
		values[name] = v
	}

	return values
}

// UnitSeparator is ASCII US (0x1F), HTCondor's field separator for
// itemdata rows.
//
// A row containing one is split on US ALONE -- whitespace and commas
// stop being separators for that row -- which makes it the only way a
// loop variable's value can hold a space or a comma. condor_submit
// relies on this itself: it rejoins every multi-column row with US
// before sending itemdata to the schedd, so US on the wire is the
// normal case rather than an exotic one.
const UnitSeparator = "\x1f"

// splitItemColumns splits one item into the values of numCols loop variables,
// matching HTCondor's own split.
//
// Commas and whitespace are both column separators, the last variable takes
// everything that is left rather than just the next field, and a row with
// fewer fields than variables pads the rest with empty strings. An item that
// is empty once trimmed yields NO columns at all, which is how HTCondor
// leaves every loop variable holding the previous row's value: see the note
// on SubmitStepFromQArgs::select_rowdata.
//
// Unless the row contains a US, in which case US is the only separator.
// SubmitForeachArgs::split_item does this at
// src/condor_utils/submit_utils.cpp:9349 ("autodetected US separator"),
// turning off whitespace splitting for that row while still trimming
// whitespace from each field's edges. The schedd keeps an independent
// copy of the same rule for materialization, in
// JobFactory::LoadRowData. This parser used to treat US as ordinary
// text, so `a b<US>c` gave "a"/"b c" here and "a b"/"c" in HTCondor.
func splitItemColumns(item string, numCols int) []string {
	const (
		commaSeps = ", \t"
		tokenWS   = " \t"
		// maxColumns is HTCondor's cutoff for padding: at or above it, a
		// row splits only where there are separators instead of being
		// padded out to numCols.
		maxColumns = 1000
	)

	item = strings.TrimSuffix(item, "\n")
	item = strings.TrimSuffix(item, "\r")

	// Autodetected before the trim, as HTCondor does it, though no trim
	// could remove a US byte anyway.
	tokenSeps := commaSeps
	if strings.Contains(item, UnitSeparator) {
		tokenSeps = UnitSeparator
	}

	item = strings.Trim(item, tokenWS)
	if item == "" {
		return nil
	}

	values := make([]string, 0, numCols)
	values = append(values, item)
	for len(values) < numCols {
		prev := values[len(values)-1]
		end := strings.IndexAny(prev, tokenSeps)
		if end < 0 {
			if numCols >= maxColumns {
				break
			}
			values = append(values, "")
			continue
		}
		values[len(values)-1] = strings.TrimRight(prev[:end], tokenWS)
		values = append(values, strings.TrimLeft(prev[end+1:], tokenWS))
	}
	return values
}

// queueTotal is rows * repeats, saturated at math.MaxInt instead of
// wrapping.
//
// Both factors come from the submit file -- the rows from its item list,
// the repeats from the N of `queue N` -- so their product is a number the
// file chooses, and int multiplication wraps rather than saturating:
// `queue 4000000000000000000 in (a b c)` produced a count of about
// -6.4e18. A negative count is worse than a huge one, because every guard
// written as "more than the limit" lets it through, and it reaches make()
// as a negative capacity.
//
// Saturating keeps it a count that is too big, which the callers already
// have to handle.
func queueTotal(rows, repeats int) int {
	if rows <= 0 || repeats <= 0 {
		return 0
	}
	if rows > math.MaxInt/repeats {
		return math.MaxInt
	}
	return rows * repeats
}

func (l *listIterator) Count() int {
	return queueTotal(len(l.items), l.count)
}

// fileIterator implements SubmitIterator for "queue from file" statements
type fileIterator struct {
	varNames []string
	lines    []string
	count    int
	current  int
	lineIdx  int
	started  bool
}

func newFileIterator(varNames []string, filename string, count int) (*fileIterator, error) {
	if count <= 0 {
		count = 1
	}
	if len(varNames) == 0 {
		varNames = []string{"ITEM"}
	}

	// Read lines from file
	//nolint:gosec // G304: Queue file path comes from user submit description
	f, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to open queue file %q: %w", filename, err)
	}
	defer func() { _ = f.Close() }()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		// Skip empty lines and comments
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading queue file %q: %w", filename, err)
	}

	return &fileIterator{
		varNames: varNames,
		lines:    lines,
		count:    count,
		lineIdx:  -1, // Start at -1 so first Next() moves to 0
		current:  -1,
	}, nil
}

func (f *fileIterator) Next() bool {
	// For "queue N var from file", we queue N jobs per line
	if !f.started {
		f.started = true
		f.current = 0
		f.lineIdx = 0
		return f.lineIdx < len(f.lines)
	}

	f.current++
	if f.current >= f.count {
		f.current = 0
		f.lineIdx++
	}

	return f.lineIdx < len(f.lines)
}

func (f *fileIterator) Values() map[string]string {
	if f.lineIdx >= len(f.lines) {
		return map[string]string{}
	}

	values := map[string]string{
		"ItemIndex": fmt.Sprintf("%d", f.lineIdx),
		"Step":      fmt.Sprintf("%d", f.current),
		"Row":       fmt.Sprintf("%d", f.lineIdx),
	}

	// Parse line into variable values
	line := f.lines[f.lineIdx]

	// Cut into columns by the one splitter, which is a port of
	// SubmitForeachArgs::split_item.
	//
	// This had a splitter of its own -- the whole line for a single
	// variable, otherwise strings.Split on ',' when the line held a comma
	// and strings.Fields when it did not, one field per variable -- and it
	// disagreed with HTCondor on rows that are perfectly ordinary:
	//
	//   - commas and whitespace are separators in the SAME pass, so
	//     "a, b c" is three columns, not two;
	//   - the LAST variable takes everything left over, separators and
	//     all, rather than one field with the rest discarded;
	//   - an ASCII US byte in the row is autodetected as the separator and
	//     turns whitespace splitting off, which is how a row with spaces
	//     inside a value is written.
	//
	// The single-variable case went through the same divergence by a
	// different route: it is only right because one column means "the
	// whole trimmed row", which is what splitItemColumns returns anyway --
	// minus the trailing newline and surrounding whitespace this did not
	// remove.
	parts := splitItemColumns(line, len(f.varNames))
	for i, varName := range f.varNames {
		if i < len(parts) {
			values[varName] = parts[i]
		} else {
			values[varName] = ""
		}
	}

	return values
}

func (f *fileIterator) Count() int {
	return queueTotal(len(f.lines), f.count)
}

// matchingIterator implements SubmitIterator for "queue matching pattern" statements
type matchingIterator struct {
	varNames []string
	files    []string
	count    int
	current  int
	fileIdx  int
	started  bool
}

func newMatchingIterator(varNames []string, pattern string, count int) (*matchingIterator, error) {
	if count <= 0 {
		count = 1
	}
	if len(varNames) == 0 {
		varNames = []string{"ITEM"}
	}

	// Use glob to match files
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
	}

	// If no matches, that's ok - we just won't queue any jobs
	return &matchingIterator{
		varNames: varNames,
		files:    matches,
		count:    count,
		fileIdx:  -1, // Start at -1 so first Next() moves to 0
		current:  -1,
	}, nil
}

func (m *matchingIterator) Next() bool {
	// For "queue N matching pattern", we queue N jobs per matched file
	if !m.started {
		m.started = true
		m.current = 0
		m.fileIdx = 0
		return m.fileIdx < len(m.files)
	}

	m.current++
	if m.current >= m.count {
		m.current = 0
		m.fileIdx++
	}

	return m.fileIdx < len(m.files)
}

func (m *matchingIterator) Values() map[string]string {
	if m.fileIdx >= len(m.files) {
		return map[string]string{}
	}

	values := map[string]string{
		"ItemIndex": fmt.Sprintf("%d", m.fileIdx),
		"Step":      fmt.Sprintf("%d", m.current),
	}

	// Set variable to matched filename
	filename := m.files[m.fileIdx]
	if len(m.varNames) == 1 {
		values[m.varNames[0]] = filename
	} else {
		// For matching with multiple variables, just use the filename for the first
		values[m.varNames[0]] = filename
		for i := 1; i < len(m.varNames); i++ {
			values[m.varNames[i]] = ""
		}
	}

	return values
}

func (m *matchingIterator) Count() int {
	return queueTotal(len(m.files), m.count)
}

// queueFileAccess says which local paths a queue statement may read.
// An itemdata file or a `matching` glob reads the filesystem of
// whatever process is parsing, which is not the submitter when the
// submit file arrived over an API -- so the default is nothing.
//
// allowPaths exists for a caller that has a path it vouches for. It is
// empty in this package's own use: the inline `from ((rows))` pre-pass
// that used to fill it is gone, because condor_submit has no such form.
type queueFileAccess struct {
	allowAny   bool
	allowPaths []string
}

func (a queueFileAccess) permit(path string) error {
	if a.allowAny {
		return nil
	}
	for _, allowed := range a.allowPaths {
		if allowed == path {
			return nil
		}
	}
	return fmt.Errorf("queue statement may not read %q: this submit file is parsed without access to the local host; "+
		"use the inline form (queue vars from (rows)) or an explicit item list instead", path)
}

// expandQueueItems expands the macros in a queue statement's item list and
// cuts the result into items, which is the order condor_submit does it in.
//
// The queue line is ONE piece of text: SubmitHash::parse_q_args expands all of
// it and only then hands it to parse_queue_args, which looks for the list's
// parentheses and cuts it up. Expanding changes both. A macro holding `x y` is
// two items, a macro holding nothing is none, and `queue in $(L)` with
// `L = (a b)` is the items `a` and `b`.
//
// A `from` list is cut differently but expanded the same way: its one line is
// one row of columns, so the expanded text stays whole and the columns come
// out of it afterwards.
//
// The lines a list is continued onto are read by getline_trim after the queue
// line has been expanded, and nothing expands them, so their items iterate as
// the literal text they were written as.
//
// The parser had to decide whether the list continues before anything was
// expanded. When the expanded text says otherwise the statement is refused,
// as condor_submit does: the lines were either extra data after the statement
// or are missing from it.
func expandQueueItems(cfg *config.Config, stmt *config.QueueStatement) ([]string, error) {
	line, err := cfg.Expand(stmt.ItemsText)
	switch {
	case errors.Is(err, config.ErrMacroLoop):
		return nil, fmt.Errorf("queue item list %s cannot be expanded: %w", stmt.ItemsText, err)
	case err != nil:
		// A reference this parser may not evaluate, such as $ENV(), stays
		// as written and the rest is expanded.
		if line, _, err = cfg.SelectiveExpand(stmt.ItemsText, func(string) bool { return false }); err != nil {
			return nil, fmt.Errorf("queue item list %s cannot be expanded: %w", stmt.ItemsText, err)
		}
	}
	items, complete := config.ParseQueueItems(line, stmt.ItemsFrom)
	switch {
	case complete && !stmt.ItemsInline:
		return nil, fmt.Errorf("queue item list %s ends on the queue line once its macros are expanded, "+
			"so the lines after it are not part of the statement", stmt.ItemsText)
	case !complete && stmt.ItemsInline:
		return nil, fmt.Errorf("queue item list %s has no closing ')' once its macros are expanded", stmt.ItemsText)
	}
	return slices.Concat(items, stmt.ContinuedItems()), nil
}

// createIteratorFromQueue creates an appropriate iterator from a QueueStatement

func createIteratorFromQueue(qs *config.QueueStatement, access queueFileAccess) (SubmitIterator, error) {
	count := qs.Count
	if count == 0 {
		count = 1
	}

	// Determine which type of queue statement this is
	hasItems := len(qs.Items) > 0
	hasFile := qs.File != ""

	if !hasItems && !hasFile {
		// Simple: queue [N]. An item list that was written but is empty --
		// `queue x in ()` -- is this case too, and deliberately so:
		// SubmitStepFromQArgs::next_impl materializes the first iteration
		// even when no row can be selected, "pretend[ing] there is a
		// single empty item called Item", so condor_submit queues `count`
		// jobs with the loop variables unset rather than none.
		return newSimpleIterator(count), nil
	}

	if hasItems && !hasFile {
		// List form: queue [N] var1, var2 in (item1, item2, ...)
		return newListIterator(qs.VarNames, qs.Items, count), nil
	}

	if hasFile && !hasItems {
		if err := access.permit(qs.File); err != nil {
			return nil, err
		}

		// Which form it is comes from the statement, not from what the
		// pattern happens to look like. Testing File for glob
		// metacharacters meant `queue matching results` -- a pattern with
		// none -- was OPENED AND READ as an itemdata file: the job count
		// became the file's line count and the loop variable took the
		// file's contents instead of each matched name. Nothing failed;
		// the submission was simply about something else.
		if qs.Matching {
			// Matching form: queue [N] [var] matching pattern
			return newMatchingIterator(qs.VarNames, qs.File, count)
		}

		// From file form: queue [N] var1, var2 from filename
		return newFileIterator(qs.VarNames, qs.File, count)
	}

	return nil, fmt.Errorf("invalid queue statement: cannot determine iterator type")
}

// rawItemSource is implemented by the iterators that read a list of rows, so
// a late-materialization submission can send those rows to the schedd
// untouched rather than the loop-variable values they split into. The schedd
// does its own splitting when it materializes a proc.
type rawItemSource interface {
	rawItems() []string
}

func (l *listIterator) rawItems() []string     { return l.items }
func (f *fileIterator) rawItems() []string     { return f.lines }
func (m *matchingIterator) rawItems() []string { return m.files }
