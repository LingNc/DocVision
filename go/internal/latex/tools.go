package latex

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-npee/compare-figure/go/drawing"
	"github.com/ai-npee/compare-figure/go/render"
	"mineru-tools/internal/logger"
	"mineru-tools/internal/session"
)

// ------------------------------------------------------------------
// TikZ figure session tools (level 2 vector path)
// ------------------------------------------------------------------

// tikzState carries the live state of one figure-drawing session.
type tikzState struct {
	workDir        string // scratch dir for the standalone wrapper
	drawingMode    string
	sourceLanguage string
	harness        *drawing.Harness
	containsRaster bool
	assetHashes    map[string]string
	requireLuaDraw bool
	generatedTikZ  string
	editableTeX    string
	lastSource     string
	lastCode       string
	lastPDF        string // absolute path of the last successful compile
	compileOK      bool
	submitted      bool
	finalCode      string
	compileErr     string   // last error, reported by the runner on give-up
	merges         []string // image paths absorbed into this figure (cross-page merge)
	uncertain      bool     // submitted code contains % [?] uncertainty marks
	compareCalled  bool
	// bestOverlap / scaleDevAtBest：最近一次成功编译之后 compare_figure 的
	// 最好成绩与它对应的尺寸偏差。提交门槛量的是这两个数（T307）。
	bestOverlap    float64
	scaleDevAtBest float64
	bestScaleX     float64
	bestScaleY     float64
	// T312：尺寸那一项的"量的是什么"——mm（有物理尺寸）还是 aspect（只有宽高比），
	// 以及明细，打回时能把两个数字并排给出来。
	sizeUnitAtBest   string
	aspectRefAtBest  float64
	aspectCandAtBest float64
	inkRefWAtBest    float64
	inkRefHAtBest    float64
	inkCandWAtBest   float64
	inkCandHAtBest   float64
	// acceptedAsIs / acceptNote：模型（或人）选择"达不到阈值但已尽力"提交。
	// 粘性：记录写进 progress item，之后这张图不再自动重画，只有手动点重画才动。
	acceptedAsIs bool
	// submitAttempts 是这张图**交过多少次** submit（被打回也算），
	// "尽力还原"要求真交够 latex.figure_check.accept_min_submits 次。
	submitAttempts int
	acceptNote     string
}

// CompileFigureTool compiles the TikZ body code held in a WORKSPACE
// FILE (default figure.tex) inside a standalone wrapper. It is a pure
// COMPILE tool: it returns the log, the output PDF name and the page
// count — the figure is INSPECTED with view_pdf {path:"standalone.pdf"}
// (crop/zoom re-render from the PDF), so no preview image is produced.
// The code is never passed inline: write_file / edit_file first.
type CompileFigureTool struct {
	Comp       *Compiler
	State      *tikzState
	EngineIsXe bool
	Log        *logger.Logger
	Tid        int
}

func (t *CompileFigureTool) Name() string { return "compile" }

func (t *CompileFigureTool) Definition() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "compile",
			"description": "Compile editable drawing source from a workspace file. The selected drawing mode permits LuaDraw .lua, native LaTeX .tex, Asymptote .asy, or one genuine library environment in .tex. Write/edit first. Returns standalone.pdf and diagnostics; inspect with view_pdf and compare_figure.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "workspace-relative editable .lua, .asy or .tex source; omit to use this mode's default file",
					},
					"engine": map[string]any{"type": "string", "enum": []string{"auto", "lualatex", "xelatex", "pdflatex"}, "description": "TeX engine, independent of drawing language (default auto)."},
					"merges": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "optional: image paths (as in the markdown) of page-boundary continuations absorbed into this figure",
					},
				},
			},
		},
	}
}

