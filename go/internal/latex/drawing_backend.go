package latex

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ai-npee/compare-figure/go/drawing"
	"github.com/ai-npee/compare-figure/go/luadraw"
	"github.com/ai-npee/compare-figure/go/render"
	"mineru-tools/internal/config"
	"mineru-tools/internal/prompts"
	"mineru-tools/internal/session"
)

func drawingSystemPrompt(mode string, tuning config.SessionTuning, lang string) string {
	name := "luadraw_figure.system"
	switch mode {
	case "mixed":
		name = "mixed_figure.policy"
	case "latex":
		name = "native_latex_figure.policy"
	case "asymptote":
		name = "asymptote_figure.policy"
	}
	text := prompts.Must(name)
	if mode != "luadraw" {
		text += "\n\n" + prompts.Must("drawing_figure.system")
	}
	if lang == "" {
		lang = "Chinese"
	}
	facts := []string{}
	for _, tool := range []string{"lualatex", "xelatex", "pdflatex", "lua", "texlua", "asy"} {
		p, e := exec.LookPath(tool)
		if e == nil {
			facts = append(facts, tool+"="+p)
		}
	}
	return prompts.Fill(text, map[string]string{"MAX_ROUNDS": strconv.Itoa(session.EffectiveToolRounds(tuning)), "OUTPUT_LANG": lang, "LUADRAW_VERSION": "3.7", "ENVIRONMENT": strings.Join(facts, "\n")})
}

// drawingHarnessTool reuses the pinned upstream crop/image-reference behavior.
// Compile, comparison and acceptance remain DocVision tools so live thresholds,
// progress records and transcript continuation keep their existing semantics.
type drawingHarnessTool struct {
	Harness  *drawing.Harness
	ToolName string
}

func (t *drawingHarnessTool) Name() string { return t.ToolName }
func (t *drawingHarnessTool) Definition() map[string]any {
	for _, d := range t.Harness.Definitions() {
		if d["function"].(map[string]any)["name"] == t.ToolName {
			return d
		}
	}
	panic("missing upstream drawing tool: " + t.ToolName)
}
func (t *drawingHarnessTool) Execute(raw string) (session.ToolResult, error) {
	args, err := parseJSONObject(raw)
	if err != nil {
		return session.ToolResult{}, err
	}
	text, img, err := t.Harness.Execute(context.Background(), t.ToolName, args)
	result := session.ToolResult{Text: text}
	if img != "" {
		b, e := os.ReadFile(img)
		if e != nil {
			return result, e
		}
		result.ImageBase64 = base64.StdEncoding.EncodeToString(b)
		result.ImageMIME = "image/png"
	}
	return result, err
}

func compileHarness(state *tikzState, code, source string) CompileResult {
	state.lastSource = source
	state.lastCode = code
	// The upstream compile validates registered image assets and their hashes before
	// invoking the selected backend, and records used assets for delivery.
	rel, err := filepath.Rel(state.workDir, source)
	if err != nil {
		return CompileResult{Err: err.Error()}
	}
	state.harness.State["compile_ok"] = false
	text, _, err := state.harness.Execute(context.Background(), "compile", map[string]any{"path": filepath.ToSlash(rel)})
	if err != nil {
		return CompileResult{Err: err.Error()}
	}
	if state.harness.State["compile_ok"] != true {
		return CompileResult{Err: text}
	}
	language, _ := state.harness.State["source_language"].(string)
	state.sourceLanguage = language
	state.containsRaster = state.harness.State["contains_raster"] == true
	state.generatedTikZ = ""
	options := make(map[string]any, len(state.harness.Options)+1)
	for k, v := range state.harness.Options {
		options[k] = v
	}
	if state.containsRaster {
		options["preamble"] = "\\usepackage{graphicx}\n"
	}
	state.editableTeX = render.SelfContainedTeX(code, options, strings.EqualFold(filepath.Ext(source), ".tex"), language)
	if language == "luadraw" {
		paths, _ := state.harness.State["generated_tikz"].([]string)
		if len(paths) == 0 {
			return CompileResult{Err: "LuaDraw compiler produced no reusable TikZ"}
		}
		body, e := os.ReadFile(paths[0])
		if e != nil {
			return CompileResult{Err: e.Error()}
		}
		state.generatedTikZ = luadraw.OriginalTeXPreamble(code, strings.EqualFold(filepath.Ext(source), ".tex")) + "\\usetikzlibrary{patterns,patterns.meta,plotmarks,arrows.meta,bending,decorations.markings,backgrounds}\n" + string(body)
	}
	assets, err := drawingAssetHashes(state)
	if err != nil {
		return CompileResult{Err: err.Error()}
	}
	state.assetHashes = assets
	return CompileResult{OK: true, PDF: filepath.Join(state.workDir, "standalone.pdf"), Log: text}
}

