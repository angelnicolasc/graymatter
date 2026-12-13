package memory

import (
	"context"
	"encoding/json"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// EmbeddingCoverage is how many live content facts could carry a vector and
// how many do, as stored in gray.db.
type EmbeddingCoverage struct {
	EligibleFacts   int `json:"eligible_facts"`
	FactsWithVector int `json:"facts_with_vector"`
}

// InspectHealthCoverage is InspectHealth with Coverage filled. It reads every
// fact row, so doctor --embeddings asks for it and the TUI does not.
func (s *Store) InspectHealthCoverage(ctx context.Context) (InspectionHealth, error) {
	out, err := s.InspectHealth(ctx)
	if err != nil {
		return out, err
	}
	coverage, err := s.embeddingCoverage(ctx)
	if err != nil {
		return InspectionHealth{}, err
	}
	out.Coverage = &coverage
	return out, nil
}

// embeddingCoverage counts what CountEmbeddings counts without decoding the
// vectors of migrated rows: a row whose mark matches has a binary entry
// exactly when it carries a vector. Rows the index leaves out (undecodable or
// stored under another identity) are not counted.
func (s *Store) embeddingCoverage(ctx context.Context) (EmbeddingCoverage, error) {
	var c EmbeddingCoverage
	err := s.db.View(func(tx *bolt.Tx) error {
		return forEachFactRow(tx, func(ns, id, raw []byte, vec, mark *bolt.Bucket) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var m []byte
			if mark != nil {
				m = mark.Get(id)
			}
			marked := factRowMarkMatches(m, raw)
			if marked && factRowMarkStatus(m) != 0 {
				return nil
			}
			f, err := unmarshalFactLite(raw)
			if err != nil || f.ID != string(id) || f.AgentID != string(ns) {
				return nil
			}
			if !f.Embeddable() || f.IsSuperseded() || strings.TrimSpace(f.Text) == "" {
				return nil
			}
			c.EligibleFacts++
			if marked {
				if vec != nil && vec.Get(id) != nil {
					c.FactsWithVector++
				}
				return nil
			}
			var full Fact
			if json.Unmarshal(raw, &full) == nil && len(full.Embedding) > 0 {
				c.FactsWithVector++
			}
			return nil
		})
	})
	return c, err
}
