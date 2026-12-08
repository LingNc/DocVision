package latex

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mineru-tools/internal/config"
	"mineru-tools/internal/img2text"
	"mineru-tools/internal/logger"
	"mineru-tools/internal/prompts"
	"mineru-tools/internal/session"
)

// ImagesOptions drives the level-2 image pipeline.
type ImagesOptions struct {
	Inline   bool // 档位1：矢量图内嵌 tikz 代码块而非 figures/*.pdf 资源
	TestMode bool
	Number   int
	Seed     string
	// Step filters the phases: "" (all), "classify", "process".
	Step string
	// SourceDir overrides paths.output_dir (defaults to it).
	SourceDir string
	// OutDir overrides paths.latex.output_dir (used by the level-1
	// book pipeline to place processed source inside its project dir).
	// When empty the workspace is <paths.latex_output>/<项目名>/ (see
	// resolveProjectDir).
	OutDir string
	// Project overrides the project name (--project). Default: the
	// book's 主题名 (main markdown base name, same as images/<主题>/).
	Project string
	// Files selects specific markdown files (base names with or
	// without .md, or paths). Empty = every *.md in SourceDir (batch).
	Files []string
	// Only 只重跑点名的图片（`<md名>::<图片引用路径>` 键，P53）：页面上的
	// 「重画这张图」。done 的条目也会被当成待处理（就是要重画），分类与
	// dedupe 两个阶段跳过——这张图的类别和分组早就定了，重画不该再动它们。
	Only []string
	// Verbose keeps per-image console output. Default (false) shows a
	// compact img2text-style progress line instead; details always go
	// to the log file.
	Verbose bool
}

// filterFiles keeps only the md files matching opts.Files (base-name
// match, with or without extension). Empty selection = no filtering.
func filterFiles(mdFiles []string, selected []string) []string {
	if len(selected) == 0 {
		return mdFiles
	}
	want := map[string]bool{}
	for _, f := range selected {
		f = filepath.Clean(f)
		want[f] = true
		want[strings.TrimSuffix(f, filepath.Ext(f))] = true
		want[filepath.Base(f)] = true
		want[strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))] = true
	}
	var out []string
	for _, f := range mdFiles {
		base := filepath.Base(f)
		if want[base] || want[strings.TrimSuffix(base, filepath.Ext(base))] || want[f] {
			out = append(out, f)
		}
	}
	return out
}

// FigureEnv carries the document context a figure session needs for
// cross-page merge decisions (neighbour images + their text).
type FigureEnv struct {
	DrawingMode string
	MDContent   string // full markdown of the current document
	CurrentImg  string // image path (as in markdown) being drawn
	ImagesDir   string // absolute images root for view_image
	MaxUp       int    // image_context expansion caps (from options.max_window_*)
	MaxDown     int
	OutputLang  string // {OUTPUT_LANG} placeholder value (options.output_language)
	// CurrentImgAbs is the absolute path of the source bitmap: the view
	// tool measures its printed size (mm/dpi) from the MinerU parse so the
	// model can keep the original scale.
	CurrentImgAbs string
	// ViewImageMax / ViewPDFMax / ViewWarnRatio: soft view budgets
	// (tools.view.*); 0 = no budget.
	ViewImageMax  int
	ViewPDFMax    int
	ViewWarnRatio float64
	// CheckFigure verifies the submitted render against the original bitmap
	// (latex.figure_check.enabled). It receives the path of a freshly
	// rasterised PNG of the submitted figure and returns (ok, problems);
	// nil = the check is off and the figure is accepted as-is.
	CheckFigure func(png string) (bool, string)
	// CheckRounds caps the fix loop (0 = one verification, no fix round).
	CheckRounds int
	// MinOverlap / MaxScaleDev 是 submit_figure 的数值门槛
	// （latex.figure_check，本图可用 fig_min_overlap 覆盖；<=0 表示这条不卡）。
	MinOverlap  float64
	MaxScaleDev float64
	// LiveThreshold 每次 submit 重读这张图的 fig_min_overlap（T316）：网页上改
	// 门槛当轮就生效，抬上去拦得住、降下来放得行。
	LiveThreshold func() (float64, bool)
	// CreditResume 允许"转录里的提交已被收下且成品在盘"时直接收账（T316）。
	// 只在成绩够得上这张图现在的门槛时为真（T318），否则继续跑会话把图改到达标。
	CreditResume bool
	// AcceptMinSubmits 是"尽力还原"的前置次数（<=0 = 不限）
	AcceptMinSubmits int
}

// renderPrompt fills the placeholders used by the built-in session
// prompts: {MAX_ROUNDS} (session tool budget) and {OUTPUT_LANG} (the
// configured output language). The prompts are plain strings, so an
// unsubstituted placeholder reaches the model verbatim — which is why the
// substitution itself lives in internal/prompts and is covered by guard
// tests there (every declared placeholder must be gone after rendering).
func renderPrompt(prompt string, tuning config.SessionTuning, lang string) string {
	if prompt == "" {
		return ""
	}
	if lang == "" {
		lang = "Chinese"
	}
	return prompts.Fill(prompt, map[string]string{
		"OUTPUT_LANG": lang,
		"MAX_ROUNDS":  strconv.Itoa(session.EffectiveToolRounds(tuning)),
	})
}

// outputLang is the configured {OUTPUT_LANG} value (default Chinese).
func (r *Runner) outputLang() string {
	if r.cfg == nil || r.cfg.Options.OutputLanguage == "" {
		return "Chinese"
	}
	return r.cfg.Options.OutputLanguage
}

// imageProgress is the per-image persisted state (断点续传).
type imageProgress struct {
	Key               string   `json:"key"`
	MDName            string   `json:"md"`
	ImgPath           string   `json:"img"`
	Class             string   `json:"class,omitempty"`
	Label             string   `json:"label,omitempty"`
	Reason            string   `json:"class_reason,omitempty"`
	Status            string   `json:"status"` // classified | done | error
	Content           string   `json:"content,omitempty"`
	TikzCode          string   `json:"tikz_code,omitempty"`
	FigDrawingMode    string   `json:"fig_drawing_mode,omitempty"`
	FigLanguage       string   `json:"fig_source_language,omitempty"`
	FigContainsRaster bool     `json:"fig_contains_raster,omitempty"`
	FigPDF            string   `json:"figure_pdf,omitempty"`
	FigPNG            string   `json:"figure_png,omitempty"`
	FigSVG            string   `json:"figure_svg,omitempty"`
	Kept              bool     `json:"original_kept,omitempty"`
	SVGFail           bool     `json:"svg_failed,omitempty"`         // vector ok but dvisvgm failed (degraded to PNG/PDF link)
	Styled            bool     `json:"styled,omitempty"`             // styled-text image (needs book-level restyle)
	StyleNote         string   `json:"style_note,omitempty"`         // what the styling looks like
	Absorbed          bool     `json:"absorbed,omitempty"`           // cross-page continuation merged into an earlier figure
	MergedRefs        []string `json:"merged_refs,omitempty"`        // refs absorbed by THIS combined figure
	EquivalentTo      string   `json:"equivalent_to,omitempty"`      // verified canonical task key; never an absorbed ref
	DedupeChecked     bool     `json:"dedupe_checked,omitempty"`     // AI reviewed (including rejected members)
	DedupeLeaderHash  string   `json:"dedupe_leader_hash,omitempty"` // source bytes at time of equivalence verification
	DedupeSourceHash  string   `json:"dedupe_source_hash,omitempty"` // invalidates verdict if original bytes change
	DedupeVersion     string   `json:"dedupe_version,omitempty"`
	SharedTex         string   `json:"shared_tex,omitempty"` // raw reusable body (not standalone)
	Error             string   `json:"error,omitempty"`
	// FigMinOverlap 是这张图的提交门槛覆盖值（0 = 用 latex.figure_check 的全局值，
	// 负数是"这张图不卡门槛"）：网页上逐图可改（T307）。
	FigMinOverlap float64 `json:"fig_min_overlap,omitempty"`
	// FigBestOverlap / FigAcceptAsIs / FigAcceptNote：最近一次提交的门槛成绩，
	// 以及"达不到阈值但已尽力"的粘性标记——标记为真时不再自动重画，只有
	// 手动点重画（role=vector）才会动它。
	FigBestOverlap float64 `json:"fig_best_overlap,omitempty"`
	// FigScaleDev 是那次成绩对应的宽高尺寸偏差（0 = 没量过）。门槛的第二条
	// 判据靠它，页面上也把"上次 18.4% · 尺寸偏差 39%"一起显示（T307 补记）。
	FigScaleDev float64 `json:"fig_scale_dev,omitempty"`
	// FigScoreBackfilled 表示这次成绩是**事后本地补算**的（升级前就画好的图没有
	// 成绩记录，补算不花模型 token）。补算出来的成绩只用于展示与"按图设阈值
	// 后自动重判"，不会因为全局门槛一调就把老图全退回重画。
	FigScoreBackfilled bool   `json:"fig_score_backfilled,omitempty"`
	FigAcceptAsIs      bool   `json:"fig_accept_as_is,omitempty"`
	FigAcceptNote      string `json:"fig_accept_note,omitempty"`
	// FigRequeued 记下"这张图是被逐图门槛踢回重画的"（T316）：人再把门槛放宽到
	// 成绩之上时，网页据此把这条排队撤回，不必白画一遍。截断/手动重画不写它。
	FigRequeued string `json:"fig_requeued,omitempty"`
	// FallbackReason 是这张图为什么以原图交付（P64）：状态只说明"没画出成品"，
	// 核对时要能看出是工具链缺失、模型没通过校验，还是接口/会话出了问题。
	FallbackReason string `json:"fallback_reason,omitempty"`
}

// mdFile caches one scanned markdown file.
type mdFile struct {
	name    string
	content string
	lines   []string
	starts  []int
}

// task is one unique image (with all its occurrences) in one md file.
type task struct {
	mdName  string
	imgPath string
	lineIdx int
	offsets [][2]int
}

func (t *task) key() string { return t.mdName + "::" + t.imgPath }