func (t *CompileFigureTool) Execute(argsJSON string) (session.ToolResult, error) {
	args, err := parseJSONObject(argsJSON)
	if err != nil {
		return session.ToolResult{}, err
	}
	if arr, ok := args["merges"].([]interface{}); ok {
		for _, v := range arr {
			if p, ok := v.(string); ok && strings.TrimSpace(p) != "" {
				t.State.merges = append(t.State.merges, strings.TrimSpace(p))
			}
		}
	}
	rel := strings.TrimSpace(strArg(args, "path"))
	if rel == "" {
		rel = "figure.tex"
		if t.State.drawingMode != "" {
			rel = render.DefaultSource(t.State.drawingMode)
		} else if t.State.requireLuaDraw {
			rel = "figure.lua"
		}
	}
	src, err := resolveInside(t.State.workDir, rel)
	if err != nil {
		return session.ToolResult{}, err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return session.ToolResult{Text: "NOT FOUND: " + rel + "（先用 write_file 把图形代码写入该文件，compile 只接收路径）"}, nil
	}
	code := string(data)
	if strings.TrimSpace(code) == "" {
		return session.ToolResult{Text: "REJECTED: " + rel + " 为空。"}, nil
	}
	t.State.lastCode = code
	t.State.compileOK = false
	t.State.lastPDF = ""
	t.State.compareCalled = false
	t.State.bestOverlap = 0
	t.State.scaleDevAtBest = 0

	if engine, ok := args["engine"].(string); ok && t.State.harness != nil {
		if !map[string]bool{"auto": true, "lualatex": true, "xelatex": true, "pdflatex": true}[engine] {
			return session.ToolResult{Text: "REJECTED: unsupported TeX engine"}, nil
		}
		t.State.harness.Options["engine"] = engine
	}
	t.State.lastSource = src
	// Preserve the previous successful PDF until the next build succeeds.
	prevPDF := filepath.Join(t.State.workDir, "standalone.pdf")
	hadPrev := fileExists(prevPDF)

	start := time.Now()
	res := compileDrawing(t.Comp, t.State, code, src, t.EngineIsXe)
	LogCompileResult(t.Log, t.Tid, "preview", res, time.Since(start))
	if !res.OK {
		t.State.compileErr = res.Err
		text := "COMPILE FAILED. Fix " + rel + " and call compile again.\nError:\n" + res.Err
		if hadPrev {
			text += "\n(standalone.pdf still holds the previous build.)"
		} else {
			text += "\n(No standalone.pdf yet.)"
		}
		if w := res.WarningSummary(); w != "" {
			text += "\n" + truncateStr(w, 1500)
		}
		if h := missingFileHints(res.Err, t.State.workDir); h != "" {
			text += "\n" + h
		}
		return session.ToolResult{Text: text}, nil
	}
	t.State.compileOK = true
	t.State.lastPDF = res.PDF
	t.State.compileErr = ""
	pdfDetail := ""
	if n, err := pdfPageCount(res.PDF); err == nil {
		pdfDetail = fmt.Sprintf(" (%d page)", n)
	}
	sizeDetail := ""
	if w, h, err := pdfPageSize(res.PDF); err == nil && w > 0 && h > 0 {
		// 与 ORIGINAL FIGURE SIZE 同单位（mm），这样"画出来多大 vs 原图多大"能直接比。
		sizeDetail = fmt.Sprintf(" Drawn size: %.1fpt x %.1fpt (%.1fmm x %.1fmm, aspect %.2f:1)",
			w, h, w*25.4/72, h*25.4/72, w/h)
	}
	text := "COMPILE OK. Artifact: standalone.pdf" + pdfDetail + "." + sizeDetail +
		" View it with view_pdf {path: \"standalone.pdf\", page: 1}."
	if t.State.harness != nil {
		h := t.State.harness
		text += fmt.Sprintf("\nSource: %s; backend: %v; engine: %v; contains_raster=%t.", t.State.sourceLanguage, h.State["drawing_backend"], h.State["drawing_engine"], t.State.containsRaster)
	}
	if w := res.WarningSummary(); w != "" {
		text += "\n" + truncateStr(w, 1500)
	}
	return session.ToolResult{Text: text}, nil
}

