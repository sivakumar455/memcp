package embedding

import (
	"fmt"
	"log/slog"

	"github.com/sivakumar455/memcp/internal/config"
)

// Provider defines the interface for converting text into vector embeddings.
type Provider interface {
	Generate(text string) ([]float32, error)
	Close() error
}

// NewProvider creates a new embedding provider based on the configuration.
// If the configured provider (e.g. ollama) fails to initialize, it automatically
// falls back to the built-in TF-IDF provider so vector search is never silently lost.
func NewProvider(cfg config.VectorSearchConfig) (Provider, error) {
	if !cfg.Enabled {
		return nil, nil
	}

	switch cfg.Provider {
	case "builtin", "":
		slog.Info("initializing built-in TF-IDF embedding provider", "dimensions", cfg.Dimensions)
		return NewBuiltinProvider(cfg.Dimensions)
	case "ollama":
		slog.Info("initializing ollama embedding provider",
			"url", cfg.OllamaURL, "model", cfg.ModelName, "auto_download", cfg.AutoDownload)
		p, err := NewOllamaProvider(cfg.OllamaURL, cfg.ModelName, cfg.AutoDownload)
		if err != nil {
			slog.Warn("ollama provider failed, falling back to built-in TF-IDF",
				"error", err, "dimensions", cfg.Dimensions)
			return NewBuiltinProvider(cfg.Dimensions)
		}
		return p, nil
	default:
		return nil, fmt.Errorf("unsupported embedding provider: %q (supported: builtin, ollama)", cfg.Provider)
	}
}

// ProviderName returns the canonical name for a provider config.
func ProviderName(cfg config.VectorSearchConfig) string {
	if !cfg.Enabled {
		return ""
	}
	if cfg.Provider == "" {
		return "builtin"
	}
	return cfg.Provider
}