// Runner owns the shared dependencies of the latex pipelines.
type Runner struct {
	cfg     *config.Config
	log     *logger.Logger
	comp    *Compiler
	clients map[string]*session.Client
	models  map[string]config.ModelConfig

	// cfgMu guards the lazily-filled clients/models maps: chapter conversion
	// and image processing run concurrently, and a map write during a map
	// read fatals the whole process (T14: "fatal error: concurrent map
	// writes" out of clientFor). clientFor and modelOf are the only doors.
	cfgMu sync.Mutex

	// noChapterGate 只给测试：跳过"编译成功 + 看过 PDF"的提交门禁（那条
	// 门禁要真跑 xelatex，单测里既慢又需要 TeX 环境）。生产路径恒为 false。
	noChapterGate bool
	wm            *WatermarkMemory // 水印工作记忆（流程开始时检测，贯穿所有会话）
	inline        bool             // 档位1 inline 模式：tikz 代码直接内嵌进 markdown
	docIndex      *DocIndex        // 原始文档只读索引（doc_search/原书页面）
	docPages      *pageIndex       // 与索引对齐的全局页表（水印采样/索引对齐）
	docIndexStamp string           // 上次建索引时的 md 指纹（幂等重建用）
	projDir       string           // 项目根（project 挂载点，只读）
	pdfView       *pdfView         // 原书 PDF 的最小视图（source 挂载点，只读）
	projView      string           // 项目的最小只读视图（project 挂载点）

	// lastSplitError remembers the latest split validation failure so
	// the chapter session can be re-prompted with a concrete reason.
	lastSplitError string

	// python is the shared Python environment handed to session bash
	// (tools.python): created once per run, prepared on the host
	// (venv creation + configured packages) before the first session.
	python     *PythonEnv
	pythonOnce sync.Once

	// 阶段槽位（T179）：转换与核对各有自己的池子，跨整棵递归树共享（不是每个
	// 父节点一份）。核对会话读 PDF/原书页、转换会话写 .tex，混在一个池里会让
	// 核对排在一个慢转换后面——用户口径是"两个阶段的并发独立，不能放一起算"。
	convertSlotsOnce sync.Once
	// convertSlots 按**任务创建顺序**派发（见 slots.go）：只用 channel 的 FIFO
	// 会让晚创建的顶层会话一直插队，早期子树的孙节点饿在队尾（P60 收尾）。
	convertSlots     *slotSem
	convertSeq       atomic.Int64 // 章节任务的创建顺序戳（越小创建越早）
	checkerSlotsOnce sync.Once
	checkerSlots     chan struct{}
	// chapterSlots 是其余阶段（样式修复 / 整合以外的零散会话 / 提交提醒）共用的
	// 通用池子，仍然是 latex.concurrency。
	chapterSlotsOnce sync.Once
	chapterSlots     chan struct{}

	// consoleVerbose mirrors the book-run --verbose flag: when false
	// (compact mode) the convert phase shows a single [convert k/N]
	// progress line instead of streaming every session event.
	consoleVerbose bool

	// onlyChapters 是 `--only` 指定的章节（P53）：只跑这些章，并且每一章都
	// 强制重转（归档旧尝试、分配新尝试号）。
	onlyChapters map[string]bool
	// retryAttempt 记录"这一章这一次要写第几号尝试"（P53）：由 --only 或网页
	// 重试队列在批次开始前填好，convertOneChapter 读它决定转录文件名。
	// 只在批次之间写、批次内部只读，所以不需要锁。
	retryAttempt map[string]int
	// retryCheckerAttempt 记录"这一章这一次要写第几号核对尝试"（P53）：重新核对
	// 不动产物，只换核对转录。写读时机同 retryAttempt。
	retryCheckerAttempt map[string]int
	// retryNotes 是重试原因（写进新尝试的转录，事后对得上）。
	retryNotes map[string]string
	// busyMu/chapterBusy 标记"这一章现在有会话在跑"（P53 阶段二）：主流程的并发批与
	// 运行期的重试派发共用它，同一章不会被跑两遍（派发发现忙就把请求留在
	// 队列里，等下一次 tick）。
	busyMu      sync.Mutex
	chapterBusy map[string]*sync.Mutex
	// continueFlag 标记"这一章是人手动推下去的"（P53 阶段二）：不插任何内容，
	// 只保证那条会话真的再跑一轮（否则上次已 submit 时会被 replay 收账跳过）。
	continueFlag map[string]bool
	// retryWatcher 是运行期消费 work/retry 队列的那条 goroutine（P53 阶段二）：不等
	// 阶段边界、也不用重启进程，排上就能进并发队列。
	retryWatcherStop chan struct{}
	retryWatcherWG   sync.WaitGroup
	// retryWarned 让"请求还在排队"的提示每个请求文件只打一次。
	retryWarned map[string]bool
	// retryBusySince/retryBusyLogged 支撑"这一章还有会话在跑"那条日志（T232）：每个
	// 请求文件记下第一次被跳过与上次打日志的时间，好说清"等了多久"，又不至于
	// 每 2 秒刷一行。
	retryBusySince  map[string]time.Time
	retryBusyLogged map[string]time.Time
	// vectorMu 串行化"逐图重画"与 images 阶段（P53）：两者都写
	// source/progress_items 与 source/*.md，同时跑会把进度文件写花。
	vectorMu sync.Mutex
	// imagesSrcDir 是本次运行 images 阶段扫的原始 md 目录（重画一张图时要
	// 回到同一份原始 md 重扫，不能用已经被重写过的项目 md）。
	imagesSrcDir string
	// rescueQueued 记录"这条转录已经被复盘排进重试队列"（P61/C）。判 truncate
	// 之后那一章仍按失败收尾，但界面要显示的是"等待并发槽"（队列马上会重跑
	// 它），所以调用方写失败终态前先看这个标记、把 error 换成 queued。
	// 键 = 转录绝对路径；每次进复盘前清掉，上一轮的标记不会漏过来。
	rescueQueuedMu sync.Mutex
	rescueQueued   map[string]bool
}

// phaseNote returns a console printer for phase-level progress notes.
// In compact mode (book run without --verbose) it prints directly to
// stdout — the logger is quiet then, so this is the only way phase
// progress stays visible. In verbose mode it is a no-op (the logger
// already streams everything).
func (r *Runner) phaseNote() func(format string, a ...any) {
	if r.consoleVerbose {
		return func(string, ...any) {}
	}
	return func(format string, a ...any) {
		// PrintConsole ends the live progress line, prints, and redraws it.
		// Writing to stdout directly (the old code) put the note ON TOP of
		// the session's live line when the note was emitted while that line
		// was still active — the real output read
		// "[chapters] 轮次 6 · 工具调用 9 · 已用 1m18s[chapters] 划分完成: 3 章".
		r.log.PrintConsole(fmt.Sprintf(format, a...))
	}
}

// NewRunner builds the shared runner (clients resolved per registry
// key with fallback to the top-level ai block).
func NewRunner(cfg *config.Config, log *logger.Logger) *Runner {
	// 原图尺寸测量要靠 MinerU 解析（content_list/layout）把位图换算成 mm；
	// 会话看的是拷进项目的位图，只有知道 mineru_output 在哪才找得到解析。
	SetImageParseRoot(cfg.Paths.MineruOutput)
	comp := NewCompiler(cfg.Latex.Compile)
	comp.fontsDir = cfg.Paths.Fonts // 项目字体目录对编译可见（TEXINPUTS/OSFONTDIR）
	return &Runner{
		cfg:     cfg,
		log:     log,
		comp:    comp,
		clients: map[string]*session.Client{},
		models:  map[string]config.ModelConfig{},
	}
}

// keepTemp reports whether temporary work directories survive the run:
// latex.keep_temp_dirs, or any debug logging (--debug / log_level: debug).
func (r *Runner) keepTemp() bool {
	return r.cfg.Latex.KeepTempDirsEnabled() || r.log.DebugEnabled()
}

// keepRecords reports whether session transcripts survive after a
// session succeeds: latex.keep_session_records, or any debug logging.
func (r *Runner) keepRecords() bool {
	return r.cfg.Latex.KeepSessionRecordsEnabled() || r.log.DebugEnabled()
}

// tempDir creates a temporary work directory INSIDE the project
// (<proj>/work/temp/<name>) instead of /tmp: it sits next to the rest of
// the run so it can be inspected, and whether it is deleted afterwards
// depends on keepTemp(). The returned cleanup function is safe to call
// more than once.
// tempDirKeep 与 tempDir 相同，但**不**清掉已存在的目录（T283）：上一轮块
// 修复会话被打断时，它工作区里的章节副本（连同已经改过的地方）还在，重建时
// 直接接着用，不能一键清空把进度抹掉。
func (r *Runner) tempDirKeep(proj, name string) (string, func(), error) {
	dir := filepath.Join(proj, "work", "temp", name)
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		cleanup := func() {
			if r.keepTemp() {
				r.log.Log(0, "[temp] 保留临时工作目录:", dir)
				return
			}
			_ = os.RemoveAll(dir)
		}
		return dir, cleanup, nil
	}
	return r.tempDir(proj, name)
}

func (r *Runner) tempDir(proj, name string) (string, func(), error) {
	root := filepath.Join(proj, "work", "temp")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", func() {}, err
	}
	dir := filepath.Join(root, name)
	if err := os.RemoveAll(dir); err != nil {
		return "", func() {}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", func() {}, err
	}
	cleanup := func() {
		if r.keepTemp() {
			r.log.Log(0, "[temp] 保留临时工作目录:", dir)
			return
		}
		_ = os.RemoveAll(dir)
	}
	return dir, cleanup, nil
}

// pythonEnv returns the run's shared Python environment (nil when
// tools.python.enabled is false). Prepared once, on the host: the
// sandbox has no network, so nothing about Python can be fixed from
// inside a session.
func (r *Runner) pythonEnv(proj string) *PythonEnv {
	r.pythonOnce.Do(func() {
		report := ""
		if proj != "" {
			report = filepath.Join(proj, "work", "python")
		}
		r.python = NewPythonEnv(r.cfg.PythonConfig(), report, r.log)
		if r.python != nil {
			r.python.Prepare()
		}
	})
	return r.python
}

// sessionBashTemp creates the scratch directory a session's sandboxed
// bash sees as /tmp. It lives inside the project (<proj>/work/temp/
// bash_<name>) so it can be inspected next to the rest of the run, it
// PERSISTS across that session's bash calls (a per-call tmpfs silently
// deleted files between calls), and it is removed when the session ends
// unless latex.keep_temp_dirs / debug keeps it.
func (r *Runner) sessionBashTemp(proj, name string) (string, func()) {
	if proj == "" {
		return "", func() {}
	}
	dir, cleanup, err := r.tempDir(proj, name)
	if err != nil {
		r.log.LogWarning(0, "[bash] 会话临时目录创建失败，/tmp 退回会话内 tmpfs:", err)
		return "", func() {}
	}
	return dir, cleanup
}

// keepSessionFile deletes a session transcript unless records are kept.
// noChapterGate 关掉"提交前必须编译成功并看过 PDF"的门禁。**只给测试用**：
// 那条门禁要真跑 xelatex，而单元/集成测试用假模型、机器上也不一定有 TeX。
// 生产路径永远不设置它（见 submitGate）。
func (r *Runner) submitGate(work, base, chapterMD string) *chapterGate {
	if r.noChapterGate {
		return nil
	}
	g := &chapterGate{WorkRoot: work, Base: base, ChapterMD: chapterMD}
	// 没有 source 挂载点（原书 PDF 视图还没就绪 / 这本书没有 MinerU 中间产物）
	// 时，"至少对照 2–4 页原书"这一条永远不可能满足：会话拿到的是
	// `未知挂载点 "source"`，看不了原书，门禁却一直拿它拒。真实现场里就是
	// 这样把会话逼进"复盘 → 截断 → 还是过不去"的死循环的。放宽这一条，
	// 但留一行告警——放宽不等于装作没发生。
	g.NoSourceMount = len(r.sourceMounts()) == 0
	if g.NoSourceMount {
		g.Warn = func(msg string) { r.log.LogWarning(0, "[gate]", base, msg) }
	}
	return g
}

// sourceMounts 返回原书 PDF 视图能给会话的几个挂载点（视图没就绪时是空的）。
// 会话的 source 挂载点与 list_source_pages/doc_search 都来自同一个 pdfView，
// 所以它是"这次会话能不能对照原书"的唯一判据。
func (r *Runner) sourceMounts() []Mount {
	if r.pdfView == nil {
		return nil
	}
	return r.pdfView.Mounts()
}

func (r *Runner) keepSessionFile(path string) {
	if r.keepRecords() {
		r.log.Log(0, "[session] 保留会话记录:", path)
		return
	}
	_ = os.Remove(path)
}

func (r *Runner) clientFor(name string) *session.Client {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	if c, ok := r.clients[name]; ok {
		return c
	}
	mc, _ := r.cfg.ResolveModel(name)
	c := session.NewClient(mc)
	c.SetLogger(r.log)
	r.clients[name] = c
	r.models[name] = mc
	return c
}

// modelOf reads the resolved model config for name (zero value when the
// name was never resolved through clientFor). All direct r.models reads
// go through here so concurrent clientFor writes cannot race them (T14).
func (r *Runner) modelOf(name string) config.ModelConfig {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	return r.models[name]
}

// hasModel reports whether name has been resolved already (T14: guarded
// existence check for callers that only probe, e.g. figure-check fallback).
func (r *Runner) hasModel(name string) bool {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	_, ok := r.models[name]
	return ok
}

