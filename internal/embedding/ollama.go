package embedding

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// OllamaProvider generates embeddings via a local Ollama instance.
// If auto-download is enabled and the ollama binary is not found,
// it downloads the binary to ~/.memcp/bin/ transparently.
type OllamaProvider struct {
	url        string
	modelName  string
	binaryPath string
	cmd        *exec.Cmd
}

type ollamaEmbeddingRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
}

type ollamaEmbeddingResponse struct {
	Embedding []float32 `json:"embedding"`
}

// NewOllamaProvider creates a provider that uses Ollama for neural embeddings.
// If autoDownload is true, the ollama binary is downloaded automatically when not found.
func NewOllamaProvider(url, modelName string, autoDownload bool) (*OllamaProvider, error) {
	if url == "" {
		url = "http://localhost:11434"
	}
	if modelName == "" {
		modelName = "nomic-embed-text"
	}
	url = strings.TrimSuffix(url, "/")

	binaryPath, err := resolveOllamaBinary(autoDownload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOllamaNotAvailable, err)
	}

	p := &OllamaProvider{
		url:        url,
		modelName:  modelName,
		binaryPath: binaryPath,
	}

	if err := p.ensureRunning(); err != nil {
		return nil, err
	}

	if err := p.ensureModel(); err != nil {
		return nil, err
	}

	slog.Info("ollama embedding provider ready", "model", modelName, "url", url)
	return p, nil
}

func (p *OllamaProvider) Generate(text string) ([]float32, error) {
	reqBody := ollamaEmbeddingRequest{
		Model:  p.modelName,
		Prompt: text,
	}

	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshaling ollama request: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt*500) * time.Millisecond
			slog.Debug("retrying ollama request", "attempt", attempt+1, "wait", wait)
			time.Sleep(wait)
		}

		resp, err := http.Post(p.url+"/api/embeddings", "application/json", bytes.NewReader(b))
		if err != nil {
			lastErr = fmt.Errorf("ollama HTTP request failed (attempt %d): %w", attempt+1, err)
			continue
		}

		result, err := p.handleResponse(resp)
		if err != nil {
			lastErr = err
			if isRetryable(resp.StatusCode) {
				continue
			}
			return nil, err
		}
		return result, nil
	}

	return nil, fmt.Errorf("ollama request failed after 3 attempts: %w", lastErr)
}

func (p *OllamaProvider) handleResponse(resp *http.Response) ([]float32, error) {
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: model %q not available in ollama", ErrModelNotFound, p.modelName)
	}

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ollama returned status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var res ollamaEmbeddingResponse
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, fmt.Errorf("decoding ollama response: %w", err)
	}

	if len(res.Embedding) == 0 {
		return nil, fmt.Errorf("ollama returned empty embedding for model %q", p.modelName)
	}

	return res.Embedding, nil
}

func (p *OllamaProvider) Close() error {
	if p.cmd != nil && p.cmd.Process != nil {
		slog.Info("shutting down auto-managed ollama process")
		return p.cmd.Process.Kill()
	}
	return nil
}

func (p *OllamaProvider) ping() error {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(p.url + "/")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ollama returned status %d on health check", resp.StatusCode)
	}
	return nil
}

func (p *OllamaProvider) ensureRunning() error {
	if err := p.ping(); err == nil {
		slog.Debug("ollama already running", "url", p.url)
		return nil
	}

	slog.Info("ollama not detected, starting ollama serve", "binary", p.binaryPath)
	p.cmd = exec.Command(p.binaryPath, "serve")
	p.cmd.Stdout = io.Discard
	p.cmd.Stderr = io.Discard
	if err := p.cmd.Start(); err != nil {
		return fmt.Errorf("%w: failed to start ollama serve: %v", ErrOllamaNotAvailable, err)
	}

	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)
		if err := p.ping(); err == nil {
			slog.Info("ollama started successfully")
			return nil
		}
	}

	p.Close()
	return fmt.Errorf("%w: ollama did not respond within 10 seconds", ErrOllamaTimeout)
}

func (p *OllamaProvider) ensureModel() error {
	slog.Info("ensuring embedding model is available", "model", p.modelName)

	pullCmd := exec.Command(p.binaryPath, "pull", p.modelName)
	pullCmd.Stdout = io.Discard
	pullCmd.Stderr = io.Discard
	if err := pullCmd.Run(); err != nil {
		slog.Warn("model pull returned error, will retry readiness check",
			"model", p.modelName, "error", err)
	}

	maxAttempts := 6
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		_, err := p.Generate("test")
		if err == nil {
			if attempt > 1 {
				slog.Info("model became ready after retry", "model", p.modelName, "attempt", attempt)
			}
			return nil
		}

		if attempt == maxAttempts {
			return fmt.Errorf("model %q is not usable after %d attempts: %w", p.modelName, maxAttempts, err)
		}

		wait := time.Duration(attempt*2) * time.Second
		slog.Info("model not ready yet, retrying",
			"model", p.modelName, "attempt", attempt, "next_retry_in", wait)
		time.Sleep(wait)
	}
	return nil
}

