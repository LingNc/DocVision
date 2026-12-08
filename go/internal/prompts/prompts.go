// Package prompts is the single home of every large, static prompt text in
// DocVision: the system prompts of each AI session and the first user
// message of each session. The text lives in templates/*.md (embedded in
// the binary, so there is no runtime file dependency) and this package only
// knows how to look a template up and fill its placeholders.
//
// Why a package instead of string constants next to each session:
//
//   - One place to review the rules every session shares. Two real
//     incidents came from scattered wording: the "do not overlap/crowd"
//     rule lived in two sessions with drifting text, and the figure prompt
//     both asked for a faithful scale and told the model to draw bigger.
//   - Placeholders cannot silently reach the model. {OUTPUT_LANG} and
//     {MAX_ROUNDS} were once sent verbatim because one call site passed a
//     raw constant instead of a rendered prompt; the registry below
//     declares every placeholder and the tests assert that a full render
//     leaves none behind.
//   - Removed tool names cannot linger. Templates declare which tool names
//     they must mention, and a blacklist of retired names (read_md,
//     view_page, list_images, install_font, compile_preview, ...) is
//     checked against every template.
//
// Small, state-coupled fragments deliberately stay where they are used:
// session loop reminders (round budget, image placeholder note, compaction
// instruction, empty-reply nudge), every tool's Definition() description,
// and log wording are all assembled next to the state they describe.
package prompts

import (
	"embed"
	"fmt"
	"sort"
	"strings"
)

//go:embed templates/*.md
var files embed.FS

// Template names. One .md file per prompt: <session>.<role>.md.
const (
	// LaTeX level-1 / level-2 sessions.
	ClassifierSystem  = "latex_classifier.system"
	DedupeSystem      = "latex_dedupe.system"
	FigureSystem      = "latex_figure.system"
	StyleSystem       = "latex_style.system"
	ChaptersSystem    = "latex_chapters.system"
	ConvertSystem     = "latex_convert.system"
	StyleFixSystem    = "latex_stylefix.system"
	FinalReviewSystem = "latex_finalreview.system"
	FixSystem         = "latex_fix.system"
	// ChildFixSystem（P60）是**子章节修复会话**的提示词。与 FixSystem（装配
	// 阶段的书级编译修复，`book_fix`）不是一回事，所以另起一个文件名——同一个
	// 名字不能同时是"修整本书的编译"和"按 issue 修一个子章节"。
	ChildFixSystem    = "latex_childfix.system"
	VerifySystem      = "latex_verify.system"
	WatermarkSystem   = "latex_watermark.system"
	CheckerSystem     = "latex_checker.system"
	RescueSystem      = "latex_rescue.system"
	FigureCheckSystem = "latex_figurecheck.system"

	// ConvertFixDispatch（P60）是章节转换系统提示词里的一段**附加**文字：只有
	// `latex.fix.enabled` 打开（也就是 dispatch_fix 真的注册给会话）时，runner
	// 才把它接到 ConvertSystem 后面。单列一个模板而不是写进 latex_convert.system，
	// 是为了让"关着开关的跑法"拿到的提示词与引入它之前逐字节相同。
	ConvertFixDispatch = "latex_convert_fixdispatch.system"

	// T43 风格修复大循环的三个会话。
	StyleFixIntegrateSystem = "latex_stylefix_integrate.system"
	StyleFixAssessSystem    = "latex_stylefix_assess.system"
	StyleFixBlockSystem     = "latex_stylefix_block.system"

	// 各会话的首次用户提示词（静态文案进模板，动态数据用占位符传入）。
	DedupeUser             = "latex_dedupe.user"
	StyleUser              = "latex_style.user"
	StylePilotSelectSystem = "latex_style_pilot_select.system"
	StylePilotSelectUser   = "latex_style_pilot_select.user"
	StylePilotTrialSystem  = "latex_style_pilot_trial.system"
	StylePilotTrialUser    = "latex_style_pilot_trial.user"
	StylePilotReviseUser   = "latex_style_pilot_revise.user"
	ChaptersUser           = "latex_chapters.user"
	ConvertUser            = "latex_convert.user"
	CheckerUser            = "latex_checker.user"
	FigureCheckUser        = "latex_figurecheck.user"
	StyleFixUser           = "latex_stylefix.user"
	FinalReviewUser        = "latex_finalreview.user"
	FigureUser             = "latex_figure.user"
	Img2TextUser           = "img2text.user"

	// img2text (image understanding) sessions.
	Img2TextSystem = "img2text.system"
	TextOnlySystem = "img2text_textonly.system"
)