func drawingAssetHashes(state *tikzState) (map[string]string, error) {
	result := map[string]string{}
	if state.harness == nil {
		return result, nil
	}
	refs := render.ImageReferences(state.lastCode)
	for _, ref := range refs {
		path, err := resolveInside(state.workDir, ref)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		result[ref] = fmt.Sprintf("%x", sha256.Sum256(data))
	}
	return result, nil
}
func validateDrawingAssets(state *tikzState) error {
	for ref, want := range state.assetHashes {
		path, err := resolveInside(state.workDir, ref)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != want {
			return fmt.Errorf("embedded asset changed after compilation: %s", ref)
		}
	}
	return nil
}

type drawingDelivery struct {
	Mode           string            `json:"drawing_mode"`
	Language       string            `json:"source_language"`
	ContainsRaster bool              `json:"contains_raster"`
	Assets         map[string]string `json:"asset_sha256,omitempty"`
	Embedded       []any             `json:"embedded_images,omitempty"`
}

func drawingDeliveryValid(dstTex string) bool {
	data, err := os.ReadFile(strings.TrimSuffix(dstTex, ".tex") + ".drawing.json")
	if os.IsNotExist(err) {
		return true
	} // pre-0.3.1 deliveries remain resumable
	if err != nil {
		return false
	}
	var manifest drawingDelivery
	if json.Unmarshal(data, &manifest) != nil {
		return false
	}
	for ref, want := range manifest.Assets {
		path, e := resolveInside(filepath.Dir(dstTex), ref)
		if e != nil {
			return false
		}
		b, e := os.ReadFile(path)
		if e != nil || fmt.Sprintf("%x", sha256.Sum256(b)) != want {
			return false
		}
	}
	return true
}

// deliverDrawing retains all editable languages and referenced assets. Asymptote
// and drawings with raster detail are placed in the book via the confirmed PDF;
// their editable source remains a separate relocatable artifact.
func deliverDrawing(state *tikzState, dstTex, dstPDF string) (string, error) {
	base := strings.TrimSuffix(dstTex, ".tex")
	if err := validateDrawingAssets(state); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dstTex), 0755); err != nil {
		return "", err
	}
	code := state.finalCode
	if state.generatedTikZ != "" {
		code = state.generatedTikZ
	}
	if state.drawingMode == "" {
		return code, nil
	}
	editable := base + ".editable.tex"
	if err := os.WriteFile(editable, []byte(state.editableTeX), 0644); err != nil {
		return "", err
	}
	ext := strings.ToLower(filepath.Ext(state.lastSource))
	if ext == ".lua" || ext == ".asy" {
		if err := os.WriteFile(base+ext, []byte(state.finalCode), 0644); err != nil {
			return "", err
		}
	}
	if state.containsRaster {
		// Keep upstream's media/embedded paths relative to each editable TeX file.
		// Crop names are content-addressed; multiple figures can safely share media.
		for rel := range state.assetHashes {
			src, e := resolveInside(state.workDir, rel)
			if e != nil {
				return "", e
			}
			dst, e := resolveInside(filepath.Dir(dstTex), rel)
			if e != nil {
				return "", e
			}
			if e = os.MkdirAll(filepath.Dir(dst), 0755); e != nil {
				return "", e
			}
			if e = copyFile(src, dst); e != nil {
				return "", e
			}
		}
	}
	if state.sourceLanguage != "luadraw" || state.containsRaster {
		// The figures directory is copied as a whole into the book's build tree.
		code = fmt.Sprintf("\\includegraphics{figures/%s}", filepath.Base(dstPDF))
	}
	manifest := drawingDelivery{Mode: state.drawingMode, Language: state.sourceLanguage, ContainsRaster: state.containsRaster, Assets: state.assetHashes}
	if state.harness != nil {
		manifest.Embedded, _ = state.harness.State["embedded_used"].([]any)
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	if err = os.WriteFile(base+".drawing.json", data, 0644); err != nil {
		return "", err
	}
	return code, nil
}