// RunImages executes the level-2 pipeline: classify every image, then
// process per class (text extraction / TikZ vectorisation / keep
// raster), finally rebuild the markdown files under
// <paths.latex_output>/<项目名>/ (or opts.OutDir when the level-1 book
// pipeline nested the call, or the output root itself for legacy
// single-project layouts — see resolveProjectDir).
func (r *Runner) RunImages(opts ImagesOptions) error {
	cfg := r.cfg
	r.inline = opts.Inline
	srcDir := opts.SourceDir
	if srcDir == "" {
		srcDir = cfg.Paths.OutputDir
	}

	// Scan markdown files first: the git-style project name is derived
	// from them (主题名), and the workspace must be resolved before any
	// output directory is created.
	r.imagesSrcDir = srcDir
	mdFiles, err := filepath.Glob(filepath.Join(srcDir, "*.md"))
	if err != nil {
		return err
	}
	sort.Strings(mdFiles)
	mdFiles = filterFiles(mdFiles, opts.Files)
	if len(mdFiles) == 0 {
		return fmt.Errorf("没有匹配的 markdown 文件（指定文件请用: docvision latex <文件名.md> ...）")
	}

	outDir := opts.OutDir
	if outDir == "" {
		// 独立档位2：工作区是 <paths.latex_output>/<项目名>/。档位1 会把
		// OutDir 指到 <proj>/source，此时项目根已由 RunBook 决定。
		proj, err := r.useProjectDir(cfg.Paths.LatexOutput, opts.Project, projectSourceName(srcDir, mdFiles), 2)
		if err != nil {
			return err
		}
		outDir = proj
	}
	for _, d := range []string{outDir, filepath.Join(outDir, "figures"),
		filepath.Join(outDir, "images"), filepath.Join(outDir, "tikz"),
		filepath.Join(outDir, "progress_items")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}

	compErr := r.comp.DrawingAvailable(cfg.Latex.DrawingMode)
	if compErr != nil {
		r.log.LogWarning(0, "LaTeX 工具链不可用，vector 图像将回退为保留原图:", compErr)
	}

	mdCache := map[string]*mdFile{}
	tasks := map[string]*task{}
	refCount := 0
	for _, mdf := range mdFiles {
		data, err := os.ReadFile(mdf)
		if err != nil {
			r.log.LogWarning(0, "读取失败", mdf, err)
			continue
		}
		content := string(data)
		lines := strings.Split(content, "\n")
		starts := make([]int, len(lines)+1)
		for i, l := range lines {
			starts[i+1] = starts[i] + len(l) + 1
		}
		name := filepath.Base(mdf)
		mdCache[name] = &mdFile{name: name, content: content, lines: lines, starts: starts}
		matches := imageRefRe.FindAllStringSubmatchIndex(content, -1)
		refCount += len(matches)
		r.log.Log(0, "  ", name+":", strconv.Itoa(len(matches)), "images")
		for _, m := range matches {
			imgPath := content[m[2]:m[3]]
			key := name + "::" + imgPath
			off := [2]int{m[0], m[1]}
			if t, ok := tasks[key]; ok {
				t.offsets = append(t.offsets, off)
				continue
			}
			tasks[key] = &task{
				mdName: name, imgPath: imgPath,
				lineIdx: findLineIdx(starts, m[0]),
				offsets: [][2]int{off},
			}
		}
	}
	all := make([]*task, 0, len(tasks))
	for _, t := range tasks {
		sort.Slice(t.offsets, func(i, j int) bool { return t.offsets[i][0] < t.offsets[j][0] })
		all = append(all, t)
	}
	r.log.Log(0, "Total image refs:", strconv.Itoa(refCount), "| unique tasks:", strconv.Itoa(len(all)))
	if n, missing := linkProjectImages(outDir, r.cfg.Paths.ImagesDir, all); n > 0 || missing > 0 {
		line := "  图片已铺到项目 source 树: " + strconv.Itoa(n) + " 个"
		if missing > 0 {
			line += "（源文件缺失 " + strconv.Itoa(missing) + " 个）"
		}
		r.log.Log(0, line)
	}

	// Load progress.
	progDir := filepath.Join(outDir, "progress_items")
	prog := map[string]*imageProgress{}
	loadProgress(progDir, prog)
	r.migrateProgress(prog, progDir, outDir)

	// 阈值提高之后，以前"交过"的图要重判一次（T307）：成绩当时就记在
	// fig_best_overlap 里，不需要重新画一遍才知道达不达标。低于当前门槛的
	// 退回未分类、重新排队；"尽力还原"接受过的、以及没有成绩记录的老图不动。
	// 升级前画好的图没有成绩记录：先用本地比对补算一遍（不花模型 token），
	// 这样"按图设阈值让它继续画"才有依据，页面上也看得见上次差多少。
	if n, err := backfillFigureScores(outDir, r.cfg.Paths.ImagesDir, prog, progDir); err != nil {
		r.log.LogWarning(0, "[figure] 补算历史成绩时出错（跳过，不影响本次运行）:", err)
	} else if n > 0 {
		r.log.Log(0, "[figure] 给", strconv.Itoa(n), "张升级前画好的图补算了成绩（本地比对，未调用模型）")
	}
	if n := requeueBelowThreshold(prog, progDir, r.cfg.Latex.FigureCheck.MinOverlap, r.cfg.Latex.FigureCheck.MaxScaleDev); n > 0 {
		r.log.LogWarning(0, "[figure] 有", strconv.Itoa(n), "张图上次的成绩低于当前门槛，退回重新画（想放过某张就给它 fig_accept_as_is，或单独设 fig_min_overlap）")
	}

	onlySet := map[string]bool{}
	for _, k := range opts.Only {
		if k = strings.TrimSpace(k); k != "" {
			onlySet[k] = true
		}
	}
	pending := make([]*task, 0, len(all))
	for _, t := range all {
		if len(onlySet) > 0 {
			if onlySet[t.key()] {
				// 点名重画（--only / 网页"重画这张"）是人说了算：连"尽力还原
				// 接受过"的粘性标记也一并清掉，这一张照跑（T307）。
				if p := prog[t.key()]; p != nil && (p.FigAcceptAsIs || p.FigAcceptNote != "") {
					p.FigAcceptAsIs, p.FigAcceptNote = false, ""
					saveProgress(progDir, p)
				}
				pending = append(pending, t) // 点名重画：done 也要再跑一遍
				delete(onlySet, t.key())
			}
			continue
		}
		if p, ok := prog[t.key()]; ok && p.Status == "done" {
			continue
		}
		pending = append(pending, t)
	}
	if len(onlySet) > 0 {
		// 点名的图不在这次扫描里：多半是原始 md 目录不对（项目 md 已经被
		// 重写成 \input{tikz}，扫不出图片引用了），明确报出来而不是静默跳过。
		var keys []string
		for k := range onlySet {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return fmt.Errorf("找不到要重画的图 %s（原始 md 目录: %s）", strings.Join(keys, ", "), srcDir)
	}
	if opts.TestMode {
		pending = sampleTasks(pending, opts.Number, opts.Seed, r.log)
	}
	r.log.Log(0, "Already done:", strconv.Itoa(len(all)-len(pending)), "| to process:", strconv.Itoa(len(pending)))

	// Default console behaviour mirrors img2text: one compact progress
	// line per phase; every detail line goes to the log file only.
	verbose := opts.Verbose
	// Restore the PREVIOUS quiet state: RunBook already silenced the
	// console for its compact phase lines, and hard-coding SetQuiet(false)
	// here re-enabled info-level output for every later phase (style,
	// chapters, convert, assemble), which is what leaked session internals
	// into the terminal.
	prevQuiet := r.log.Quiet()
	if !verbose {
		r.log.SetQuiet(true)
		defer r.log.SetQuiet(prevQuiet)
	}

	// Phase 1: classification.
	// 点名重画只跑 process：类别与分组都定了，重跑分类既浪费请求又会把
	// 这张图归到别的类里去。
	onlyRun := len(opts.Only) > 0
	if !onlyRun && (opts.Step == "" || opts.Step == "classify") {
		// 水印工作记忆：最先检测（全览页 + md 统计），结果贯穿全部会话。
		if r.cfg.Latex.RemoveWatermark {
			var samples []watermarkSample
			for name, mf := range mdCache {
				samples = append(samples, watermarkSample{name: name, content: mf.content})
			}
			sort.Slice(samples, func(i, j int) bool { return samples[i].name < samples[j].name })
			r.detectWatermarkPhase(samples)
		}
		// T306：分类没做完就停在这里——不带着"没分类的图"进 process，
		// 也不在下次启动时把它们当已分类跳过。
		if err := r.classifyPhase(pending, mdCache, prog, progDir, verbose); err != nil {
			if !verbose {
				r.log.SetQuiet(false)
			}
			return err
		}
	}
	if opts.Step == "classify" {
		if !verbose {
			r.log.SetQuiet(false)
		}
		r.log.Log(0, "classify step finished.")
		return nil
	}

	// 档位1：分类完成后、逐图作图前再核对相似图；档位2原有流程不变。
	// 点名重画跳过 dedupe（分组不动），但要把这张图自己的成品铺进去。
	if r.inline {
		if !onlyRun {
			r.motifDedupePhase(all, prog, progDir, outDir)
		}
		applyMotifArtifacts(pending, prog, progDir, outDir)
	}
	// Phase 2: per-class processing.
	if err := r.processPhase(pending, mdCache, prog, progDir, outDir, compErr, verbose); err != nil {
		return err
	}
	// T289：这一轮没跑完的图（被接口掐断、某张真失败）不许悄悄滑过去——档位1
	// 的 .tex 就是从这些成品长出来的，缺一张图照样能编译，等到组装才发现就晚了。
	if r.inline && !onlyRun {
		if left := unfinishedImageKeys(prog); len(left) > 0 {
			shown := left
			if len(shown) > 5 {
				shown = shown[:5]
			}
			return fmt.Errorf("逐图作图没有全部完成：还有 %d 张图没有成品（%s%s）。修好接口/额度后重跑即可从这些图继续；核对页能看到每张的状态",
				len(left), strings.Join(shown, ", "), map[bool]string{true: " 等", false: ""}[len(left) > len(shown)])
		}
	}
	if r.inline {
		if onlyRun {
			applyMotifArtifacts(pending, prog, progDir, outDir)
		} else {
			applyMotifArtifacts(all, prog, progDir, outDir)
			r.clearUnresolvedMotifLinks(all, prog, progDir)
			materializeSharedMotifTeX(all, prog, progDir, outDir)
		}
	}

	if !verbose {
		r.log.SetQuiet(prevQuiet)
	}
	// Phase 3: rebuild markdown.
	return r.rebuildPhase(mdCache, prog, outDir)
}

func findLineIdx(starts []int, pos int) int {
	for i := 0; i < len(starts)-1; i++ {
		if starts[i] <= pos && pos < starts[i+1] {
			return i
		}
	}
	return len(starts) - 1
}

// ------------------------------------------------------------------
// live console progress
// ------------------------------------------------------------------

// liveProgress repaints ONE line of the logger's live block. The text
// callback is called under the owner's own lock state (it must lock its
// counters itself), and a ticker re-renders every few seconds so a line
// never freezes at its 0/N start value while long sessions run — a frozen
// "running: 0" looked like a counter bug.
//
// It used to write to stdout itself ("\r" + clear, or whole lines in a
// pipe), i.e. it was a second, independent owner of the terminal cursor
// next to the sessions' own live lines. Two owners redrawing one row is
// exactly what the user saw as overlapping progress lines; every phase
// line is now a ROW of the logger's block instead, so nothing can clobber
// anything else.
type liveProgress struct {
	log  *logger.Logger
	row  *logger.LiveRow
	text func() string
	stop chan struct{}
	// done is closed by the ticker goroutine; Close waits for it so an
	// already-started repaint cannot land after the line was finalized.
	done chan struct{}
	once sync.Once
	mu   sync.Mutex
	// last is the most recent text actually shown; Close leaves it in the
	// scrollback as a normal line (the live row itself disappears).
	last string
}

// newLiveProgressRow starts the live row `id` fed by `text`. The ticker
// runs at 5s: the text already carries an elapsed-time field, so the row
// never looks frozen.
func newLiveProgressRow(log *logger.Logger, id string, text func() string) *liveProgress {
	p := &liveProgress{log: log, row: log.LiveRow(id), text: text,
		stop: make(chan struct{}), done: make(chan struct{})}
	p.render()
	go func() {
		defer close(p.done)
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-t.C:
				p.render()
			}
		}
	}()
	return p
}

func (p *liveProgress) render() {
	if p == nil || p.text == nil {
		return
	}
	line := p.text()
	if line == "" {
		return
	}
	p.mu.Lock()
	p.last = line
	p.mu.Unlock()
	p.row.Set(line)
}