// Template describes one prompt file: which placeholders the caller must
// fill, and which text it is expected to contain. The guards in
// prompts_test.go use this to prove that no template ships with an
// unrendered placeholder or a retired tool name.
type Template struct {
	Name string
	File string   // path inside templates/
	Vars []string // placeholder names, without braces
	// MustMention lists tool names that must appear in the text (the model
	// has to be told which tools it may call).
	MustMention []string
	// ForbidMention lists names this template must NOT contain (stale
	// wording that would teach the model a tool that no longer exists, or
	// an output type the caller cannot parse). Case-insensitive.
	ForbidMention []string
}

// retiredNames are tool/flag names that were removed from the code at some
// point but kept appearing in prompts. No template may mention them.
var retiredNames = []string{
	"read_md", "read_lines", "view_page", "view_source_page", "list_images",
	"install_font", "compile_preview", "image_locate", "mermaid_validation",
	"preview.png", "format_fix_attempts",
}

var registry = []Template{
	{Name: "drawing_figure.system", File: "drawing_figure.system.md", Vars: []string{"OUTPUT_LANG", "MAX_ROUNDS", "ENVIRONMENT"}, MustMention: []string{"document_search", "document_note", "crop_image", "compile", "submit"}},
	{Name: "luadraw_figure.system", File: "luadraw_figure.system.md", Vars: []string{"LUADRAW_VERSION", "OUTPUT_LANG", "MAX_ROUNDS", "ENVIRONMENT"}, MustMention: []string{"document_search", "document_note", "crop_image", "compile", "submit"}},
	{Name: "mixed_figure.policy", File: "mixed_figure.policy.md"},
	{Name: "native_latex_figure.policy", File: "native_latex_figure.policy.md"},
	{Name: "asymptote_figure.policy", File: "asymptote_figure.policy.md"},
	{
		Name: DedupeSystem, File: "latex_dedupe.system.md",
		MustMention: []string{"bash", "read_file", "grep", "view_image", "compare_images", "motif_groups", "submit"},
	},
	{
		Name: ClassifierSystem, File: "latex_classifier.system.md",
	},
	{
		Name: FigureSystem, File: "latex_figure.system.md",
		Vars:        []string{"MAX_ROUNDS", "OUTPUT_LANG"},
		MustMention: []string{"compile", "compare_figure", "edit_file", "image_context", "luadraw_doc", "read_file", "submit", "view_image", "view_pdf", "write_file"},
	},
	{
		Name: StyleSystem, File: "latex_style.system.md",
		MustMention: []string{"compile", "doc_search", "edit_file", "grep", "list_fonts", "list_source_pages", "read_file", "submit", "submit_style", "view_image", "view_pdf", "write_file"},
	},
	{
		Name: ChaptersSystem, File: "latex_chapters.system.md",
		MustMention: []string{"bash", "edit_file", "grep", "read_file", "split", "submit", "submit_split"},
	},
	{
		Name: ConvertSystem, File: "latex_convert.system.md",
		Vars:        []string{"MAX_ROUNDS"},
		MustMention: []string{"compile", "doc_search", "edit_file", "grep", "list_source_pages", "read_file", "request_chapter_split", "submit", "view_image", "view_pdf", "write_file"},
	},
	{
		// P60：下派修复（dispatch_fix）的说明。它**不**在主转换模板里，因为
		// dispatch_fix 只在 latex.fix.enabled 打开时才注册；runner 按开关决定
		// 要不要把这段接到转换系统提示词后面。
		Name:        ConvertFixDispatch,
		File:        "latex_convert_fixdispatch.system.md",
		MustMention: []string{"dispatch_fix"},
	},
	{
		Name: StyleFixIntegrateSystem, File: "latex_stylefix_integrate.system.md",
		MustMention: []string{"problems", "submit_problems"},
	},
	{
		Name: StyleFixAssessSystem, File: "latex_stylefix_assess.system.md",
		MustMention: []string{"bash", "blocks", "grep", "problems", "read_file", "submit_blocks"},
	},
	{
		Name: StyleFixBlockSystem, File: "latex_stylefix_block.system.md",
		MustMention: []string{"bash", "compile", "edit_file", "goal", "problems", "read_file", "submit", "write_file"},
	},
	{
		Name: StyleFixSystem, File: "latex_stylefix.system.md",
		MustMention: []string{"compile", "edit_file", "read_file", "submit", "write_file"},
	},
	{
		Name: FinalReviewSystem, File: "latex_finalreview.system.md",
		MustMention: []string{"bash", "compile", "doc_search", "edit_file", "grep", "list_source_pages", "read_file", "submit", "view_image", "view_pdf", "write_file"},
	},
	{
		Name: FixSystem, File: "latex_fix.system.md",
		MustMention: []string{"bash", "compile", "edit_file", "grep", "list_fonts", "read_file", "submit", "view_image", "view_pdf", "write_file"},
	},
	{
		// P60：子章节修复会话——工具集 = 转换会话减去 request_chapter_split
		// （已经划好的工作区不再重新划分），加上 submit。
		Name: ChildFixSystem, File: "latex_childfix.system.md",
		Vars: []string{"MAX_ROUNDS"},
		MustMention: []string{"bash", "compile", "doc_search", "edit_file", "grep", "list_source_pages",
			"read_file", "submit", "view_image", "view_pdf", "write_file"},
	},
	{
		Name: RescueSystem, File: "latex_rescue.system.md",
		Vars:        []string{"OUTPUT_LANGUAGE"},
		MustMention: []string{"read_session", "session_stats", "submit"},
	},
	{
		Name: VerifySystem, File: "latex_verify.system.md",
	},
	{
		Name: WatermarkSystem, File: "latex_watermark.system.md",
	},
	{
		Name: Img2TextSystem, File: "img2text.system.md",
		Vars: []string{"MAX_TOOL_CALLS", "OUTPUT_LANG"},
		// img2text 只出 Mermaid（外加表格/正文），LaTeX 矢量图由 档位1
		// 的作图会话负责。这段提示词曾被加上"用 latex 代码块画矢量图"
		// 的规则，模型于是产出 ```latex/TikZ，而 img2text 侧的解析与
		// 校验都处理不了（真实跑批 39/81 张因此报废）。这里钉住：这条
		// 提示词不得再提 LaTeX 绘图类型。
		ForbidMention: []string{"tikz", "pgfplots", "latex code block", "latex vector"},
	},
	{
		Name: TextOnlySystem, File: "img2text_textonly.system.md",
	},
	{
		Name: DedupeUser, File: "latex_dedupe.user.md",
		Vars: []string{"IMAGES"},
	},
	{
		Name: StyleUser, File: "latex_style.user.md",
		Vars:        []string{"MAIN_MD"},
		MustMention: []string{"doc_search", "list_source_pages", "read_file", "submit_style", "view_image"},
	},
	{
		Name: StylePilotSelectSystem, File: "latex_style_pilot_select.system.md",
		MustMention: []string{"doc_search", "list_source_pages", "pilot_spec", "read_file", "submit", "view_pdf"},
	},
	{
		Name: StylePilotSelectUser, File: "latex_style_pilot_select.user.md",
		Vars:        []string{"MAIN_MD"},
		MustMention: []string{"submit"},
	},
	{
		Name: StylePilotTrialSystem, File: "latex_style_pilot_trial.system.md",
		MustMention: []string{"compile", "submit", "view_pdf"},
	},
	{
		Name: StylePilotTrialUser, File: "latex_style_pilot_trial.user.md",
		Vars:        []string{"CLS", "PAGES"},
		MustMention: []string{"submit"},
	},
	{
		Name: StylePilotReviseUser, File: "latex_style_pilot_revise.user.md",
		Vars:        []string{"CLS", "PAGES"},
		MustMention: []string{"submit_style"},
	},
	{
		Name: ChaptersUser, File: "latex_chapters.user.md",
		Vars:        []string{"TOTAL_LINES", "GRANULARITY"},
		MustMention: []string{"grep", "submit_split"},
	},
	{
		Name: CheckerSystem, File: "latex_checker.system.md",
		Vars:        []string{"MAX_ROUNDS"},
		MustMention: []string{"grep", "read_file", "submit", "view_pdf"},
	},
	{
		Name: CheckerUser, File: "latex_checker.user.md",
		Vars:        []string{"CHAPTER_MD", "CHAPTER_TEX", "PARTS_DIR"},
		MustMention: []string{"grep", "read_file", "submit"},
	},
	{
		Name: FigureCheckSystem, File: "latex_figurecheck.system.md",
		Vars:        []string{"MAX_ROUNDS"},
		MustMention: []string{"submit"},
	},
	{
		Name: FigureCheckUser, File: "latex_figurecheck.user.md",
		Vars:        []string{"ORIGINAL", "REDRAWN"},
		MustMention: []string{"submit"},
	},
	{
		Name: ConvertUser, File: "latex_convert.user.md",
		Vars: []string{"CHAPTER_FILE", "TEX_PATH"},
	},
	{
		Name: StyleFixUser, File: "latex_stylefix.user.md",
		Vars:        []string{"CHAPTER_FILE", "ISSUES"},
		MustMention: []string{"compile", "edit_file", "submit"},
	},
	{
		Name: FinalReviewUser, File: "latex_finalreview.user.md",
		Vars:        []string{"PAGES_LINE", "CHAPTERS"},
		MustMention: []string{"bash", "compile", "edit_file", "list_source_pages", "read_file", "submit", "view_pdf"},
	},
	{
		Name: FigureUser, File: "latex_figure.user.md",
		Vars:        []string{"ORIGINAL_SIZE", "VIEW_BUDGET", "CONTEXT"},
		MustMention: []string{"compile", "write_file"},
	},
	{
		Name: Img2TextUser, File: "img2text.user.md",
		Vars: []string{"LINE", "UP_START", "DOWN_END", "UP", "DOWN", "CONTEXT", "MAX_UP", "MAX_DOWN"},
	},
}