// SubmitFigureTool records the model's confirmed final TikZ code.
type SubmitFigureTool struct {
	State *tikzState
	// MinOverlap / MaxScaleDev 是提交门槛（<=0 = 这条不卡）。值来自
	// latex.figure_check，可被这张图的 fig_min_overlap 覆盖（T307）。
	MinOverlap  float64
	MaxScaleDev float64
	// AcceptMinSubmits 是"尽力还原"的门槛：同一张图**真的交过**这么多次
	// submit 之后才允许接受（<=0 = 不限制）。防止第一版就举手投降（T307 补记）。
	AcceptMinSubmits int
	// LiveThreshold 每次 submit 时重读这张图的逐图门槛（`fig_min_overlap`，
	// 由网页写进进度记录）。返回 (值, 是否读到)：值 != 0 就覆盖上面的 MinOverlap
	// ——抬高当场拦住、降低当场放行，不必等这一轮跑完（T316）。为 nil 或读不到
	// 时用派发时的快照。
	LiveThreshold func() (float64, bool)
}

func (t *SubmitFigureTool) Name() string { return "submit" }

func (t *SubmitFigureTool) Definition() map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "submit",
			"description": "Submit the final editable figure by workspace source path. Only after a successful compile of EXACTLY this source and compare_figure.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":   map[string]any{"type": "string", "description": "workspace-relative file holding the final LuaDraw code (must equal the last successful compile)."},
					"code":   map[string]any{"type": "string", "description": "The final LuaDraw code inline (only when not using path)."},
					"merges": map[string]any{"type": "string", "description": "Image paths (as in the markdown) of page-boundary continuations absorbed into this combined figure."},
				},
			},
		},
	}
}

// shortfallOrNothing 给"还没到次数"的回执补一句差在哪，省得模型盲改。
func (t *SubmitFigureTool) shortfallOrNothing() string {
	if why := t.thresholdShortfall(); why != "" {
		return why
	}
	return "对照原图看差在哪（线条、比例、标注位置）"
}

// thresholdShortfall 描述差在哪（空 = 达标或门槛关闭），供 REJECTED 回执用。
// figureGatePass 判断一组真实成绩够不够当时的门槛（<=0 的那条不卡）。
func figureGatePass(overlap, scaleDev, minOverlap, maxScaleDev float64) bool {
	if minOverlap > 0 && overlap < minOverlap {
		return false
	}
	if maxScaleDev > 0 && scaleDev > maxScaleDev {
		return false
	}
	return true
}

// figureResumeCredit 决定"转录里最后一次提交早已被收下"时能不能直接按已交付
// 收账（T318）：只有**成绩本来就够现在的门槛**才算画完了。成绩低于这张图现在
// 的门槛时，那次提交是被旧门槛放过的——收账等于把"抬门槛重画"这件事悄悄吞掉
// （现场：14 张秒 done，其中 9 张成绩还差 0.3～5 个百分点）。没有门槛也没有
// 成绩时没什么可卡的，按已交付算。
func figureResumeCredit(overlap, scaleDev, minOverlap, maxScaleDev float64) bool {
	if overlap > 0 {
		return figureGatePass(overlap, scaleDev, minOverlap, maxScaleDev)
	}
	return minOverlap <= 0 && maxScaleDev <= 0
}