// Close stops the ticker and finalizes the line: the live row is removed
// and its last text is left behind as an ordinary line (so pipes and the
// terminal scrollback both keep the phase's final state exactly once).
// Close is the ONLY place that terminates a phase line.
func (p *liveProgress) Close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		close(p.stop)
		<-p.done // 汇合：正在重画的那一帧必须先画完，否则会画在定格行之后
		p.mu.Lock()
		line := p.last
		p.mu.Unlock()
		p.row.Finalize(line)
	})
}

// scrollbackLine prints a line that must survive a phase (used by callers
// that keep their own final summary).
func (p *liveProgress) scrollbackLine(line string) {
	if p == nil || line == "" {
		return
	}
	p.log.PrintConsole(line)
}

// classifyProgressText / processProgressText render the compact phase
// lines of a level-1 run. `done` and `total` are about THIS RUN only:
// the resumed baseline is reported once on the "Already done" line, not
// folded into the progress numbers (folding it in made a resumed run
// open at [8874/9062] 97.93% while 396 images were left).
func classifyProgressText(done, total, failed, running int) string {
	pct := 0.0
	if total > 0 {
		pct = float64(done) * 100.0 / float64(total)
	}
	return fmt.Sprintf("[classify %d/%d] %.2f%% (failed: %d, running: %d)", done, total, pct, failed, running)
}

// processProgressText 的 done 是"真画出来了"，errors 是真失败（下一轮会重试），
// fallback 是"以原图交付"（TikZ 没过，或接口/会话错误后保留原图）。两者不能互相
// 冒充：接口错误曾经被算进 errors，fallback 恒为 0（T262）。
func processProgressText(done, total, ok, errors, fallback, raster, running int) string {
	pct := 0.0
	if total > 0 {
		pct = float64(done) * 100.0 / float64(total)
	}
	if ok < 0 {
		ok = 0
	}
	return fmt.Sprintf("[process %d/%d] %.2f%% (done: %d, errors: %d, fallback: %d, raster: %d, running: %d)",
		done, total, pct, ok, errors, fallback, raster, running)
}

// classifyPhase starts here
// ------------------------------------------------------------------
// phase 1: classification
// ------------------------------------------------------------------