// Templates returns the registry (for tests and tooling).
func Templates() []Template {
	out := make([]Template, len(registry))
	copy(out, registry)
	return out
}

// RetiredNames returns the retired tool/flag names no template may mention.
func RetiredNames() []string {
	out := make([]string, len(retiredNames))
	copy(out, retiredNames)
	return out
}

// Files lists the embedded template files (for the guard tests).
func Files() []string {
	entries, err := files.ReadDir("templates")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// Must returns the raw template text for name; it panics on an unknown name
// because a missing prompt is a programming error, not a runtime condition.
func Must(name string) string {
	text, err := Get(name)
	if err != nil {
		panic(err)
	}
	return text
}

// Get returns the raw template text for name.
func Get(name string) (string, error) {
	for _, t := range registry {
		if t.Name == name {
			b, err := files.ReadFile("templates/" + t.File)
			if err != nil {
				return "", fmt.Errorf("prompts: 读取模板 %s 失败: %w", t.File, err)
			}
			// 模板按文本文件惯例结尾带换行；提示词正文按原样使用，
			// 于是尾部换行在这里吃掉——这样编辑器/格式化加不加结尾换行
			// 都不会改变发给模型的正文。
			return strings.TrimRight(string(b), "\n"), nil
		}
	}
	return "", fmt.Errorf("prompts: 未知模板 %q（已知：%s）", name, strings.Join(names(), ", "))
}

// Render fills {KEY} placeholders. Keys are given without braces. A random
// placeholder that nobody supplies stays in the text on purpose: the guard
// test renders with the declared vars and fails if anything is left, which
// is how a forgotten placeholder is caught instead of reaching the model.
func Render(name string, vars map[string]string) string {
	text := Must(name)
	return Fill(text, vars)
}

// Fill substitutes {KEY} placeholders in an already-loaded text.
func Fill(text string, vars map[string]string) string {
	if len(vars) == 0 {
		return text
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		text = strings.ReplaceAll(text, "{"+k+"}", vars[k])
	}
	return text
}

// Placeholders returns every {NAME} token left in text (for guard tests).
func Placeholders(text string) []string {
	var out []string
	seen := map[string]bool{}
	for i := 0; i < len(text); i++ {
		if text[i] != '{' {
			continue
		}
		j := strings.IndexByte(text[i:], '}')
		if j < 0 {
			break
		}
		token := text[i+1 : i+j]
		if token == "" || strings.ContainsAny(token, " \n\t{}\",)") {
			i += j
			continue
		}
		allUpper := true
		for _, r := range token {
			if !(r >= 'A' && r <= 'Z') && r != '_' && !(r >= '0' && r <= '9') {
				allUpper = false
				break
			}
		}
		if allUpper && !seen[token] {
			seen[token] = true
			out = append(out, token)
		}
		i += j
	}
	sort.Strings(out)
	return out
}

func names() []string {
	var out []string
	for _, t := range registry {
		out = append(out, t.Name)
	}
	sort.Strings(out)
	return out
}
