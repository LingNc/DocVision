package latex

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-npee/compare-figure/go/drawing"
	"github.com/ai-npee/compare-figure/go/render"
	"mineru-tools/internal/config"
	"mineru-tools/internal/luadraw"
)

func drawingFixture(t *testing.T, mode string) *tikzState {
	t.Helper()
	work := t.TempDir()
	ref := filepath.Join(work, "reference.png")
	img := image.NewNRGBA(image.Rect(0, 0, 100, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 100; x++ {
			img.Set(x, y, color.NRGBA{uint8(x), uint8(y), 80, 255})
		}
	}
	f, e := os.Create(ref)
	if e != nil {
		t.Fatal(e)
	}
	e = png.Encode(f, img)
	f.Close()
	if e != nil {
		t.Fatal(e)
	}
	root, e := luadraw.BundleResources()
	if e != nil {
		t.Fatal(e)
	}
	h, e := drawing.New(work, ref, "", 0, time.Minute, map[string]any{"drawing_mode": mode, "resource_root": root, "luadraw_root": filepath.Join(root, "vendor", "luadraw-3.7", "luadraw"), "timeout": 60, "md_content": "![first][one]\n<img src=\"second.png\">\n[one]: reference.png\n```\n![fake](fake.png)\n```", "current_img": "reference.png"})
	if e != nil {
		t.Fatal(e)
	}
	return &tikzState{workDir: work, drawingMode: mode, harness: h}
}

func TestDrawing031ModesCompileDeliverAndAssetGate(t *testing.T) {
	for _, mode := range []string{"luadraw", "latex", "asymptote", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			if _, e := exec.LookPath("lualatex"); e != nil {
				t.Skip(e)
			}
			if mode == "asymptote" {
				if _, e := exec.LookPath("asy"); e != nil {
					t.Skip(e)
				}
			}
			s := drawingFixture(t, mode)
			name, code := "figure.tex", `\documentclass[border=0pt]{standalone}
\usepackage{tikz}
\begin{document}\begin{tikzpicture}\draw (0,0)--(1,1);\end{tikzpicture}\end{document}`
			if mode == "luadraw" {
				name = "figure.lua"
				code = `local ld=luadraw;local g=ld.graph:new{window={-2,2,-2,2},bbox=false};g:Dline(-1,1,"red");g:Show()`
			}
			if mode == "asymptote" {
				name = "figure.asy"
				code = "size(20mm);draw((0,0)--(1,1));"
			}
			source := filepath.Join(s.workDir, name)
			os.WriteFile(source, []byte(code), 0600)
			s.lastCode = code
			// Delivery-time resume compilation can start without lastSource.
			result := compileDrawing(NewCompiler(config.LatexCompileConfig{Timeout: 60}), s, code, source, true)
			if !result.OK {
				t.Fatalf("compile: %s", result.Err)
			}
			s.compileOK = true
			s.compareCalled = true
			submit := &SubmitFigureTool{State: s}
			raw, _ := json.Marshal(map[string]any{"path": name})
			r, e := submit.Execute(string(raw))
			if e != nil || !r.Terminal {
				t.Fatalf("submit %v %s", e, r.Text)
			}
			out := t.TempDir()
			body, e := deliverDrawing(s, filepath.Join(out, "tikz", "test.tex"), filepath.Join(out, "figures", "test.pdf"))
			if e != nil {
				t.Fatal(e)
			}
			if mode == "luadraw" && !strings.Contains(body, "tikzpicture") {
				t.Fatal(body)
			}
			if mode != "luadraw" && !strings.Contains(body, `\includegraphics{figures/test.pdf}`) {
				t.Fatal(body)
			}
			if !fileExists(filepath.Join(out, "tikz", "test.editable.tex")) {
				t.Fatal("editable TeX not delivered")
			}
			if ext := filepath.Ext(name); ext == ".lua" || ext == ".asy" {
				b, err := os.ReadFile(filepath.Join(out, "tikz", "test"+ext))
				if err != nil || string(b) != code {
					t.Fatalf("editable source not preserved after resume compilation: %v", err)
				}
			}
		})
	}
	s := drawingFixture(t, "latex")
	text, _, e := s.harness.Execute(context.Background(), "crop_image", map[string]any{"left": 10, "top": 10, "right": 50, "bottom": 50})
	if e != nil || !strings.Contains(text, "CROP OK") {
		t.Fatalf("crop %v %s", e, text)
	}
	paths, e := filepath.Glob(filepath.Join(s.workDir, "media", "embedded", "crop-*.png"))
	if e != nil || len(paths) != 1 {
		t.Fatalf("crop assets %v %v", paths, e)
	}
	rel, _ := filepath.Rel(s.workDir, paths[0])
	s.lastCode = `\includegraphics{` + filepath.ToSlash(rel) + `}`
	hashes, e := drawingAssetHashes(s)
	if e != nil {
		t.Fatal(e)
	}
	s.assetHashes = hashes
	if e = validateDrawingAssets(s); e != nil {
		t.Fatal(e)
	}
	// A new harness must recover the crop registry from disk before compiling.
	h, e := drawing.New(s.workDir, filepath.Join(s.workDir, "reference.png"), "", 0, time.Minute, s.harness.Options)
	if e != nil {
		t.Fatal(e)
	}
	s.harness = h
	if _, e = exec.LookPath("lualatex"); e == nil {
		source := filepath.Join(s.workDir, "figure.tex")
		code := `\documentclass{standalone}\usepackage{graphicx}\begin{document}` + s.lastCode + `\end{document}`
		os.WriteFile(source, []byte(code), 0600)
		s.lastSource = source
		result := compileHarness(s, code, source)
		if !result.OK {
			t.Fatal(result.Err)
		}
		if !s.containsRaster {
			t.Fatal("mixed raster metadata missing")
		}
		s.finalCode = code
		out := t.TempDir()
		dst := filepath.Join(out, "test.tex")
		if _, e = deliverDrawing(s, dst, filepath.Join(out, "test.pdf")); e != nil {
			t.Fatal(e)
		}
		if !fileExists(filepath.Join(out, rel)) || !drawingDeliveryValid(dst) {
			t.Fatal("crop lost during delivery")
		}
		if b, e := os.ReadFile(filepath.Join(out, "test.editable.tex")); e != nil || !strings.Contains(string(b), filepath.ToSlash(rel)) {
			t.Fatal("editable source lost crop ref")
		}
		os.WriteFile(filepath.Join(out, rel), []byte("changed delivered crop"), 0600)
		if drawingDeliveryValid(dst) {
			t.Fatal("resume credited corrupted delivered crop")
		}
	}
	os.WriteFile(paths[0], []byte("changed after compilation"), 0600)
	s.compileOK = true
	s.compareCalled = true
	s.lastCode = "source"
	s.finalCode = "source"
	r, e := (&SubmitFigureTool{State: s}).Execute(`{"code":"source"}`)
	if e != nil || r.Terminal || !strings.Contains(r.Text, "asset changed") {
		t.Fatalf("modified crop accepted %v %s", e, r.Text)
	}
	text, _, _ = s.harness.Execute(context.Background(), "crop_image", map[string]any{})
	if !strings.Contains(text, "REJECTED") {
		t.Fatal("whole reference crop allowed")
	}
}

