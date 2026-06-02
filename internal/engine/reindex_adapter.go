package engine

import (
	"github.com/sivakumar455/memcp/internal/embedding"
	"github.com/sivakumar455/memcp/internal/memory"
)

// reindexAdapter wraps *memory.Store to satisfy embedding.ReindexStore.
type reindexAdapter struct {
	store *memory.Store
}

func newReindexAdapter(s *memory.Store) *reindexAdapter {
	return &reindexAdapter{store: s}
}

func (a *reindexAdapter) GetMeta(key string) string {
	return a.store.GetMeta(key)
}

func (a *reindexAdapter) SetMeta(key, value string) error {
	return a.store.SetMeta(key, value)
}

func (a *reindexAdapter) FindingsForReindex(onlyNulls bool) ([]embedding.ReindexFinding, error) {
	findings, err := a.store.FindingsForReindex(onlyNulls)
	if err != nil {
		return nil, err
	}
	result := make([]embedding.ReindexFinding, len(findings))
	for i, f := range findings {
		result[i] = embedding.ReindexFinding{
			ID:      f.ID,
			Key:     f.Key,
			Content: f.Content,
		}
	}
	return result, nil
}

func (a *reindexAdapter) UpdateFindingEmbedding(id string, emb []float32) error {
	return a.store.UpdateFindingEmbedding(id, emb)
}
