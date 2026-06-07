package daemon

import (
	"fmt"
	"strings"
	"sync"
	"text/template"
)

// PromptBuilder composes a context-enriched prompt for a given task.
// Implementations may incorporate memory recall, user preferences, and
// past handling patterns for the same source+category.
type PromptBuilder interface {
	// Build generates a prompt string for the given task, enriched with
	// recall context (prior findings) and user profile hints.
	Build(task Task, ctx PromptContext) string
}

// PromptContext carries enrichment data that prompt builders can weave in.
type PromptContext struct {
	RelevantFindings []string          // summaries from agent_recall matching this task
	UserPreferences  map[string]string // from user profile (e.g. preferred_env, investigation_style)
	SimilarHandled   []string          // summaries of similar past tasks that were approved
}

// TemplatePromptBuilder uses Go text/template with variable substitution.
type TemplatePromptBuilder struct {
	name     string
	tmplText string
	compiled *template.Template
}

// NewTemplatePromptBuilder creates a builder from a named template string.
// Template variables available: {{.Task}}, {{.Context}}, {{.Findings}},
// {{.Preferences}}, {{.SimilarTasks}}.
func NewTemplatePromptBuilder(name, tmplText string) (*TemplatePromptBuilder, error) {
	t, err := template.New(name).Parse(tmplText)
	if err != nil {
		return nil, fmt.Errorf("invalid prompt template %q: %w", name, err)
	}
	return &TemplatePromptBuilder{name: name, tmplText: tmplText, compiled: t}, nil
}

type templateData struct {
	Task         Task
	Context      PromptContext
	Findings     string
	Preferences  string
	SimilarTasks string
}

func (b *TemplatePromptBuilder) Build(task Task, ctx PromptContext) string {
	data := templateData{
		Task:         task,
		Context:      ctx,
		Findings:     strings.Join(ctx.RelevantFindings, "\n"),
		Preferences:  formatPreferences(ctx.UserPreferences),
		SimilarTasks: strings.Join(ctx.SimilarHandled, "\n"),
	}

	var sb strings.Builder
	if err := b.compiled.Execute(&sb, data); err != nil {
		return buildDefaultPrompt(task, ctx)
	}
	return sb.String()
}

// --- Prompt Builder Registry ---

var (
	buildersMu sync.RWMutex
	builders   = map[string]PromptBuilder{}
)

// RegisterBuilder registers a PromptBuilder for a source:category key.
func RegisterBuilder(source, category string, b PromptBuilder) {
	buildersMu.Lock()
	defer buildersMu.Unlock()
	builders[source+":"+category] = b
}

// GetBuilder retrieves a registered PromptBuilder, or nil if none.
func GetBuilder(source, category string) PromptBuilder {
	buildersMu.RLock()
	defer buildersMu.RUnlock()
	return builders[source+":"+category]
}

// BuildPrompt looks up a registered builder for the task's source+category
// and falls back to the default enriched prompt.
func BuildPrompt(task Task, ctx PromptContext) string {
	if b := GetBuilder(task.Source, task.Category); b != nil {
		return b.Build(task, ctx)
	}
	return buildDefaultPrompt(task, ctx)
}

func buildDefaultPrompt(task Task, ctx PromptContext) string {
	var sb strings.Builder
	sb.WriteString("You are investigating a task from the memcp daemon.\n\n")
	sb.WriteString(fmt.Sprintf("Source: %s\n", task.Source))
	sb.WriteString(fmt.Sprintf("ID: %s\n", task.SourceID))
	sb.WriteString(fmt.Sprintf("Title: %s\n", task.Title))
	sb.WriteString(fmt.Sprintf("Priority: %s\n", task.Priority))
	if task.Category != "" {
		sb.WriteString(fmt.Sprintf("Category: %s\n", task.Category))
	}
	sb.WriteString(fmt.Sprintf("\nSummary:\n%s\n", task.Summary))
	if task.RawData != "" {
		sb.WriteString(fmt.Sprintf("\nRaw data:\n%s\n", task.RawData))
	}

	// Enrichment from context
	if len(ctx.RelevantFindings) > 0 {
		sb.WriteString("\n--- Relevant Prior Findings ---\n")
		for _, f := range ctx.RelevantFindings {
			sb.WriteString("• " + f + "\n")
		}
	}
	if len(ctx.SimilarHandled) > 0 {
		sb.WriteString("\n--- Similar Tasks Previously Handled ---\n")
		for _, s := range ctx.SimilarHandled {
			sb.WriteString("• " + s + "\n")
		}
	}
	if len(ctx.UserPreferences) > 0 {
		sb.WriteString("\n--- User Preferences ---\n")
		sb.WriteString(formatPreferences(ctx.UserPreferences) + "\n")
	}

	sb.WriteString("\nYou have full MCP tool access. Use the following approach:\n")
	sb.WriteString("1. Call agent_recall to load relevant memory and context.\n")
	sb.WriteString("2. Use your configured MCP backend tools as needed for the investigation.\n")
	sb.WriteString("3. Search the codebase for relevant code, configurations, or logs.\n")
	sb.WriteString("4. Provide a concise analysis with findings and recommended next steps.\n")
	sb.WriteString("5. Call agent_save to persist important findings for future sessions.\n")
	return sb.String()
}

func formatPreferences(prefs map[string]string) string {
	if len(prefs) == 0 {
		return ""
	}
	var parts []string
	for k, v := range prefs {
		parts = append(parts, fmt.Sprintf("%s=%s", k, v))
	}
	return strings.Join(parts, ", ")
}