func (r *Runner) classifyPhase(pending []*task, mdCache map[string]*mdFile,
	prog map[string]*imageProgress, progDir string, verbose bool) error {

	conc := r.cfg.Latex.Concurrency
	if conc <= 0 {
		conc = 3
	}
	tidPool := make(chan int, conc)
	for i := 1; i <= conc; i++ {
		tidPool <- i
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	// 进度只统计本次要处理的部分："Already done: N | to process: M" 那行
	// 已经把断点续传的基数说过一次，混进进度线会让续跑一上来就 97.93%
	// （用户："只看这次的 to process"）。
	total, done, failed, running := 0, 0, 0, 0
	// T306：分类失败必须留账并让这一阶段停下。以前失败会被写成
	// class=raster（label=unclassified），等于把"没看懂/没连上"永久固化成
	// "这张图本来就是位图"——既不会重试也不会重画，跟真的位图分不开。
	var fails []*imageProgress
	var progLive *liveProgress
	progress := func() {
		if progLive != nil {
			progLive.render()
		}
	}

	// 水印图片引用：直接预标记 absorbed（重建时删除引用），
	// 不消耗任何 AI 会话，后续也不会重复处理。
	if r.wm != nil && len(r.wm.ImageRefs) > 0 {
		wmSet := map[string]bool{}
		for _, ref := range r.wm.ImageRefs {
			wmSet[strings.TrimSpace(ref)] = true
		}
		var kept []*task
		for _, t := range pending {
			if wmSet[t.imgPath] {
				pp := prog[t.key()]
				if pp != nil && pp.Status != "done" {
					pp.Status = "done"
					pp.Absorbed = true
					pp.Error = ""
					saveProgress(progDir, pp)
					r.log.Log(0, "[watermark] 跳过水印图片:", t.imgPath)
				}
				continue
			}
			kept = append(kept, t)
		}
		pending = kept
		total = len(pending)
	}

	// 只对尚未分类的任务调用分类会话（fallback 重试等已带 Class
	// 的条目直接进 process，不再重复分类，进度计数也不虚报）。
	toClassify := make([]*task, 0, len(pending))
	for _, t := range pending {
		if classifyNeeded(prog[t.key()]) {
			toClassify = append(toClassify, t)
		}
	}
	total = len(toClassify)
	if total == 0 {
		// 续跑时 pending 都已有分类结果：显示分类阶段已完成，而非创建
		// 错误的 0/N live 行；待处理总数仍由后续 process 行独立统计。
		n := len(pending)
		line := fmt.Sprintf("[classify %d/%d] 100.00%% (failed: 0, running: 0) done", n, n)
		r.log.PrintConsole(line)
		r.log.Log(0, "[classify] 已分类，跳过模型请求；待处理", strconv.Itoa(n), "张")
		return nil
	}
	r.log.Log(0, "[classify] 待分类", strconv.Itoa(total), "张，并发", strconv.Itoa(conc), "（latex.concurrency）")
	progLive = newLiveProgressRow(r.log, "classify", func() string {
		if verbose {
			return ""
		}
		mu.Lock()
		d, f, rn := done, failed, running
		mu.Unlock()
		return classifyProgressText(d, total, f, rn)
	})
	defer progLive.Close()
	// 第一张完成之前即显示 0/N，N 只包括尚未分类的任务。
	progress()
	client := r.clientFor(r.cfg.Latex.ClassifierModel)
	modelCfg := r.modelOf(r.cfg.Latex.ClassifierModel)
	classifyExtra := r.wm.Block()

	for _, t := range toClassify {
		wg.Add(1)
		tid := <-tidPool
		mu.Lock()
		running++
		mu.Unlock()
		go func(tt *task) {
			defer wg.Done()
			defer func() { tidPool <- tid }()
			defer func() {
				mu.Lock()
				done++
				running--
				mu.Unlock()
				progress()
			}()
			// fail 把"这张图没得到结论"记成未分类 + error（不是 raster），
			// 并留一条账给阶段收尾：分类没做完就不许往下走。
			fail := func(why string, err error) {
				p := classifyFailure(tt, why, err)
				mu.Lock()
				prog[tt.key()] = p
				failed++
				fails = append(fails, p)
				mu.Unlock()
				saveProgress(progDir, p)
				r.log.LogWarning(tid, "[classify] 失败（记为未分类，本阶段会停下）:", tt.imgPath, why)
			}
			imgFile, err := resolveImageFile(r.cfg.Paths.ImagesDir, tt.imgPath, subjectOf(tt.mdName))
			if err != nil {
				fail("图片文件缺失", err)
				return
			}
			img64, err := img2text.ImageToBase64(imgFile, 1280)
			if err != nil {
				fail("读取图片失败", err)
				return
			}
			class, err := ClassifyImage(client, modelCfg, img64, classifyExtra)
			if err != nil {
				// One retry with a stricter instruction.
				class, err = ClassifyImageStrict(client, modelCfg, img64, classifyExtra)
			}
			if err != nil {
				fail("分类请求失败", err)
				return
			}
			p := &imageProgress{
				Key: tt.key(), MDName: tt.mdName, ImgPath: tt.imgPath,
				Class: class.Kind, Label: class.Label, Reason: class.Reason,
				Styled: class.Styled, StyleNote: class.StyleNote,
				Status: "classified",
			}
			mu.Lock()
			prog[tt.key()] = p
			mu.Unlock()
			saveProgress(progDir, p)
			r.log.Log(tid, "[classify]", tt.imgPath, "->", class.Kind,
				"("+class.Label+")", class.Reason)
		}(t)
	}
	wg.Wait()
	// 定格与换行交给 deferred progLive.Close()：这里再 render 一次 +
	// Fprintln，终端里就会看到同一行出现两遍（整行一次、Close 重画一次）。
	if len(fails) > 0 {
		return classifyAbortError(fails)
	}
	return nil
}

// classifyNeeded 报这张图还要不要送去分类：没有判定记录、或上一次没给出类别
// （失败留下的 error 记录，Class 为空）都要重来。已有类别的条目不重分类——
// 那是给 process 用的，重跑分类只会白花请求、还可能把图归到别的类里去。
func classifyNeeded(p *imageProgress) bool {
	if p == nil {
		return true
	}
	return strings.TrimSpace(p.Class) == ""
}

// classifyFailure 是"这张图没有得到结论"的记账：Class 留空、状态记 error、
// 原因写进 Error。故意不写 raster——raster 是**判定结果**，不能拿来当兜底。
func classifyFailure(tt *task, why string, err error) *imageProgress {
	msg := why
	if err != nil {
		msg = why + ": " + err.Error()
	}
	return &imageProgress{
		Key: tt.key(), MDName: tt.mdName, ImgPath: tt.imgPath,
		Status: ImageStatusError, Error: truncateStr(msg, 400),
	}
}

// classifyAbortError 是分类阶段的收尾错误：点名没拿到类别的图，并说清下一步
// （重跑会从这些图继续），避免被读成"这些图被判成了位图"。
func classifyAbortError(fails []*imageProgress) error {
	shown := make([]string, 0, len(fails))
	for _, p := range fails {
		if len(shown) == 5 {
			break
		}
		shown = append(shown, p.ImgPath)
	}
	more := ""
	if len(fails) > len(shown) {
		more = " 等"
	}
	return fmt.Errorf("分类没有全部完成：还有 %d 张图没有得到类别（%s%s）。"+
		"这是接口/额度/端点或图片文件本身的问题，不是\"这些图是位图\"——修好后重跑即可从这些图继续；核对页能看到每张的状态",
		len(fails), strings.Join(shown, ", "), more)
}

// ClassifyImageStrict is the second-chance call with an explicit
// "JSON only" reminder.
func ClassifyImageStrict(client *session.Client, modelCfg config.ModelConfig, imgBase64, systemExtra string) (Classification, error) {
	c, err := ClassifyImage(client, modelCfg, imgBase64, systemExtra)
	if err == nil {
		return c, nil
	}
	// Fall back to a manual request path with a stronger format hint.
	req := &session.ChatRequest{
		Model: client.Model(),
		Messages: []session.ChatMessage{
			{Role: "system", Content: prompts.Must(prompts.ClassifierSystem) + "\n\nIMPORTANT: reply with the raw JSON object ONLY."},
			{Role: "user", Content: []map[string]interface{}{
				{"type": "text", "text": "Classify this document image. JSON only."},
				{"type": "image_url", "image_url": map[string]string{
					"url": "data:image/jpeg;base64," + imgBase64,
				}},
			}},
		},
		MaxTokens: classifyMaxTokens, Temperature: 0.0,
		ResponseFormat: map[string]any{"type": "json_object"},
	}
	resp, sentinel, status := client.CallWithRetry(req)
	if status != "" {
		return Classification{}, fmt.Errorf("分类请求失败: %s", sentinel)
	}
	if len(resp.Choices) == 0 {
		return Classification{}, fmt.Errorf("分类响应为空")
	}
	return parseClassification(session.ContentString(resp.Choices[0].Message))
}

// ------------------------------------------------------------------
// phase 2: per-class processing
// ------------------------------------------------------------------

// processPhase 逐图作图（矢量重画 / 文本提取 / 光栅保留）。T289：接口或配置
// 出问题时它会把剩下的图留在"未处理"，并把原因当错误返回——阶段不能再记 done。
func (r *Runner) processPhase(pending []*task, mdCache map[string]*mdFile,
	prog map[string]*imageProgress, progDir, outDir string, compErr error, verbose bool) error {
	conc := r.cfg.Latex.Concurrency
	if conc <= 0 {
		conc = 3
	}
	tidPool := make(chan int, conc)
	for i := 1; i <= conc; i++ {
		tidPool <- i
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	// 同上：进度只算本次要处理的（基数是 "Already done" 行的事）。
	total, done, failed, fallback, running := 0, 0, 0, 0, 0
	// raster 计数：保留原图的图（档位1 每张都生成解释文本），单独显示
	// 让档位1 的控制台能看出"矢量 vs 原图"的比例。
	raster := 0
	// okCount 与 apiErr 用于"接口整体不通就早点收手"：现场一次配置笔误让
	// 8/8 张图各耗 90s（含退避重试）全部 fallback，白等十几分钟。
	okCount, apiErr := 0, 0
	// fatalMsg 收"重试也不会变"的 4xx（模型名/参数写错）：这类错误逐张跑只是
	// 空转，整本能白跑掉几十张，必须当场停下并点名（T262）。
	fatalMsg := ""
	// consecErr：连续几张会话/接口错误（成功一张就清零）。T289 把"不可重试的
	// 4xx"也接到这条规则上——单张图的 4xx 不该判整个环境坏掉。
	consecErr := 0
	for _, t := range pending {
		mu.Lock()
		p, ok := prog[t.key()]
		mu.Unlock()
		if !ok || p.Class == "" || (r.inline && p.EquivalentTo != "" && prog[p.EquivalentTo] != nil) {
			continue // unclassified or verified follower, materialized after leader
		}
		total++
	}
	var progLive *liveProgress
	progress := func() {
		if progLive != nil {
			progLive.render()
		}
	}
	progLive = newLiveProgressRow(r.log, "process", func() string {
		if verbose || total == 0 {
			return ""
		}
		mu.Lock()
		d, fb, fe, rn, rs, okn := done, fallback, failed, running, raster, okCount
		mu.Unlock()
		return processProgressText(d, total, okn, fe, fb, rs, rn)
	})
	defer progLive.Close()
	if total > 0 {
		r.log.Log(0, "[process] 待处理", strconv.Itoa(total), "张，并发", strconv.Itoa(conc), "（latex.concurrency）")
	}

	aborted := false
	abortReason := ""
	for _, t := range pending {
		mu.Lock()
		p, ok := prog[t.key()]
		mu.Unlock()
		if !ok || p.Class == "" || (r.inline && p.EquivalentTo != "" && prog[p.EquivalentTo] != nil) {
			continue // unclassified or verified follower
		}
		// 连续几张都是接口/会话错误（成功一张就清零）：明显不是图的问题
		// （配置、额度、端点），再逐张重试只是空转——停在这里，剩下的保持
		// 未处理状态，下次运行自动继续。
		mu.Lock()
		fatal := fatalMsg
		consec := consecErr
		mu.Unlock()
		if !aborted && (fatal != "" || consec >= processAPIErrorAbort) {
			aborted = true
			msg := fatal
			if msg == "" {
				msg = strconv.Itoa(consec) + " 张连续的接口/会话错误"
			}
			r.log.LogError(0, "[process] 连续", strconv.Itoa(consec),
				"张都是接口/会话错误（", truncateStr(msg, 300), "），判定为环境/配置问题而不是单张图的问题——停止处理剩下的图片；",
				"修好配置/额度/端点后重跑即可（已完成的结果会跳过）")
			abortReason = "逐图作图连续 " + strconv.Itoa(consec) + " 张接口/会话错误，判定为环境/配置问题，阶段中止: " + truncateStr(msg, 200)
		}
		if aborted {
			break
		}
		wg.Add(1)
		tid := <-tidPool
		mu.Lock()
		running++
		mu.Unlock()
		go func(tt *task, pp *imageProgress) {
			defer wg.Done()
			defer func() { tidPool <- tid }()
			defer func() {
				mu.Lock()
				done++
				running--
				// 按保存下来的状态归类：fallback（以原图交付）与 failed（真
				// 失败）在控制台上不能混成一个数字。
				switch pp.Status {
				case ImageStatusFallback:
					fallback++
				case ImageStatusError:
					failed++
				}
				mu.Unlock()
				progress()
			}()
			mf := mdCache[tt.mdName]
			if pp.Absorbed {
				// 已被前面的合并图吸收：不再单独处理。
				return
			}
			// 会话标记（▶ START / ✓ DONE / ✗ FAILED）：与 img2text 日志
			// 同格式，日志分析器因此也能解析 latex 日志（含耗时/类型）。
			st := time.Now()
			r.log.Log(tid, "▶ START", tt.key())
			sessOK, sessType, sessMsg := false, "", ""
			// recover 必须在 defer 内调用才生效（原实现为普通语句，
			// panic 会直接击穿整个进程）。
			defer func() {
				if rec := recover(); rec != nil {
					sessMsg = fmt.Sprintf("panic: %v", rec)
					r.log.LogError(tid, "[process] panic:", rec)
					mu.Lock()
					failed++
					mu.Unlock()
				}
				el := strconv.FormatFloat(time.Since(st).Seconds(), 'f', 2, 64)
				if sessOK {
					r.log.Log(tid, "✓", "["+el+"s]", "DONE", "[IMG_TYPE: "+sessType+"]")
					mu.Lock()
					okCount++
					consecErr = 0
					mu.Unlock()
				} else {
					r.log.LogError(tid, "✗", "["+el+"s]", "FAILED", sessMsg)
				}
			}()
			switch pp.Class {
			case ClassText:
				content, err := r.processTextImage(mf, tt, tid)
				if err != nil {
					r.log.LogError(tid, "[text] 失败:", tt.imgPath, err)
					sessMsg = err.Error()
					mu.Lock()
					failed++
					mu.Unlock()
					return
				}
				if strings.TrimSpace(content) == "" {
					// 没提取到文本：保留原图（不丢内容），不算失败。
					pp.Kept = true
					pp.Status = "done"
					sessOK, sessType = true, "text-empty-keep"
					r.log.LogWarning(tid, "[text] 未提取到文本，保留原图:", tt.imgPath)
				} else {
					pp.Content = content
					pp.Status = "done"
					sessOK, sessType = true, "text"
					r.log.Log(tid, "[text]", tt.imgPath, "done")
				}

			case ClassVector:
				if compErr != nil {
					r.log.LogWarning(tid, "[vector] 工具链不可用，保留原图（下次运行重试）:", tt.imgPath)
					pp.Kept = true
					pp.Status = "fallback"
					pp.FallbackReason = "工具链不可用（缺 xelatex/latexmk 等），保留原图待下次运行重试"
					sessType = "vector-fallback"
					sessMsg = "toolchain unavailable"
					break
				}
				res := r.processVectorImage(mf, tt, pp, outDir, tid, prog, progDir, &mu)
				if res && pp.SVGFail {
					// TikZ 成功但 dvisvgm 失败：以 PNG/PDF 链接嵌入，
					// 已按 ERROR 记录并在 markdown 标注；tikz 产物保留。
					pp.Status = "done"
					sessType = "vector-svg-fallback"
					sessMsg = pp.Error
					break
				}
				if res {
					pp.Status = "done"
					sessOK, sessType = true, "vector"
				} else {
					// 三种失败要分清：
					//   ① 明确标了"不可重试"的 4xx（模型名、参数写错）：逐张重跑
					//      只会撞同一堵墙，判真失败并让这一批立刻停下（T262）；
					//   ② 其他接口/会话错误：保留原图（fallback），下次重试；
					//   ③ TikZ 校验没过：同样保留原图，下次重试。
					switch {
					case isSessionAPIError(pp.Error) && isSessionNonRetryableError(pp.Error):
						// T289：单个请求被判"不可重试"可能是这张图自己的问题
						// （太大/服务端就是不肯接），一撞就掐断整批会让这张图
						// 把整本书永久卡在少数几张上。改由下面的"连续 N 张
						// 都没成功"规则兜：配置/模型层面的错会连续命中。
						r.log.LogError(tid, "[vector] 模型/配置错误（不可重试）:", tt.imgPath, pp.Error)
						mu.Lock()
						apiErr++
						consecErr++
						mu.Unlock()
						pp.Status = ImageStatusError
						pp.Error = firstNonEmpty(pp.Error, "模型/配置错误（不可重试）")
						sessType = "vector-failed"
						sessMsg = pp.Error
					case isSessionAPIError(pp.Error):
						r.log.LogError(tid, "[vector] 会话/接口错误（不是 TikZ 问题），保留原图:", tt.imgPath, pp.Error)
						mu.Lock()
						apiErr++
						mu.Unlock()
						pp.Kept = true
						pp.Status = "fallback"
						pp.FallbackReason = firstNonEmpty(pp.Error, "会话/接口错误，保留原图待下次运行重试")
						sessType = "vector-fallback"
						sessMsg = pp.Error
					default:
						// Fallback: keep the original. Logged as ERROR and
						// annotated in the markdown; retried next run.
						r.log.LogError(tid, "[vector] TikZ 未通过，保留原图（下次运行自动重试）:", tt.imgPath, pp.Error)
						pp.Kept = true
						pp.Status = "fallback"
						pp.FallbackReason = firstNonEmpty(pp.Error, "TikZ 重画没有通过校验，保留原图待下次运行重试")
						sessType = "vector-fallback"
						sessMsg = pp.Error
					}
				}

			case ClassRaster:
				// 档位1：raster 图总是生成解释文本（复用 img2text 的
				// 文本提取，一次视觉调用），进 DESCRIBE 块供转换会话参考；
				// 档位2 由 insert_image_description 开关控制。
				if r.inline || r.cfg.Latex.InsertImageDescription {
					content, err := r.processTextImage(mf, tt, tid)
					if err != nil {
						r.log.LogWarning(tid, "[raster] 解释生成失败，仅保留链接:", tt.imgPath, err)
					} else {
						pp.Content = content
					}
				}
				pp.Kept = true
				pp.Status = "done"
				sessOK, sessType = true, "raster"
				mu.Lock()
				raster++
				mu.Unlock()
				r.log.Log(tid, "[raster]", tt.imgPath, "kept as original",
					"described="+strconv.FormatBool(strings.TrimSpace(pp.Content) != ""))
			}
			saveProgress(progDir, pp)
		}(t, p)
	}
	wg.Wait()
	// 收尾只报个数：逐张列名会把一行撑到几百字，明细在核对页里（每张带原因）。
	mu.Lock()
	book := countImageStatuses(prog)
	mu.Unlock()
	if book.Fallback > 0 {
		r.log.LogWarning(0, "[process] 退回原图的图共", strconv.Itoa(book.Fallback),
			"张（哪几张、为什么退，见核对页的「退回原图」段）")
	}
	if errs := errorImageKeys(prog); len(errs) > 0 {
		// 这些图的请求被判不可重试，重建时按原图交付：不挡后续阶段，但必须说清。
		r.log.LogWarning(0, "[process]", strconv.Itoa(len(errs)),
			"张图没有成品，书里按原图交付（核对页可单独重试）")
	}
	// 同 classifyPhase：定格与换行只由 deferred Close 负责，避免重复行。
	if abortReason != "" {
		return errors.New(abortReason)
	}
	return nil
}

// processAPIErrorAbort 是"接口整体不通"的判定阈值：连续这么多张会话/接口
// 错误且一张都没成功，就停止处理剩下的图片。
const processAPIErrorAbort = 3

// isSessionAPIError reports whether a failure message came from the AI
// session layer (HTTP/接口/额度) rather than from the figure itself. 现场
// 教训：配置写错 thinking.type 时服务端 400 拒掉每个请求，日志却打的是
// "[vector] TikZ 未通过"，看起来像提示词或编译器的问题。
// isSessionFatalError reports errors where retrying or re-opening the session
// cannot help (out of balance / no usable resource pack): report at once.
func isSessionFatalError(msg string) bool {
	for _, mark := range []string{"SESSION_INSUFFICIENT_BALANCE", "余额不足", "无可用资源包"} {
		if strings.Contains(msg, mark) {
			return true
		}
	}
	return false
}

// isSessionNonRetryableError：客户端已经判定"重试也不会变"的 4xx（模型名、
// 参数写错）。这类错误逐张重试只是空转——实测一次模型名写错，一本 379 张的
// 书白跑掉 18 张才因为"连续接口错误"停下，且每张都被记成"退回原图"（T262）。
func isSessionNonRetryableError(msg string) bool {
	return strings.Contains(msg, "不可重试") || strings.Contains(msg, "model_not_found")
}

func isSessionAPIError(msg string) bool {
	for _, mark := range []string{"SESSION_API_ERROR", "SESSION_INSUFFICIENT_BALANCE",
		"SESSION_TIMEOUT", "SESSION_ERROR", "api error:", "会话错误"} {
		if strings.Contains(msg, mark) {
			return true
		}
	}
	return false
}

// processTextImage extracts the VISIBLE TEXT of a text-class image (the
// latex pipeline replaces such images with their text). It never returns
// an image description — that would leak AI commentary into the
// markdown. An empty result means "no readable text": the caller keeps
// the original image.
func (r *Runner) processTextImage(mf *mdFile, t *task, tid int) (string, error) {
	mc, _ := r.cfg.ResolveModel("") // top-level ai block (+ options.* defaults)
	client := img2text.NewAIClient(mc)
	client.SetLogger(r.log)
	subject := subjectOf(t.mdName)
	imgFile, err := resolveImageFile(r.cfg.Paths.ImagesDir, t.imgPath, subject)
	if err != nil {
		return "", fmt.Errorf("图片缺失: %w", err)
	}
	img64, err := img2text.ImageToBase64(imgFile, 1280)
	if err != nil {
		return "", fmt.Errorf("读取图片失败: %w", err)
	}
	contextText := strings.Join(img2text.GetContextLines(mf.lines, t.lineIdx,
		r.cfg.Options.MaxContextLinesUp, r.cfg.Options.MaxContextLinesDown), "\n")
	textOpts := r.cfg.Options
	if wb := r.wm.Block(); wb != "" {
		textOpts.ExtraInstruction = wb
	}
	text, status := img2text.ExtractTextOnly(client, img64, contextText, textOpts, r.log, tid)
	if status != img2text.StatusOK {
		return "", fmt.Errorf("文本提取状态 %s: %s", status, truncateStr(text, 200))
	}
	text = stripImgTypeHeader(text)
	if strings.TrimSpace(text) == img2text.NoTextMarker {
		return "", nil
	}
	return text, nil
}

// stripImgTypeHeader removes the leading [IMG_TYPE: xxx] line.
func stripImgTypeHeader(s string) string {
	idx := strings.Index(s, "[IMG_TYPE:")
	if idx < 0 {
		return strings.TrimSpace(s)
	}
	end := strings.Index(s[idx:], "]")
	if end < 0 {
		return strings.TrimSpace(s[idx:])
	}
	rest := s[idx+end+1:]
	return strings.TrimSpace(strings.TrimLeft(rest, " \t\n"))
}

// processVectorImage runs one TikZ session; returns true when the
// figure was confirmed and persisted.
func (r *Runner) processVectorImage(mf *mdFile, t *task, pp *imageProgress, outDir string, tid int, prog map[string]*imageProgress, progDir string, mu *sync.Mutex) bool {
	imgFile, err := resolveImageFile(r.cfg.Paths.ImagesDir, t.imgPath, subjectOf(t.mdName))
	if err != nil {
		r.log.LogError(tid, "[vector] 图片缺失:", t.imgPath)
		return false
	}
	img64, err := img2text.ImageToBase64(imgFile, 1280)
	if err != nil {
		r.log.LogError(tid, "[vector] 读取图片失败:", t.imgPath, err)
		return false
	}
	contextText := ""
	if wb := r.wm.Block(); wb != "" {
		contextText = wb + "\n\n---\n\n"
	}
	contextText += strings.Join(img2text.GetContextLines(mf.lines, t.lineIdx,
		r.cfg.Options.MaxContextLinesUp, r.cfg.Options.MaxContextLinesDown), "\n")

	modelCfg := r.modelOf(r.cfg.Latex.DrawingModel)
	client := r.clientFor(r.cfg.Latex.DrawingModel)
	tuning := r.cfg.LatexSession("drawing")

	name := vectorTexBase(t.mdName, t.imgPath, pp.Label)
	if name == "" {
		name = fmt.Sprintf("fig_%d", time.Now().UnixNano()%100000)
	}
	dstTex := filepath.Join(outDir, "tikz", name+".tex")
	dstPDF := filepath.Join(outDir, "figures", name+".pdf")
	dstPNG := filepath.Join(outDir, "figures", name+".png")

	env := FigureEnv{DrawingMode: r.cfg.Latex.DrawingMode, MDContent: mf.content, CurrentImg: t.imgPath, ImagesDir: r.cfg.Paths.ImagesDir, MaxUp: r.cfg.Options.MaxWindowUp, MaxDown: r.cfg.Options.MaxWindowDown, OutputLang: r.outputLang(),
		CurrentImgAbs: imgFile, ViewImageMax: r.cfg.ViewImageMax(), ViewPDFMax: r.cfg.ViewPDFMax(), ViewWarnRatio: r.cfg.ViewWarnRatio()}
	// 提交门槛（T307）：全局取 latex.figure_check，本图可用 fig_min_overlap 覆盖
	// （网页上改的那个数）；<=0 表示这一条不卡。
	env.MinOverlap = r.cfg.Latex.FigureCheck.MinOverlap
	env.MaxScaleDev = r.cfg.Latex.FigureCheck.MaxScaleDev
	env.AcceptMinSubmits = r.cfg.Latex.FigureCheck.AcceptMinSubmits
	if pp.FigMinOverlap != 0 {
		env.MinOverlap = pp.FigMinOverlap
	}
	if r.cfg.Latex.FigureCheck.Enabled {
		// 逐图校验（默认关闭）：原图 ↔ 重画图比对交给视觉模型，不一致的问题
		// 打回**同一个**作图会话修正，最多 MaxRounds 轮。
		env.CheckRounds = r.cfg.Latex.FigureCheck.MaxRounds
		env.CheckFigure = r.newFigureChecker(tid, imgFile, name, env.CheckRounds)
	}
	// T316：门槛随时能在网页上改（写进度记录里的 fig_min_overlap）。每次 submit
	// 现读一次：一直在重复交不过的图，人把阈值降下来之后下一次交就按新门槛判，
	// 抬上去也立刻拦住——不用等这一轮跑完再重跑。
	progFile := filepath.Join(progDir, sanitizeName(pp.MDName), sanitizeName(pp.ImgPath)+".json")
	// T318：续跑收账要先看门槛。成绩是"上次提交那一刻量的"，门槛可能之后被抬
	// 上去了——那种情况必须继续画，不能拿旧成绩按已交付收账。
	effMin, effMaxDev := r.cfg.Latex.FigureCheck.MinOverlap, r.cfg.Latex.FigureCheck.MaxScaleDev
	if pp.FigMinOverlap != 0 {
		effMin = pp.FigMinOverlap
	}
	// 进度里代码/成品为空说明这条记录不完整（早期翻"待处理"时清过字段），
	// 收账会让 md 里留一个空代码块——这种不要收账，让它照常续跑把成品补回来。
	env.CreditResume = pp.TikzCode != "" && pp.FigPDF != "" &&
		figureResumeCredit(pp.FigBestOverlap, pp.FigScaleDev, effMin, effMaxDev)
	env.LiveThreshold = func() (float64, bool) {
		data, rerr := os.ReadFile(progFile)
		if rerr != nil {
			return 0, false
		}
		var rec struct {
			FigMinOverlap float64 `json:"fig_min_overlap"`
		}
		if json.Unmarshal(data, &rec) != nil {
			return 0, false
		}
		return rec.FigMinOverlap, true
	}
	res, err := RunTikZSession(client, modelCfg, tuning, r.comp, img64, contextText,
		outDir, dstTex, dstPDF, dstPNG, env,
		r.log, tid, r.keepTemp(), r.keepRecords())
	if err != nil {
		pp.Error = err.Error()
		return false
	}
	if !res.Submitted {
		pp.Error = res.Reason
		return false
	}
	// T316：res.Resumed 表示这次没跑会话（转录里的提交早已收下、成品在位），
	// 代码与成绩都还是上一次的，用空值覆盖会把进度写花。
	if !res.Resumed {
		pp.FigRequeued = "" // 画完了，门槛排队的记号作废（T316）
		pp.TikzCode = res.Code
		pp.FigDrawingMode = res.DrawingMode
		pp.FigLanguage = res.SourceLanguage
		pp.FigContainsRaster = res.ContainsRaster
		// 门槛成绩与"尽力还原"标记：粘性记在进度里，之后不再自动重画（T307）。
		pp.FigBestOverlap = res.BestOverlap
		pp.FigScaleDev = res.ScaleDev
		pp.FigScoreBackfilled = false // 真提交量的，不是补算
		pp.FigAcceptAsIs = res.AcceptedAsIs
		pp.FigAcceptNote = res.AcceptNote
	}
	if res.AcceptedAsIs {
		r.log.LogWarning(tid, "[tikz] 按尽力还原接受（重叠 "+fmt.Sprintf("%.2f%%", res.BestOverlap*100)+"）：",
			t.imgPath, res.AcceptNote)
	}
	if res.Uncertain {
		// 模型标注了不确定内容（% [?] 注释）：记警告便于人工复核。
		r.log.LogWarning(tid, "[tikz] 图形含不确定标注 [?]（建议人工复核）:", t.imgPath)
	}
	pp.FigPDF = "figures/" + filepath.Base(dstPDF)
	pp.FigPNG = "figures/" + filepath.Base(dstPNG)
	// Cross-page merge: mark every absorbed continuation image as
	// done+absorbed so it is never processed separately and its ref
	// is removed from the rebuilt markdown.
	if len(res.Merges) > 0 {
		pp.MergedRefs = append(pp.MergedRefs, res.Merges...)
		saveProgress(progDir, pp)
	}
	for _, imgPath := range res.Merges {
		key := t.mdName + "::" + imgPath
		mu.Lock()
		ap, ok := prog[key]
		if ok {
			ap.Status = "done"
			ap.Absorbed = true
			ap.Error = ""
			saveProgress(progDir, ap)
		}
		mu.Unlock()
		if !ok {
			r.log.LogWarning(tid, "[vector] merge 目标不在任务表中:", imgPath)
		} else {
			r.log.Log(tid, "[vector] 已合并跨页续片:", imgPath)
		}
	}
	// Markdown 无法内嵌 PDF：用 PDF→SVG 后端转换后嵌入（dvisvgm →
	// pdftocairo → mutool → inkscape 依次尝试；失败时回退 PNG/PDF 链接，
	// 仅记录警告）。
	if !r.inline { // 档位1 内嵌 tikz 代码，无需 SVG
		dstSVG := filepath.Join(outDir, "figures", name+".svg")
		backend, err := ConvertPDFToSVG(dstPDF, dstSVG)
		if err != nil {
			// 矢量产物已就绪但 SVG 化失败：降级为 PNG/PDF 链接。
			// 按 ERROR 记录并标记（markdown 重建时就地标注，便于查找）。
			pp.SVGFail = true
			pp.Error = "svg 转换失败: " + err.Error()
			r.log.LogError(tid, "[vector] SVG 转换失败（降级 PNG/PDF 链接，已在 markdown 标注）:", err)
		} else {
			pp.FigSVG = "figures/" + name + ".svg"
			if backend != "dvisvgm" {
				r.log.Debug(tid, "[vector] SVG 由", backend, "生成:", pp.FigSVG)
			}
		}
	}
	return true
}

// ------------------------------------------------------------------
// phase 3: markdown rebuild
// ------------------------------------------------------------------

func (r *Runner) rebuildPhase(mdCache map[string]*mdFile, prog map[string]*imageProgress, outDir string) error {
	// Cross-page merges win over any per-fragment state: refs absorbed
	// by a combined figure are always deleted from the markdown.
	absorbed := map[string]bool{}
	for _, p := range prog {
		if p.Status == "done" {
			for _, ref := range p.MergedRefs {
				absorbed[ref] = true
			}
		}
	}
	r.log.Log(0, "\nRebuilding markdown files...")
	for name, mf := range mdCache {
		type rep struct {
			off [2]int
			p   *imageProgress
		}
		var reps []rep
		for k, p := range prog {
			parts := strings.SplitN(k, "::", 2)
			if len(parts) != 2 || parts[0] != name ||
				(p.Status != "done" && p.Status != "fallback") {
				continue
			}
			for _, off := range validOffsets(mf.content, p.ImgPath, p.Key) {
				reps = append(reps, rep{off: off, p: p})
			}
		}
		if len(reps) == 0 {
			// T109：无图片引用的书没有任何替换——但产物树（档位1 的
			// proj/source）仍然需要这份 md，否则 style 阶段报
			// "source 目录中没有处理后的 markdown" 中断全流程。
			outPath := filepath.Join(outDir, name)
			if !fileExists(outPath) {
				if err := os.WriteFile(outPath, []byte(mf.content), 0o644); err != nil {
					r.log.LogError(0, "  写入失败:", name, err)
				} else {
					r.log.Log(0, "  Saved:", name, "(no images)")
				}
			}
			continue
		}
		sort.Slice(reps, func(i, j int) bool { return reps[i].off[0] > reps[j].off[0] })

		nc := mf.content
		for _, rp := range reps {
			if rp.p.Absorbed || absorbed[rp.p.ImgPath] {
				// 已并入前面的合并图：直接删除该引用
				nc = nc[:rp.off[0]] + nc[rp.off[1]:]
				continue
			}
			if rp.p.Status == "fallback" {
				// 矢量转换失败：保留原图引用；下次运行会自动重试该图
				// （状态记在 progress.json）。
				if r.inline {
					// 档位1：就地标注便于全局搜索定位（注释不进 .tex）。
					note := "<!-- DOCVISION-ERROR: 矢量图转换失败，已保留原图（下次运行自动重试）"
					if rp.p.Error != "" {
						note += " | " + mdCommentSafe(rp.p.Error)
					}
					note += " -->"
					nc = nc[:rp.off[0]] + nc[rp.off[0]:rp.off[1]] + " " + note + nc[rp.off[1]:]
				}
				// 档位2：产物必须是干净 markdown——不加任何注释，
				// 失败信息只进日志与 progress.json。
				r.log.LogWarning(0, "[vector] 转换失败，保留原图（下次自动重试）:", rp.p.ImgPath)
				continue
			}
			block := r.embedBlock(rp.p, name, outDir)
			if block == "" {
				continue
			}
			if rp.p.SVGFail && r.inline {
				block += " <!-- DOCVISION-ERROR: SVG 转换失败，已降级为位图/PDF 链接 -->"
			}
			// Replacements are applied right-to-left, so earlier
			// (leftward) offsets are never invalidated.
			nc = nc[:rp.off[0]] + block + nc[rp.off[1]:]
		}
		outPath := filepath.Join(outDir, name)
		if err := os.WriteFile(outPath, []byte(nc), 0o644); err != nil {
			r.log.LogError(0, "  写入失败:", name, err)
			continue
		}
		r.log.Log(0, "  Saved:", name, "("+strconv.Itoa(len(reps))+" replacements)")
	}
	r.log.Log(0, "Level-2 output ready:", outDir)
	return nil
}

// embedBlock renders the replacement for one processed image per the
// level-2 embedding rules.
func (r *Runner) embedBlock(p *imageProgress, mdName, outDir string) string {
	switch p.Class {
	case ClassText:
		if p.Content == "" {
			// No readable text extracted (or extraction degraded): keep
			// the original image instead of dropping content.
			return r.rasterBlock(p, mdName, outDir)
		}
		if p.Styled && r.inline {
			// 档位1：样式化文本图。注释首行即闭合（`-->` 在行尾），
			// CONTENT/LINK 在注释外随行列出；LINK 用 [styled-text](路径)
			// 链接形式。转换会话按手册重排或 includegraphics；整块
			// 注释+字段不进入 .tex。档位2 不做样式保留。
			noteText := p.StyleNote
			if strings.TrimSpace(noteText) == "" {
				noteText = "样式未提供，见原图"
			}
			var b strings.Builder
			rel, ok := r.copyOriginalImage(p, mdName, outDir)
			note := mdCommentSafe(noteText)
			if !ok {
				note += " | 原图未就位（见日志：复制原图失败）"
			}
			b.WriteString("<!-- DOCVISION-STYLED-TEXT: " + note + " -->\n")
			b.WriteString("CONTENT: " + mdCommentBody(p.Content) + "\n")
			if ok {
				b.WriteString("LINK: [styled-text](" + rel + ")\n")
			}
			return strings.TrimRight(b.String(), "\n")
		}
		// 档位2（以及档位1 的非样式化文本图）：直接把提取到的原文
		// 嵌入正文，不保留样式、不加任何标记。
		return p.Content
	case ClassVector:
		if r.inline {
			// 档位1：直接内嵌 LaTeX 代码，转换 AI 原样粘贴进 .tex，
			// 不产生也不引用 figures/*.pdf 资源。代码块前保留一条
			// 机器注释指向原图，下游转换会话可据此找到原始图像/页面。
			if p.TikzCode != "" {
				// 注释首行闭合；LINK 在注释外、latex 围栏上方，
				// 用 [vector](路径) 链接形式指向原图。
				label := p.Label
				if label == "" {
					label = "vector figure"
				}
				rel, ok := r.copyOriginalImage(p, mdName, outDir)
				head := "<!-- DOCVISION-VECTOR: " + mdCommentSafe(label)
				if p.FigContainsRaster {
					head += " | contains_raster=true (local reference crop)"
				}
				if !ok {
					// 曾经这里直接 return 代码块，注释与 LINK 一起消失：
					// 下游靠注释把"这张原图在哪"贴回 doc_index/转换会话，
					// 丢掉后就只剩一段没出处的 TikZ，且再也查不出来是哪张图。
					head += " | 原图未就位（见日志：复制原图失败）"
				}
				head += " -->\n"
				if ok {
					head += "LINK: [vector](" + rel + ")\n"
				}
				// T320：代码顶端的 `\usepackage` / `\standaloneconfig` 是前言行，
				// 粘进章节正文会直接编译失败（"Can be used only in preamble"）——
				// 围栏里只留能进正文的部分，需要的宏包由样式类加载。
				code := stripFigurePreamble(p.TikzCode)
				if p.SharedTex != "" && fileExists(filepath.Join(outDir, filepath.FromSlash(p.SharedTex))) {
					code = "\\input{" + p.SharedTex + "}"
				}
				return strings.TrimRight(head, "\n") + "\n```latex\n" + code + "\n```"
			}
			if p.Content != "" {
				return p.Content
			}
			return ""
		}
		if p.Kept || p.FigPDF == "" {
			return r.rasterBlock(p, mdName, outDir)
		}
		label := p.Label
		if label == "" {
			label = "figure"
		}
		// 档位2 只当普通 markdown 看：矢量图一律嵌入 SVG（Markdown
		// 不支持内嵌 PDF），SVG 不可用时退回 PNG / PDF 链接；
		// 绝不嵌入 latex 代码块、绝不加任何注释。
		if p.FigSVG != "" {
			return "![" + label + "](" + p.FigSVG + ")"
		}
		if p.FigPNG != "" {
			return "![" + label + "](" + p.FigPNG + ")"
		}
		return "![" + label + "](" + p.FigPDF + ")"
	case ClassRaster:
		return r.rasterBlock(p, mdName, outDir)
	}
	return ""
}

// rasterBlock keeps the original image link (copying the file into the
// output tree) or embeds the readable explanation. 档位1 有描述时用
// 注释携带解释（首行闭合），原图本身仍是图片形式紧随其后——图就是
// 正文，不能变成链接；档位2 不受影响。
func (r *Runner) rasterBlock(p *imageProgress, mdName, outDir string) string {
	// 档位2：insert_image_description 开关控制——开启且已有解释时嵌入
	// "[Image]( content )"（v1.4 规格），否则纯原图引用。
	if !r.inline && r.cfg.Latex.InsertImageDescription && p.Content != "" {
		return "[Image]( " + p.Content + " )"
	}
	rel, ok := r.copyOriginalImage(p, mdName, outDir)
	if !ok {
		// 空块 = "这次不替换"，rebuildPhase 会跳过它，于是 md 里**原始**
		// 的图片引用原样留下（比在这里现编一个路径更准）。矢量图那种
		// "必须替换掉原图"的分支另算——见 embedBlock 的 ClassVector。
		return ""
	}
	// 档位1：process 阶段已为该图生成解释文本（复用 img2text 提取，
	// 不依赖 insert_image_description——那是档位2 的开关）。有就进
	// DESCRIBE 块；没有（无文本/提取失败）就只给 LINK。注释块整体不
	// 进入 .tex；LINK 指向的原图由转换会话 includegraphics。
	if r.inline {
		if p.Content != "" {
			label := p.Label
			if label == "" {
				label = "image"
			}
			return "<!-- DOCVISION-IMAGE: " + mdCommentSafe(label) + " -->\n" +
				"DESCRIBE: " + mdCommentBody(p.Content) + "\n" +
				"LINK: [image](" + rel + ")"
		}
		return "LINK: [image](" + rel + ")"
	}
	// 档位2 无解释：直接保留原图引用。
	return "![image](" + rel + ")"
}

// imgRelPath 把 md 里的引用 `images/<主题>/<file>` 简化为相对 source 树的
// 路径 `<主题>/<file>`：copyOriginalImage 写出的 LINK 与"原图没就位"时补的
// 占位 LINK 必须是同一个口径，否则下游按 LINK 找图会找错地方。
func imgRelPath(imgPath string) string {
	rel := imgPath
	if i := strings.Index(rel, "/"); i >= 0 {
		rel = rel[i+1:]
	}
	return rel
}

// copyOriginalImage copies the source image into outDir/images and
// returns the markdown-relative link path ("" on failure).
func (r *Runner) copyOriginalImage(p *imageProgress, mdName, outDir string) (string, bool) {
	src, err := resolveImageFile(r.cfg.Paths.ImagesDir, p.ImgPath, subjectOf(mdName))
	if err != nil {
		r.log.LogWarning(0, "保留原图失败（文件缺失）:", p.ImgPath)
		return "", false
	}
	rel := imgRelPath(p.ImgPath)
	dst := filepath.Join(outDir, "images", rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", false
	}
	if !fileExists(dst) {
		// 目标处留着一条断链时，直接 copyFile 会"穿过"软链去写它指向的
		// 路径（父目录多半不存在）→ ENOENT，而且 copyFile 自己的 O_EXCL
		// 语义也救不了。先清掉断链再落真文件。
		if isSymlink(dst) {
			if err := os.Remove(dst); err != nil {
				r.log.LogWarning(0, "清理断链失败:", dst, err)
			}
		}
		if err := copyFile(src, dst); err != nil {
			r.log.LogWarning(0, "复制原图失败:", src, err)
			return "", false
		}
	}
	return "images/" + rel, true
}

// validOffsets re-checks that each recorded occurrence still points at
// the same image before replacing (same contract as img2text).
func validOffsets(content, imgPath, key string) [][2]int {
	var out [][2]int
	for _, m := range imageRefRe.FindAllStringSubmatchIndex(content, -1) {
		if content[m[2]:m[3]] == imgPath {
			out = append(out, [2]int{m[0], m[1]})
		}
	}
	return out
}

// ------------------------------------------------------------------
// progress persistence + helpers
// ------------------------------------------------------------------

func loadProgress(progDir string, prog map[string]*imageProgress) {
	entries, err := os.ReadDir(progDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sub := filepath.Join(progDir, e.Name())
		files, _ := os.ReadDir(sub)
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(sub, f.Name()))
			if err != nil {
				continue
			}
			var p imageProgress
			if json.Unmarshal(data, &p) == nil && p.Key != "" {
				prog[p.Key] = &p
			}
		}
	}
}