func TestDrawing031ContextAndPolicy(t *testing.T) {
	s := drawingFixture(t, "mixed")
	text, _, e := s.harness.Execute(context.Background(), "image_context", map[string]any{})
	if e != nil || !strings.Contains(text, "image 1 of 2") || !strings.Contains(text, "second.png") || strings.Contains(text, "image 1 of 3") {
		t.Fatalf("context %v %s", e, text)
	}
	if _, e = render.Language("figure.asy", "draw((0,0)--(1,1));", "luadraw"); e == nil {
		t.Fatal("LuaDraw policy accepted Asy")
	}
	for _, mode := range []string{"luadraw", "latex", "asymptote", "mixed"} {
		text := drawingSystemPrompt(mode, config.SessionTuning{}, "Chinese")
		if strings.Contains(text, "{ENVIRONMENT}") || !strings.Contains(text, "document_search") {
			t.Fatal(mode)
		}
	}
}

func TestDrawing031DocumentationAndExperience(t *testing.T) {
	docs, e := newDrawingDocs(t.TempDir(), t.TempDir(), "mixed")
	if e != nil {
		t.Fatal(e)
	}
	def := docs.Definition()["function"].(map[string]any)
	if def["name"] != "document_search" || def["strict"] != false {
		t.Fatal(def)
	}
	r, e := docs.Execute(`{"mode":"read","source":"asymptote","doc":"vendor/asymptote-3.16/doc/asymptote.texi","start_line":1,"end_line":8}`)
	if e != nil || !strings.Contains(r.Text, "asymptote.texi") {
		t.Fatalf("read %v %s", e, r.Text)
	}
	note := &DocumentNoteTool{Docs: docs.Docs}
	r, e = note.Execute(`{"action":"create","source":"experience","title":"Synthetic method","content":"Synthetic reusable drawing method."}`)
	if e != nil || !strings.Contains(r.Text, `"ok":true`) {
		t.Fatalf("note %v %s", e, r.Text)
	}
	r, e = docs.Execute(`{"mode":"search","source":"experience","query":"Synthetic"}`)
	if e != nil || !strings.Contains(r.Text, "Synthetic") {
		t.Fatalf("search %v %s", e, r.Text)
	}
}