func (t *SubmitFigureTool) thresholdShortfall() string {
	// 判据只有 figureGatePass 一处（T318）：回执文案、submit 门槛、续跑收账都用
	// 它，免得三处各写一份、以后改一处就漂。
	if figureGatePass(t.State.bestOverlap, t.State.scaleDevAtBest, t.MinOverlap, t.MaxScaleDev) {
		return ""
	}
	var parts []string
	if t.MinOverlap > 0 && t.State.bestOverlap < t.MinOverlap {
		parts = append(parts, fmt.Sprintf("软墨重叠 %.2f%% < 门槛 %.2f%%（差 %.2f 个百分点）",
			t.State.bestOverlap*100, t.MinOverlap*100, (t.MinOverlap-t.State.bestOverlap)*100))
	}
	if t.MaxScaleDev > 0 && t.State.scaleDevAtBest > t.MaxScaleDev {
		// 尺寸一律按**物理尺寸**（mm）量（T312）：以前比的是两张图的墨迹像素宽高，
		// 那等于拿 PDF 渲染 DPI 除原扫描分辨率，数字本身不可比。
		switch t.State.sizeUnitAtBest {
		case "mm":
			parts = append(parts, fmt.Sprintf("墨迹尺寸偏差 %.1f%% > 上限 %.1f%%（宽 %.1fmm → %.1fmm = 原图的 %.2f 倍；高 %.1fmm → %.1fmm = %.2f 倍）",
				t.State.scaleDevAtBest*100, t.MaxScaleDev*100,
				t.State.inkRefWAtBest, t.State.inkCandWAtBest, t.State.bestScaleX,
				t.State.inkRefHAtBest, t.State.inkCandHAtBest, t.State.bestScaleY))
		case "aspect":
			parts = append(parts, fmt.Sprintf("墨迹宽高比偏差 %.1f%% > 上限 %.1f%%（原图 %.2f:1，你画的是 %.2f:1；物理尺寸查不到，只能比形状）",
				t.State.scaleDevAtBest*100, t.MaxScaleDev*100, t.State.aspectRefAtBest, t.State.aspectCandAtBest))
		default:
			parts = append(parts, fmt.Sprintf("宽高尺寸偏差 %.1f%% > 上限 %.1f%%（宽的 %.2f 倍、高的 %.2f 倍）",
				t.State.scaleDevAtBest*100, t.MaxScaleDev*100, t.State.bestScaleX, t.State.bestScaleY))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "；")
}

func (t *SubmitFigureTool) Execute(argsJSON string) (session.ToolResult, error) {
	// T316：门槛可以随时在网页上改。提交这一刻重读一次逐图覆盖值：一直在重复
	// 交不过的图，人把阈值降下来之后下一次 submit 立刻按新门槛判，不用等重跑。
	if t.LiveThreshold != nil {
		if v, ok := t.LiveThreshold(); ok && v != 0 {
			t.MinOverlap = v
		}
	}
	args, err := parseJSONObject(argsJSON)
	if err != nil {
		return session.ToolResult{}, err
	}
	// code 支持按工作区文件路径引用（避免整段重输出）：path 优先。
	code, _ := args["code"].(string)
	if p, _ := args["path"].(string); strings.TrimSpace(p) != "" {
		full, err := resolveInside(t.State.workDir, p)
		if err != nil {
			return session.ToolResult{}, err
		}
		data, rerr := os.ReadFile(full)
		if rerr != nil {
			return session.ToolResult{Text: "NOT FOUND: " + p + "（先 write_file 写入最终代码）"}, nil
		}
		code = string(data)
		if t.State.harness != nil && t.State.compileOK && t.State.lastSource != full {
			return session.ToolResult{Text: "REJECTED: compile this exact source path before submitting."}, nil
		}
		t.State.lastSource = full
	}
	if strings.TrimSpace(code) == "" {
		return session.ToolResult{}, fmt.Errorf("code 为空（或 path 文件不存在）")
	}
	// 每次 submit 都算一次尝试——包括被门槛打回的（那正是"改了一版又交"的
	// 证据），"尽力还原"只认真交过够多次数的会话（T307 补记）。
	t.State.submitAttempts++
	if !t.State.compareCalled {
		return session.ToolResult{Text: "REJECTED: call compare_figure at least once after a successful compile, inspect its comparison, and then submit."}, nil
	}
	// T307/P78：数值门槛。软墨重叠与尺寸偏差任一不达标就不许交，回执把两个
	// 数字与差值都写出来（模型据此知道该补什么，而不是只看到一句 REJECTED）。
	acceptAsIs, _ := args["accept_as_is"].(bool)
	note, _ := args["note"].(string)
	if acceptAsIs {
		// 次数没到：只说"还不够"，不提这是在求情——否则等于告诉模型随时能举白旗。
		if t.AcceptMinSubmits > 0 && t.State.submitAttempts < t.AcceptMinSubmits {
			return session.ToolResult{Text: "REJECTED: " + t.shortfallOrNothing() +
				"。这张图目前只交过 " + strconv.Itoa(t.State.submitAttempts-1) + " 次 submit，先把图改好再交。"}, nil
		}
		if strings.TrimSpace(note) == "" {
			return session.ToolResult{Text: "REJECTED: accept_as_is needs a note saying what could not be matched and why it is as good as it gets."}, nil
		}
	} else if why := t.thresholdShortfall(); why != "" {
		msg := "REJECTED: " + why + "。先改图再 compile + compare_figure 重新提交。"
		// 交够次数之后才把"尽力还原"这个出口告诉它：工具清单里一个字都不提，
		// 免得模型一上来就知道有白旗可举（用户指定）。
		if t.AcceptMinSubmits <= 0 || t.State.submitAttempts >= t.AcceptMinSubmits {
			msg += "这张图已经交过 " + strconv.Itoa(t.State.submitAttempts) + " 次：如果确实只能做到这儿，可以 submit {accept_as_is:true, note:\"差在哪里、为什么到不了\"} 交这一版（记为尽力还原，之后不会自动重画）。"
		}
		return session.ToolResult{Text: msg}, nil
	}
	if !t.State.compileOK || strings.TrimSpace(code) != strings.TrimSpace(t.State.lastCode) {
		return session.ToolResult{Text: "REJECTED: the submitted code differs from the last successful compile. Call compile {path} with this exact file first."}, nil
	}
	if err := validateDrawingAssets(t.State); err != nil {
		return session.ToolResult{Text: "REJECTED: " + err.Error() + ". Compile and compare again."}, nil
	}
	t.State.submitted = true
	t.State.finalCode = code
	t.State.uncertain = strings.Contains(code, "[?]")
	if acceptAsIs {
		t.State.acceptedAsIs = true
		t.State.acceptNote = strings.TrimSpace(note)
		return session.ToolResult{Text: fmt.Sprintf("SUBMITTED as best-effort (overlap %.2f%%, size deviation %.1f%%): recorded so this figure is not redrawn automatically. %s",
			t.State.bestOverlap*100, t.State.scaleDevAtBest*100, t.State.acceptNote), Terminal: true}, nil
	}
	return session.ToolResult{Text: fmt.Sprintf("SUBMITTED. The figure is accepted (overlap %.2f%%, size deviation %.1f%%).",
		t.State.bestOverlap*100, t.State.scaleDevAtBest*100), Terminal: true}, nil
}

// buildStandalone wraps TikZ body code in a compilable standalone
// document. \usetikzlibrary / \usepgfplotslibrary / \usepackage /
// \tikzset / \pgfplotsset lines found in the body are hoisted into the
// preamble. ctex is loaded when the engine supports it so Chinese
// labels compile.
func buildStandalone(body string, engineIsXe bool) string {
	var hoisted []string
	preambleRe := regexp.MustCompile(`(?m)^\\(usetikzlibrary|usepgfplotslibrary|usetikzlibrary{arrows}|usepackage|tikzset|pgfplotsset)\b[^\n]*`)
	hoisted = preambleRe.FindAllString(body, -1)
	rest := strings.TrimSpace(preambleRe.ReplaceAllString(body, ""))

	pre := []string{}
	if engineIsXe {
		pre = append(pre, "\\usepackage{ctex}")
	}
	pre = append(pre, hoisted...)

	var b strings.Builder
	b.WriteString("\\documentclass[border=6pt]{standalone}\n")
	b.WriteString("\\usepackage{tikz}\n")
	b.WriteString("\\usepackage{pgfplots}\n")
	b.WriteString("\\pgfplotsset{compat=1.18}\n")
	b.WriteString("\\usepackage{amsmath,amssymb}\n")
	b.WriteString(strings.Join(pre, "\n"))
	b.WriteString("\n\\begin{document}\n")
	b.WriteString(rest)
	b.WriteString("\n\\end{document}\n")
	return b.String()
}
