package latex

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"doc-library/pkg/doclibrary"
	"github.com/ai-npee/compare-figure/go/documents"
	"mineru-tools/internal/luadraw"
	"mineru-tools/internal/session"
)

// DocumentTool exposes the pinned compare-figure adapter without copying the
// indexing, source/PDF navigation, frequency or experience storage core.
type DocumentTool struct {
	Docs  *documents.Docs
	Root  string
	Alias string
}

func (t *DocumentTool) Name() string {
	if t.Alias != "" {
		return t.Alias
	}
	return "document_search"
}
func (t *DocumentTool) Definition() map[string]any {
	d := t.Docs.Definition()
	d["function"].(map[string]any)["name"] = t.Name()
	return d
}
func (t *DocumentTool) Execute(raw string) (session.ToolResult, error) {
	args, err := parseJSONObject(raw)
	if err != nil {
		return session.ToolResult{}, err
	}
	if t.Alias == "luadraw_doc" {
		if doc, ok := args["doc"].(string); ok && doc != "" && !strings.HasPrefix(doc, "vendor/") {
			args["source"] = "luadraw"
			args["doc"] = "vendor/luadraw-3.7/luadraw/" + doc
		}
	}
	text, img, err := t.Docs.Execute(context.Background(), args, filepath.Join(t.Root, "document-preview"))
	if err != nil {
		return session.ToolResult{Text: "Documentation: " + err.Error()}, nil
	}
	result := session.ToolResult{Text: text}
	if img != "" {
		b, e := os.ReadFile(img)
		if e != nil {
			return result, e
		}
		result.ImageBase64 = base64.StdEncoding.EncodeToString(b)
		result.ImageMIME = "image/png"
	}
	return result, nil
}

type DocumentNoteTool struct{ Docs *documents.Docs }

func (t *DocumentNoteTool) Name() string               { return "document_note" }
func (t *DocumentNoteTool) Definition() map[string]any { return documents.NoteDefinition() }
func (t *DocumentNoteTool) Execute(raw string) (session.ToolResult, error) {
	args, e := parseJSONObject(raw)
	if e != nil {
		return session.ToolResult{}, e
	}
	text, e := t.Docs.Note(context.Background(), args)
	if e != nil {
		return session.ToolResult{Text: "Experience: " + e.Error()}, nil
	}
	return session.ToolResult{Text: text}, nil
}

var documentMu sync.Mutex
var documentCollections = map[string]*documents.Docs{}

func newDrawingDocs(work, cache, mode string) (*DocumentTool, error) {
	root, err := luadraw.BundleResources()
	if err != nil {
		return nil, err
	}
	key, err := filepath.Abs(cache)
	if err != nil {
		return nil, err
	}
	key += ":" + mode
	documentMu.Lock()
	defer documentMu.Unlock()
	docs := documentCollections[key]
	if docs == nil {
		knowledge := filepath.Join(cache, "knowledge")
		sources := []doclibrary.Source{}
		if mode == "luadraw" || mode == "mixed" {
			sources = append(sources, doclibrary.Source{ID: "luadraw", Root: root, Include: []string{"vendor/luadraw-3.7/luadraw/**", "docs/luadraw-surface-rendering.md"}, Publications: []doclibrary.Publication{{PDF: "vendor/luadraw-3.7/luadraw/doc/luadraw-doc-en.pdf", Sources: []string{"vendor/luadraw-3.7/luadraw/doc/src/body-en/**/*.tex"}}, {PDF: "vendor/luadraw-3.7/luadraw/doc/luadraw-doc-fr.pdf", Sources: []string{"vendor/luadraw-3.7/luadraw/doc/src/body-fr/**/*.tex"}}}})
		}
		if mode == "asymptote" || mode == "mixed" {
			sources = append(sources, doclibrary.Source{ID: "asymptote", Root: root, Include: []string{"vendor/asymptote-3.16/**"}, Publications: []doclibrary.Publication{{PDF: "vendor/asymptote-3.16/doc/asymptote.pdf", Sources: []string{"vendor/asymptote-3.16/doc/asymptote.texi"}}}})
		}
		// Notes live in the book's shared writable cache, never the extracted official references.
		if err = os.MkdirAll(knowledge, 0700); err != nil {
			return nil, err
		}
		sources = append(sources, doclibrary.Source{ID: "experience", Root: knowledge, Include: []string{"**/*.md"}, NotesDir: "notes"})
		docs, err = documents.NewConfig(doclibrary.Config{Sources: sources, CacheDir: filepath.Join(cache, "index"), Output: doclibrary.OutputSettings{Version: 2}})
		if err != nil {
			return nil, fmt.Errorf("initialize drawing documents: %w", err)
		}
		documentCollections[key] = docs
	}
	return &DocumentTool{Docs: docs, Root: work}, nil
}