// requeueBelowThreshold 把"上次交过、但成绩低于当前门槛"的矢量图退回未分类
// （T307）：成绩在提交时就记进 fig_best_overlap，所以提高门槛后不必重画一遍
// 才能发现不达标。已被"尽力还原"接受的图有粘性，不参与；没有成绩记录的老图
// 也无从判断，保持原样。
func requeueBelowThreshold(prog map[string]*imageProgress, progDir string, globalMin, globalMaxScaleDev float64) int {
	n := 0
	for _, p := range prog {
		if p == nil || p.Status != "done" {
			continue
		}
		if p.FigAcceptAsIs || p.FigBestOverlap <= 0 {
			continue
		}
		// 交付物字段空着（早期翻待处理时清掉过）：正常批次里不动，但人**单独**
		// 给这张图设了阈值就照退——他要的就是重画（T318）。
		if strings.TrimSpace(p.TikzCode) == "" && p.FigMinOverlap == 0 {
			continue
		}
		// 补算出来的成绩只用来展示：除非这张图被**单独**设了阈值（人明确点了
		// 这一张），否则不参与自动退回——否则升级后第一次运行就会把几十张
		// 老图一起退回去重画，全是白烧的 token。
		if p.FigScoreBackfilled && p.FigMinOverlap == 0 {
			continue
		}
		lim, limScaleDev := globalMin, globalMaxScaleDev
		if p.FigMinOverlap != 0 {
			lim = p.FigMinOverlap
		}
		lowOverlap := lim > 0 && p.FigBestOverlap < lim
		bigScale := limScaleDev > 0 && p.FigScaleDev > limScaleDev
		if !lowOverlap && !bigScale {
			continue
		}
		p.Status = "classified"
		p.TikzCode, p.FigPDF, p.FigPNG, p.FigSVG = "", "", "", ""
		p.Error, p.SVGFail, p.Kept, p.Content = "", false, false, ""
		p.FallbackReason = ""
		saveProgress(progDir, p) // 当场落盘：中途被打断也不会又变回 done
		n++
	}
	return n
}