// resolveOllamaBinary finds or downloads the ollama binary.
func resolveOllamaBinary(autoDownload bool) (string, error) {
	if path, err := exec.LookPath("ollama"); err == nil {
		slog.Debug("found ollama in PATH", "path", path)
		return path, nil
	}

	managedPath := managedBinaryPath()
	if _, err := os.Stat(managedPath); err == nil {
		slog.Debug("found managed ollama binary", "path", managedPath)
		return managedPath, nil
	}

	if !autoDownload {
		return "", fmt.Errorf("ollama not found in PATH or %s; set auto_download: true to download automatically", managedPath)
	}

	slog.Info("ollama binary not found, downloading automatically", "target", managedPath)
	if err := downloadOllama(managedPath); err != nil {
		return "", fmt.Errorf("%w: %v", ErrDownloadFailed, err)
	}

	return managedPath, nil
}

func managedBinaryPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".memcp", "bin", "ollama")
}

// downloadOllama fetches the Ollama binary for the current platform.
// On Linux the URL points to a raw binary; on macOS it's a .tgz archive
// containing the ollama binary that must be extracted.
func downloadOllama(targetPath string) error {
	downloadURL, isTgz, err := ollamaDownloadURL()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return fmt.Errorf("creating directory %s: %w", filepath.Dir(targetPath), err)
	}

	slog.Info("downloading ollama", "url", downloadURL, "target", targetPath, "tgz", isTgz)

	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Get(downloadURL)
	if err != nil {
		return fmt.Errorf("HTTP GET %s: %w", downloadURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download returned HTTP %d from %s", resp.StatusCode, downloadURL)
	}

	if isTgz {
		return extractOllamaFromTgz(resp.Body, targetPath)
	}
	return writeRawBinary(resp.Body, targetPath)
}

// writeRawBinary saves a raw binary stream (Linux downloads) to targetPath.
func writeRawBinary(r io.Reader, targetPath string) error {
	tmpFile := targetPath + ".tmp"
	f, err := os.Create(tmpFile)
	if err != nil {
		return fmt.Errorf("creating temp file %s: %w", tmpFile, err)
	}

	written, err := io.Copy(f, r)
	f.Close()
	if err != nil {
		os.Remove(tmpFile)
		return fmt.Errorf("writing ollama binary: %w", err)
	}

	if err := os.Chmod(tmpFile, 0755); err != nil {
		os.Remove(tmpFile)
		return fmt.Errorf("setting executable permission: %w", err)
	}

	if err := os.Rename(tmpFile, targetPath); err != nil {
		os.Remove(tmpFile)
		return fmt.Errorf("renaming %s to %s: %w", tmpFile, targetPath, err)
	}

	slog.Info("ollama downloaded successfully", "size_mb", written/(1024*1024), "path", targetPath)
	return nil
}

// extractOllamaFromTgz extracts the "ollama" binary from a .tgz archive (macOS).
// It looks for any entry whose base name is "ollama" (no extension).
func extractOllamaFromTgz(r io.Reader, targetPath string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("opening gzip reader: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading tar entry: %w", err)
		}

		base := filepath.Base(hdr.Name)
		if base != "ollama" || hdr.Typeflag != tar.TypeReg {
			continue
		}

		tmpFile := targetPath + ".tmp"
		f, err := os.Create(tmpFile)
		if err != nil {
			return fmt.Errorf("creating temp file: %w", err)
		}
		written, err := io.Copy(f, tr)
		f.Close()
		if err != nil {
			os.Remove(tmpFile)
			return fmt.Errorf("extracting ollama binary: %w", err)
		}
		if err := os.Chmod(tmpFile, 0755); err != nil {
			os.Remove(tmpFile)
			return fmt.Errorf("setting executable permission: %w", err)
		}
		if err := os.Rename(tmpFile, targetPath); err != nil {
			os.Remove(tmpFile)
			return fmt.Errorf("renaming %s to %s: %w", tmpFile, targetPath, err)
		}
		slog.Info("ollama extracted successfully", "size_mb", written/(1024*1024), "path", targetPath)
		return nil
	}

	return fmt.Errorf("ollama binary not found in tgz archive")
}

// ollamaDownloadURL returns (url, isTgz, error).
// Linux downloads are raw binaries; macOS is a .tgz archive.
func ollamaDownloadURL() (string, bool, error) {
	goos := runtime.GOOS
	goarch := runtime.GOARCH

	switch {
	case goos == "linux" && goarch == "amd64":
		return "https://ollama.com/download/ollama-linux-amd64", false, nil
	case goos == "linux" && goarch == "arm64":
		return "https://ollama.com/download/ollama-linux-arm64", false, nil
	case goos == "darwin":
		return "https://github.com/ollama/ollama/releases/latest/download/ollama-darwin.tgz", true, nil
	default:
		return "", false, fmt.Errorf("%w: %s/%s", ErrUnsupportedPlatform, goos, goarch)
	}
}

func isRetryable(statusCode int) bool {
	return statusCode == http.StatusServiceUnavailable ||
		statusCode == http.StatusBadGateway ||
		statusCode == http.StatusGatewayTimeout ||
		statusCode == http.StatusTooManyRequests
}
