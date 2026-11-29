package issues

import (
	"runtime"
	"sync"
)

// Section is one kind's records filed into a Clusterer, ready to render
// at any granularity.
//
// Filing is the expensive half of an answer -- masking every message --
// and it does not depend on the granularity. A collected set is cached
// and served to every viewer in its scope, and moving the slider asks for
// it again, so the filing is done once per set (Set.Section) and only the
// rendering runs per request.
type Section struct {
	// Total is the number of records of this kind, and Users the number
	// of distinct owners among them.
	Total, Users int
	c            *Clusterer
}

// Clusters renders the section. It does not modify the section, so
// concurrent callers may share one.
func (s *Section) Clusters(opts RenderOptions) []Cluster {
	return s.c.Clusters(opts)
}

// Section returns kind's records, filed. It is nil when the set has no
// records of that kind.
//
// Every kind is filed on the first call and shared by every later one,
// so the set's Records must not change after it.
func (s *Set) Section(kind string) *Section {
	s.sectionsOnce.Do(s.fileSections)
	return s.sections[kind]
}

// fileSections files every record into its kind's Clusterer, in the
// order the records were collected.
func (s *Set) fileSections() {
	tokens := maskAll(s.Records)
	s.sections = map[string]*Section{}
	users := map[string]map[string]bool{}
	for i, rec := range s.Records {
		sec := s.sections[rec.Kind]
		if sec == nil {
			sec = &Section{c: NewClusterer()}
			s.sections[rec.Kind] = sec
			users[rec.Kind] = map[string]bool{}
		}
		sec.c.addTokens(rec, tokens[i])
		sec.Total++
		if rec.Owner != "" {
			users[rec.Kind][rec.Owner] = true
		}
	}
	for kind, sec := range s.sections {
		sec.Users = len(users[kind])
	}
}

// maskChunk is the fewest records worth a goroutine of their own.
const maskChunk = 512

// maskAll is MaskedTokens of every record's message, computed in
// parallel. Masking is a pure function of the message and nearly all of
// the cost of filing (4.3 of 4.75 us a record in BenchmarkParse), so it
// spreads across cores; filing them into the tree stays sequential and
// in order, which keeps the clusters exactly what Add one at a time
// would produce.
func maskAll(recs []Record) [][]string {
	out := make([][]string, len(recs))
	workers := min(runtime.GOMAXPROCS(0), (len(recs)+maskChunk-1)/maskChunk)
	if workers <= 1 {
		for i := range recs {
			out[i] = MaskedTokens(recs[i].Message)
		}
		return out
	}
	per := (len(recs) + workers - 1) / workers
	var wg sync.WaitGroup
	for lo := 0; lo < len(recs); lo += per {
		hi := min(lo+per, len(recs))
		wg.Go(func() {
			for i := lo; i < hi; i++ {
				out[i] = MaskedTokens(recs[i].Message)
			}
		})
	}
	wg.Wait()
	return out
}