// backfillFigureScores 给"升级到 T307 之前就画好、没有成绩记录"的图**本地**
// 补算一次成绩（原图 vs 已交付的成品 PNG），不调用任何模型：
//   - 有了成绩，页面上就能看到"上次 18.4% · 尺寸偏差 39%"，知道哪张该收拾；
//   - 给某张单独设了 fig_min_overlap 之后，下次运行它会像新画的图一样被自动
//     退回重画（补算出来的成绩**不**参与全局门槛的自动退回，见 requeue 里的说明）。
//
// 缺图、读不出来、尺寸为 0 的一律跳过并保留原样——补算只是补齐信息，不是判死。
func backfillFigureScores(outDir, imagesDir string, prog map[string]*imageProgress, progDir string) (int, error) {
	n := 0
	var firstErr error
	for _, p := range prog {
		if p == nil || p.Status != "done" || strings.TrimSpace(p.TikzCode) == "" {
			continue
		}
		// 有重叠但缺尺寸偏差的也要补：尺寸是门槛的第二条判据，页面上也该看得见。
		// 已按"尽力还原"接受的不动——粘性标记不能被补算影响。
		if p.FigAcceptAsIs {
			continue
		}
		needOverlap := p.FigBestOverlap <= 0
		needDev := p.FigScaleDev <= 0
		if !needOverlap && !needDev {
			continue
		}
		figPNG := strings.TrimSpace(p.FigPNG)
		if figPNG == "" {
			continue
		}
		candPath := figPNG
		if !filepath.IsAbs(candPath) {
			candPath = filepath.Join(outDir, filepath.FromSlash(figPNG))
		}
		refPath := strings.TrimSpace(p.ImgPath)
		if refPath == "" {
			continue
		}
		if !filepath.IsAbs(refPath) {
			refPath = filepath.Join(imagesDir, filepath.FromSlash(refPath))
		}
		if !fileExists(candPath) || !fileExists(refPath) {
			continue
		}
		original, err := decodeFigureImage(refPath)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		candidate, err := decodeFigureImage(candPath)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		// 补算只拿得到"成品 PNG + 原图"，没有 PDF 页尺寸，所以走的是**宽高比**
		// 那一支（T312）：数字与当次运行的物理 mm 不完全同口径，但都只用于展示
		// 与"按图设阈值后的自动退回"，不会因为口径差把图误判成画坏了。
		cmp, _, err := compareFigureImages(original, candidate)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if needOverlap {
			p.FigBestOverlap = cmp.Similarity
			p.FigScoreBackfilled = true
		}
		p.FigScaleDev = cmp.ScaleDev
		saveProgress(progDir, p)
		n++
	}
	return n, firstErr
}

