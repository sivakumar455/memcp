package embedding

import "errors"

var (
	// ErrOllamaNotAvailable indicates Ollama binary was not found and could not be downloaded.
	ErrOllamaNotAvailable = errors.New("ollama is not available")

	// ErrOllamaTimeout indicates Ollama failed to start or respond within the expected time.
	ErrOllamaTimeout = errors.New("ollama timed out")

	// ErrModelNotFound indicates the requested embedding model is not available in Ollama.
	ErrModelNotFound = errors.New("embedding model not found")

	// ErrDownloadFailed indicates the Ollama binary download failed.
	ErrDownloadFailed = errors.New("ollama download failed")

	// ErrUnsupportedPlatform indicates the current OS/arch is not supported for auto-download.
	ErrUnsupportedPlatform = errors.New("unsupported platform for ollama auto-download")
)
