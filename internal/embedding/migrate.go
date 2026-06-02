package embedding

import (
	"fmt"
	"log/slog"
)

const metaKeyEmbeddingProvider = "embedding_provider"

// ReindexStore abstracts the store operations needed for re-embedding.
// This avoids a circular import between embedding and memory packages.
type ReindexStore interface {
	GetMeta(key string) string
	SetMeta(key, value string) error
	FindingsForReindex(onlyNulls bool) ([]ReindexFinding, error)
	UpdateFindingEmbedding(id string, emb []float32) error
}

// ReindexFinding is a minimal finding representation for re-embedding.
type ReindexFinding struct {
	ID      string
	Key     string
	Content string
}

// Reindexer handles embedding migration when the provider changes.
type Reindexer struct {
	store    ReindexStore
	embedder Provider
	provider string
}

// NewReindexer creates a new reindexer for the given store and provider.
func NewReindexer(store ReindexStore, embedder Provider, providerName string) *Reindexer {
	return &Reindexer{
		store:    store,
		embedder: embedder,
		provider: providerName,
	}
}

// DetectAndReindex checks whether the embedding provider has changed since
// last startup and triggers background re-indexing if needed.
// It is safe to call from engine startup -- the actual work runs in a goroutine.
func (r *Reindexer) DetectAndReindex() {
	if r.embedder == nil || r.provider == "" {
		return
	}

	stored := r.store.GetMeta(metaKeyEmbeddingProvider)

	switch {
	case stored == "" && r.provider != "":
		slog.Info("vector search enabled for the first time, backfilling embeddings",
			"provider", r.provider)
		go r.reindex(true)

	case stored != "" && stored != r.provider:
		slog.Warn("embedding provider changed, re-indexing all findings",
			"old_provider", stored, "new_provider", r.provider)
		go r.reindex(false)

	default:
		slog.Debug("embedding provider unchanged", "provider", r.provider)
	}
}

// ReindexAll performs a synchronous re-embedding of findings.
// If onlyNulls is true, only findings without embeddings are processed.
// Returns the number of findings processed and any error.
func (r *Reindexer) ReindexAll(onlyNulls bool) (int, error) {
	return r.reindexSync(onlyNulls)
}

// DryRun returns the count of findings that would be re-embedded.
func (r *Reindexer) DryRun(onlyNulls bool) (int, error) {
	findings, err := r.store.FindingsForReindex(onlyNulls)
	if err != nil {
		return 0, fmt.Errorf("querying findings for reindex: %w", err)
	}
	return len(findings), nil
}

func (r *Reindexer) reindex(onlyNulls bool) {
	count, err := r.reindexSync(onlyNulls)
	if err != nil {
		slog.Error("background reindex failed", "error", err, "provider", r.provider)
		return
	}
	slog.Info("background reindex completed", "findings_processed", count, "provider", r.provider)
}

func (r *Reindexer) reindexSync(onlyNulls bool) (int, error) {
	findings, err := r.store.FindingsForReindex(onlyNulls)
	if err != nil {
		return 0, fmt.Errorf("querying findings for reindex: %w", err)
	}

	if len(findings) == 0 {
		slog.Info("no findings to reindex")
		if err := r.store.SetMeta(metaKeyEmbeddingProvider, r.provider); err != nil {
			slog.Warn("failed to update provider metadata", "error", err)
		}
		return 0, nil
	}

	slog.Info("starting embedding reindex", "total_findings", len(findings), "only_nulls", onlyNulls)

	processed := 0
	errCount := 0
	batchSize := 100

	for i, f := range findings {
		emb, err := r.embedder.Generate(f.Content)
		if err != nil {
			errCount++
			slog.Debug("failed to generate embedding for finding",
				"key", f.Key, "error", err)
			continue
		}

		if err := r.store.UpdateFindingEmbedding(f.ID, emb); err != nil {
			errCount++
			slog.Debug("failed to update finding embedding",
				"key", f.Key, "error", err)
			continue
		}

		processed++

		if (i+1)%batchSize == 0 {
			slog.Info("reindex progress",
				"processed", processed, "errors", errCount,
				"total", len(findings), "pct", (i+1)*100/len(findings))
		}
	}

	if errCount > 0 {
		slog.Warn("reindex completed with errors",
			"processed", processed, "errors", errCount, "total", len(findings))
	}

	if processed > 0 || errCount == 0 {
		if err := r.store.SetMeta(metaKeyEmbeddingProvider, r.provider); err != nil {
			slog.Warn("failed to update provider metadata", "error", err)
		}
	} else {
		slog.Warn("skipping provider metadata update because all embeddings failed, will retry on next startup")
	}

	return processed, nil
}