func saveProgress(progDir string, p *imageProgress) {
	dir := filepath.Join(progDir, sanitizeName(p.MDName))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	name := sanitizeName(p.ImgPath) + ".json"
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, name), data, 0o644)
}

// mdCommentSafe strips characters that could break an HTML comment
// (newlines and the "--" sequence) from error text embedded in markdown.
func mdCommentSafe(s string) string {
	s = strings.ReplaceAll(s, "--", "—")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

// mdCommentBody keeps the line structure of an HTML-comment payload
// (CONTENT: may be a multi-line list) but neutralises sequences that
// would terminate the comment.
func mdCommentBody(s string) string {
	s = strings.ReplaceAll(s, "--", "—")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(s)
}

// migrateProgress upgrades legacy progress entries written by older
// versions:
//   - vector items recorded as done+kept (回退即完成) become "fallback"
//     so the next run retries the vector conversion;
//   - items with a failed SVG conversion get a free dvisvgm retry when
//     the figure PDF still exists (no AI session needed).
func (r *Runner) migrateProgress(prog map[string]*imageProgress, progDir, outDir string) {
	for _, p := range prog {
		if p.Class == ClassVector && p.Status == "done" && p.Kept && !p.Absorbed {
			p.Status = "fallback"
			saveProgress(progDir, p)
			r.log.Log(0, "[migrate] 旧版回退条目改为可重试:", p.ImgPath)
			continue
		}
		if p.SVGFail && p.Status == "done" && p.FigPDF != "" && p.FigSVG == "" {
			if r.retrySVG(p, outDir) {
				saveProgress(progDir, p)
			}
		}
	}
}

// retrySVG re-runs the PDF→SVG conversion for a previously failed
// entry (no AI session needed).
func (r *Runner) retrySVG(p *imageProgress, outDir string) bool {
	svgRel := strings.TrimSuffix(p.FigPDF, filepath.Ext(p.FigPDF)) + ".svg"
	backend, err := ConvertPDFToSVG(filepath.Join(outDir, p.FigPDF), filepath.Join(outDir, svgRel))
	if err != nil {
		r.log.Debug(0, "[migrate] SVG 补跑仍失败:", p.ImgPath, err)
		return false
	}
	p.FigSVG = svgRel
	p.SVGFail = false
	p.Error = ""
	r.log.Log(0, "[migrate] SVG 转换补跑成功:", p.ImgPath, "("+backend+")")
	return true
}

func sampleTasks(pending []*task, n int, seedStr string, log *logger.Logger) []*task {
	if n <= 0 {
		n = 10
	}
	seed := int64(42)
	if seedStr == "random" {
		seed = time.Now().UnixNano()
	} else if v, err := strconv.ParseInt(seedStr, 10, 64); err == nil && seedStr != "" {
		seed = v
	}
	rng := rand.New(rand.NewSource(seed))
	log.Log(0, "Test seed:", strconv.FormatInt(seed, 10))
	if n > len(pending) {
		n = len(pending)
	}
	idx := rng.Perm(len(pending))[:n]
	out := make([]*task, 0, n)
	for _, i := range idx {
		out = append(out, pending[i])
	}
	return out
}

func subjectOf(mdName string) string {
	return strings.TrimSuffix(mdName, filepath.Ext(mdName))
}

// resolveImageFile mirrors img2text's resolution semantics.
// linkProjectImages makes every image the markdown references exist at
// its markdown-relative path INSIDE the project tree
// (`<outDir>/images/<书>/<file>.jpg`, or `figures/…`).
//
// Why this is not optional: the processed markdown refers to images as
// `images/<书>/<sha>.jpg`, i.e. relative to the markdown itself, and the
// whole downstream pipeline resolves them that way — the chapter work
// tree symlinks `<proj>/source/images` as its `images/`, `assemble`
// copies `<proj>/source/{images,figures}` into the build tree, and the
// style session's view_image has `<proj>/source` as its root. Nothing
// else ever copied the files there (they live in the global
// `paths.images_dir`, i.e. `output/images/<书>/`), so in a real run the
// project tree had an EMPTY images/ dir: the style session asking
// `view_image {path:"images/测试-概率论/<sha>.jpg"}` got "文件不存在"
// (18:45:59 in logs/latex_20260911_184017.log) and every chapter that
// kept a raster image had nothing to include.
//
// A per-FILE symlink is deliberate: `assemble.copyDir` walks with
// filepath.Walk, which does not descend into a symlinked DIRECTORY —
// per-file links are opened and copied as real files, a linked dir
// would break the build tree. Copy is the fallback (e.g. a share that
// refuses symlinks). Idempotent: existing entries are left alone.
func linkProjectImages(outDir, imagesDir string, tasks []*task) (linked, missing int) {
	if outDir == "" || imagesDir == "" {
		return 0, 0
	}
	for _, t := range tasks {
		dst := filepath.Join(outDir, filepath.FromSlash(t.imgPath))
		// pathExists 跟随软链：只有**能读到内容**才算已就位。曾经这里写成
		// `pathExists(dst) || isSymlink(dst)`，于是断链（软链自身存在、目标
		// 不解析）被当成"已铺好"而永久跳过——源路径修好了也不会自愈。
		if pathExists(dst) {
			continue
		}
		src, err := resolveImageFile(imagesDir, t.imgPath, subjectOf(t.mdName))
		if err != nil {
			missing++
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			missing++
			continue
		}
		// linkAbs 存**绝对**目标：os.Symlink 会原样保存目标串，而内核按
		// "软链所在目录"解析它。配置里的 paths.images_dir 是相对路径
		// （./output/images），直接拿去建链就得到
		// <proj>/source/images/<书>/output/images/<书>/<sha>.jpg 这种死链，
		// 下游 view_image / 复制 / assemble 全报 "no such file or directory"。
		// 断链会被 linkAbs 替换掉（自愈），实文件则原样保留。
		if err := linkAbs(src, dst); err != nil {
			if cerr := copyFile(src, dst); cerr != nil {
				missing++
				continue
			}
		}
		linked++
	}
	return linked, missing
}

// repairProjectImageLinks 把项目 source 树里**断掉**的图片软链重新指回全局
// paths.images_dir。linkProjectImages 只在图片阶段的开头跑（还要有任务表），
// 而 assemble/样式会话可能在只跑单个阶段的调用里直接面对上次留下的死链——
// 那时整本书的编译会以 "no such file or directory" 中止。幂等：能读到的条目
// 一个都不动。
func (r *Runner) repairProjectImageLinks(proj string) (fixed int) {
	imagesDir := r.cfg.Paths.ImagesDir
	if imagesDir == "" {
		return 0
	}
	root := filepath.Join(proj, "source")
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil //nolint:nilerr // 单条读不到不影响整棵树
		}
		if info.Mode()&os.ModeSymlink == 0 || pathExists(p) {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil //nolint:nilerr
		}
		src, serr := resolveImageFile(imagesDir, filepath.ToSlash(rel),
			subjectOf(filepath.Base(proj)))
		if serr != nil {
			r.log.LogWarning(0, "[images] 断链且源文件缺失:", rel)
			return nil
		}
		if lerr := linkAbs(src, p); lerr != nil {
			r.log.LogWarning(0, "[images] 修复软链失败:", rel, lerr)
			return nil
		}
		r.log.Log(0, "[images] 修复软链:", rel)
		fixed++
		return nil
	})
	return fixed
}

// isSymlink reports a symlink entry even when it is broken (a re-run must
// not create a second link on top of one whose target moved).
func isSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func resolveImageFile(imagesDir, imgPath, subject string) (string, error) {
	rel := imgPath
	if i := strings.Index(imgPath, "/"); i >= 0 {
		rel = imgPath[i+1:]
	}
	if full := filepath.Join(imagesDir, rel); fileExists(full) {
		return full, nil
	}
	if subject != "" {
		if alt := filepath.Join(imagesDir, subject, filepath.Base(imgPath)); fileExists(alt) {
			return alt, nil
		}
	}
	return "", os.ErrNotExist
}

// vectorTexBase 是"这张图的成品/会话叫什么"的唯一来源（P53 抽出来是为了能
// 反查：给一条作图转录名，找回它对应哪张图的 progress 记录）。
// 形如 <md名>__<图片基名>__<类别/图注标签>。
func vectorTexBase(mdName, imgPath, label string) string {
	imgBase := sanitizeName(strings.TrimSuffix(filepath.Base(imgPath), filepath.Ext(imgPath)))
	base := imgBase + "__" + sanitizeName(label)
	if base == "__" || len(base) < 3 {
		base = imgBase
	}
	if base == "" {
		return ""
	}
	return sanitizeName(strings.TrimSuffix(mdName, filepath.Ext(mdName))) + "__" + base
}

// firstNonEmpty 取第一个非空字符串（退回原因这类"有就用、没有给一句兜底"的场合）。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
