package latex

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"mineru-tools/internal/prompts"
	"mineru-tools/internal/session"
)

// assemblePhase builds the full book: clean build dir, main.tex + cls
// + figures + chapters, compiles (2 passes for refs), spawns a fix
// session on failures, then copies the final artefacts to out/ and
// writes the single-file standalone.tex.
func (r *Runner) assemblePhase(proj string) error {
	clsName := classNameOfFile(filepath.Join(proj, "style"))
	if clsName == "" {
		return fmt.Errorf("未找到样式 cls")
	}
	buildDir := filepath.Join(proj, "build")
	outDir := filepath.Join(proj, "out")

	// Clean build dir.
	os.RemoveAll(buildDir)
	if err := os.MkdirAll(filepath.Join(buildDir, "chapters"), 0o755); err != nil {
		return err
	}
	if err := copyFile(filepath.Join(proj, "style", clsName+".cls"), filepath.Join(buildDir, clsName+".cls")); err != nil {
		return err
	}
	// 整个样式包（cls/sty/manual/example）作为构建树的基础：终审会话
	// 需要它来整理全书、核对章节用法。
	if err := copyDir(filepath.Join(proj, "style"), buildDir); err != nil {
		return err
	}
	// Figures and raster assets from the level-2 source pass.
	//
	// 先自愈：上一次运行可能在项目 source 树里留下了一批断链（相对目标
	// 的软链），而 filepath.Walk 会走进断链并让 copyFile 以
	// "open …/source/images/<书>/<sha>.jpg: no such file or directory" 整段
	// 中止——一条取不到的图不该毁掉跑了一刻钟的 assemble。
	if n := r.repairProjectImageLinks(proj); n > 0 {
		r.log.Log(0, "[images] assemble 前修复断链:", strconv.Itoa(n), "个")
	}
	for _, asset := range []string{"figures", "images", "tikz"} {
		src := filepath.Join(proj, "source", asset)
		if fileExists(src) {
			skipped, err := copyDirReport(src, filepath.Join(buildDir, asset))
			if err != nil {
				return err
			}
			for _, sk := range skipped {
				r.log.LogWarning(0, "[assemble] 跳过取不到的插图（不中止）:", sk)
			}
		}
	}
	// Chapter .tex files: the WHOLE chapters tree is copied so a chapter
	// that submitted extra files (chapters/<base>/…) keeps its relative
	// structure. Only top-level .tex files become \input targets.
	texs, _ := filepath.Glob(filepath.Join(proj, "work", "chapters", "*.tex"))
	if len(texs) == 0 {
		return fmt.Errorf("没有已转换的章节 .tex")
	}
	sort.Strings(texs)
	if err := copyDir(filepath.Join(proj, "work", "chapters"), filepath.Join(buildDir, "chapters")); err != nil {
		return err
	}

	// T44：assemble 资源盘点——编译前列出 build 树就位了什么、缺什么：
	// cls/figures/images/章节的文件数，以及每章 .tex 里的 \includegraphics
	// 引用是否都能在 build 树解析到（缺失逐条告警，不中止——缺图不该毁掉
	// 跑了一刻钟的 assemble，但要让人一眼看出结构对不对）。
	r.preflightAssemble(buildDir, clsName)

	// main.tex.
	var in strings.Builder
	for _, f := range texs {
		fmt.Fprintf(&in, "\\input{chapters/%s}\n", filepath.Base(f))
	}
	// 续跑短路（T39）：上次终审成功时已把终审产物（修订后的章节 +
	// main.tex/frontmatter 等顶层文件）回写 work/final_review/ 与
	// work/chapters/。若这些文件自上次终审后没变（convert 没重跑），
	// 重建出的树与上次终审后的一致，直接沿用持久化状态、跳过终审会话。
	frCurrent := finalReviewStateCurrent(proj)
	// T85：上次终审/修复会话**失败**时落的中断态——指纹一致就把半成品
	// 编辑恢复到重建树里，会话从转录续跑（见 finalReview/fixSession）。
	frPartial := !frCurrent && finalReviewPartialCurrent(proj)

	mainTex := "\\documentclass{" + clsName + "}\n" +
		"\\graphicspath{{figures/}}\n" +
		inputPathLine +
		"\\begin{document}\n" + in.String() + "\\end{document}\n"
	if err := os.WriteFile(filepath.Join(buildDir, "main.tex"), []byte(mainTex), 0o644); err != nil {
		return err
	}
	if frCurrent {
		// 用回写的终审版 main.tex/顶层文件覆盖刚生成的骨架。
		if err := applyFinalReviewState(proj, buildDir); err != nil {
			r.log.LogWarning(0, "[final-review] 恢复终审产物失败，改为重跑终审:", err)
			frCurrent = false
		} else {
			r.log.Log(0, "[final-review] 章节未变且上次终审已回写——沿用终审产物，跳过终审会话")
		}
	} else if frPartial {
		// 中断态：顶层 .tex（终审加的 frontmatter 等）恢复进构建树；
		// 章节改动已在 work/chapters（构建拷贝自动带上）。
		if err := applyFinalReviewState(proj, buildDir); err != nil {
			r.log.LogWarning(0, "[final-review] 恢复中断态失败，改为全新会话:", err)
			frPartial = false
		} else {
			r.log.Log(0, "[final-review] 检测到上次中断的终审/修复产物——恢复编辑现场，会话将续跑")
		}
	}

	// T324：终审/修复回写过的 main.tex 可能没有 \input@path，补一次（幂等）。
	if err := ensureInputPath(filepath.Join(buildDir, "main.tex")); err != nil {
		r.log.LogWarning(0, "[assemble] 补 \\input@path 失败（子章节 \\input 路径可能解析不到）:", err)
	}

	// T49：成品 PDF 要可导航（书签 + 跳转点）。cls 通常不加载 hyperref
	// （kyexam.cls 实测就没有），骨架与终审版 main.tex 都可能是——编译前
	// 幂等地补上 hyperref 与逐章 \pdfbookmark（章节标题取划分阶段 md 的
	// 首个标题行，缺失退 base 名）。
	if err := ensurePDFBookmarks(proj, buildDir); err != nil {
		r.log.LogWarning(0, "[assemble] PDF 书签注入失败（不影响编译）:", err)
	}

	// Compile (2 passes for TOC/refs).
	start := time.Now()
	// 全书是多文件工程（main.tex + chapters/*.tex + cls + figures）：
	// 有 latexmk 就整轮构建（多遍 + 参考文献），否则退回两遍编译。
	res := r.comp.CompileFull(buildDir, "main.tex")
	LogCompileResult(r.log, 1, "book", res, time.Since(start))
	if !res.OK {
		// 编译失败是正常的工作状态（会话需要编译才能看到报错），
		// 不是阶段失败：交给修复会话在构建树里迭代。修复会话最终
		// 也没能让它编译通过时才告警，产物照样交付。
		if err := r.fixSession(proj, buildDir, res.Err, frPartial); err != nil {
			r.log.LogWarning(0, "[assemble] 修复会话未能在上限内让全书编译通过:", err)
			r.phaseNote()("[assemble] 修复未完成，交付现有产物")
		} else if perr := persistFinalReviewPartial(proj, buildDir); perr != nil {
			// T325：修复成功也要把树回写。修复会话的改动只在临时的构建树里，
			// 而 assemble 每次开头都 RemoveAll(build)——不回写的话，停在终审
			// 后下次再跑，编译又失败、又开一条全新修复会话，几十轮白烧（真实
			// 发生过：同一本书连修两轮）。回写成中断态而不是完成态：它只解锁
			// "恢复现场 + 从终审接着跑"，绝不会被当成"终审已完成"。
			r.log.LogWarning(0, "[assemble] 回写修复产物失败（下次会重修）:", perr)
		} else {
			r.log.Log(0, "[assemble] 修复产物已回写工作区——下次运行从终审接着跑，不再重修")
		}
	}
	// 汇总/终审会话：核对成品 PDF（封面/目录/顺序/页码/图表/版面）、
	// 整理目录结构，并重新构建 —— 它以 submit 作为"全书定稿"的标记。
	if r.cfg.Latex.Compile.FinalReviewEnabled() && !frCurrent && fileExists(filepath.Join(buildDir, "main.pdf")) {
		if err := r.finalReview(proj, buildDir, texs, frPartial); err != nil {
			r.log.LogWarning(0, "[final-review] 终审会话未通过（保留已编译全书）:", err)
			// T101：阶段行也带上原因——警告行混在滚动区里容易被忽略，
			// 用户盯着的是定格的阶段行。
			reason := strings.SplitN(err.Error(), "\n", 2)[0]
			if len(reason) > 160 {
				reason = reason[:160] + "…"
			}
			r.phaseNote()("[final-review] 终审未通过（保留已编译全书）：" + reason)
		}
	} else if r.cfg.Latex.Compile.FinalReviewEnabled() {
		r.log.LogWarning(0, "[final-review] 没有可用的全书 PDF，跳过终审")
	}

	// 交付：整棵构建树 → out/（去掉编译中间文件），结构以终审会话
	// 实际产出的目录为准（书不同结构可以不同），book.pdf 为成品别名。
	if err := deliverBook(buildDir, outDir); err != nil {
		return err
	}
	pdf := filepath.Join(buildDir, "main.pdf")
	if !fileExists(pdf) {
		return fmt.Errorf("全书编译未产出 PDF（源码树已交付到 %s，可查看 build 日志）", outDir)
	}
	if err := copyFile(pdf, filepath.Join(outDir, "book.pdf")); err != nil {
		return err
	}

	// standalone.tex: single file with every local \input inlined (no compile
	// needed; easy for AI consumption and archival). 内联跟着 main.tex 走——终审
	// 会话可能重排、改名章节文件，甚至换成另一套 \input；只看目录里的 .tex
	// 会把它们漏在外面。
	standalone, err := buildStandaloneTex(filepath.Join(buildDir, "main.tex"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(proj, "standalone.tex"), []byte(standalone), 0o644); err != nil {
		return err
	}
	_ = copyFile(filepath.Join(proj, "standalone.tex"), filepath.Join(outDir, "standalone.tex"))

	// T42：最终 PDF 同时复制到项目根外侧（<latex_project>/<项目名>.pdf），
	// 不用翻进工作区找成品；失败只告警（out/ 里的交付不受影响）。
	outer := filepath.Join(filepath.Dir(proj), filepath.Base(proj)+".pdf")
	if err := copyFile(filepath.Join(outDir, "book.pdf"), outer); err != nil {
		r.log.LogWarning(0, "[assemble] 复制最终 PDF 到项目根外侧失败:", err)
	} else {
		r.log.Log(0, "[assemble] 最终 PDF 已复制到:", outer)
	}

	r.log.Log(0, "[assemble] 全书编译完成:", filepath.Join(outDir, "book.pdf"))
	r.log.Log(0, "[assemble] 单文件版:", filepath.Join(proj, "standalone.tex"))
	return nil
}

// bookSessionTools is the toolset shared by the build doctor and the
// final review session: a full workspace on the assembled book tree
// (read/write/edit/grep/bash + compile + view_pdf/view_image + fonts)
// with the project (original markdown, chapters, style) readable
// read-only.
func (r *Runner) bookSessionTools(proj, buildDir string, compile *CompileTexTool, submit *SubmitDoneTool) []session.Tool {
	bashTmp, cleanBashTmp := r.sessionBashTemp(proj, "bash_build")
	defer cleanBashTmp()
	tools := []session.Tool{
		&ReadFileTool{Root: buildDir, AltRoots: []AltRoot{{Label: "project", Dir: r.projectRoot()}}},
		&WriteWorkFileTool{Root: buildDir, AnyExt: true},
		&EditWorkFileTool{Root: buildDir},
		&GrepTool{Root: buildDir, AltRoots: []AltRoot{{Label: "project", Dir: r.projectRoot()}}},
		&WorkBashTool{Root: buildDir, Mounts: r.sessionMounts(kindBook, buildDir), TmpDir: bashTmp, MaxOutput: r.cfg.BashMaxOutput(), Sandbox: r.cfg.BashSandboxEnabled(), Python: r.pythonEnv(proj), Log: r.log, Tid: 1},
		compile,
		&ViewPDFTool{Mounts: r.sessionMounts(kindBook, buildDir), Comp: r.comp, SoftMax: r.cfg.ViewPDFMax(), WarnRatio: r.cfg.ViewWarnRatio()},
		// T104：project AltRoot——终审/修复可直接看原书位图
		// （project:source/images/<书>/<file>），不必翻原书页。
		&ViewImageTool{Root: buildDir, AltRoots: []AltRoot{{Label: "project", Dir: r.projectRoot()}}, BareSearch: true, SoftMax: r.cfg.ViewImageMax(), WarnRatio: r.cfg.ViewWarnRatio()},
		&ListFontsTool{FontsDir: r.cfg.Paths.Fonts},
		submit,
	}
	// 原书页面：核对真实版面/图表来源（原书 PDF 走 view_pdf 的 source 挂载）。
	tools = append(tools, r.sourcePageTools()...)
	return tools
}

// fixSession spawns the build-doctor session. It is a full workspace
// session on the build tree: read/write/edit/grep/bash + compile +
// view_pdf/view_image + fonts, so it can restructure the assembled
// project (multi-file, resources) and verify the PDF itself.
func (r *Runner) fixSession(proj, buildDir, firstErr string, resume bool) error {
	r.log.LogWarning(0, "[assemble] 全书编译失败，启动修复会话:", firstErr)
	// T70：bookfix_model 独立配模型；空 = 沿用 convert 模型。
	fixKey := r.cfg.Latex.StyleFix.BookFixModel
	if fixKey == "" {
		fixKey = r.cfg.Latex.ConvertModel
	}
	client := r.clientFor(fixKey)
	modelCfg := r.modelOf(fixKey)
	tuning := r.cfg.LatexSession("convert")
	compile := &CompileTexTool{Comp: r.comp, Root: buildDir, MainFile: "main.tex", Tag: "book", Log: r.log, Tid: 1}
	submit := &SubmitDoneTool{Label: "the build fix"}
	tools := r.bookSessionTools(proj, buildDir, compile, submit)
	sess := session.NewSession(client, modelCfg, tuning, renderPrompt(prompts.Must(prompts.FixSystem), tuning, r.outputLang()), tools, r.log, 1, "fix")

	// 转录挂到 work/sessions/（T39）：修复会话在 WebUI 可见、进成本表。
	// T85：上次失败时已把当时的树改动回写成中断态并在本次恢复了——
	// 转录可以续跑（与 convert 同一套 LoadTranscriptStats 模式），不再
	// 把几十轮修复从头再烧；无中断态（或转录读不出来）才归档重来。
	trPath := filepath.Join(proj, "work", "sessions", "book_fix.jsonl")
	resumed := false
	resumeSkip := false
	fixStart := time.Now()
	var resumeMsgs []session.ChatMessage
	if resume {
		if msgs, st, err := session.LoadTranscriptStats(trPath); err != nil {
			r.log.LogWarning(0, "[fix] 转录读取失败（忽略，按全新会话继续）:", err)
		} else if len(msgs) > 0 {
			sess.SetMessages(msgs)
			sess.SeedCounters(st.Rounds, st.Tools)
			resumed, resumeMsgs = true, msgs
			resumeLog(r.log, 1, "fix", trPath, msgs, st)
			if replaySubmit(r.log, 1, "fix", submit, st) {
				resumeSkip = true
			}
			fixStart = time.Now().Add(-st.Active)
		}
	}
	if !resumed {
		archivePrevTranscript(trPath)
	}
	if tr, terr := session.NewTranscript(trPath); terr == nil {
		sess.SetTranscript(tr)
		defer tr.Close()
	}
	fixHook, fixClose := r.livePhaseRowAt("assemble/fix", "fix", fixStart)
	sess.SetProgressHook(fixHook)
	defer fixClose()

	lastErr := firstErr
	for attempt := 0; attempt < r.cfg.Latex.Compile.MaxFixRounds && !resumeSkip; attempt++ {
		userText := "The full-book compile failed:\n\n" + truncateStr(lastErr, 8000) +
			"\n\nRead the failing file, apply a minimal edit_file, then compile {path: \"main.tex\"} (engine \"latexmk\" for a full multi-pass build) and check the result with view_pdf."
		if attempt > 0 {
			userText = "Still failing:\n\n" + truncateStr(lastErr, 8000)
		}
		if resumed && attempt == 0 {
			userText = resumeUserText(resumeMsgs, "The session was interrupted earlier (an API error or a killed process). The build tree has been restored to the exact state your edits left it in. Continue from where you left off: re-run compile {path: \"main.tex\"} to confirm the current state, finish the remaining fixes, then submit.")
		}
		if _, err := sess.Run(session.RunOptions{UserText: userText}); err != nil {
			// T85：失败时把当前的树改动落成中断态——下次运行恢复现场
			// 并从转录续跑，不从头重烧。
			if perr := persistFinalReviewPartial(proj, buildDir); perr != nil {
				r.log.LogWarning(0, "[fix] 回写中断态失败（续跑将从头开始）:", perr)
			}
			return fmt.Errorf("修复会话失败: %w", err)
		}
		if compile.LastOK {
			if !r.remindSubmit(sess, 1, "[assemble]", "fix", "submit", func() bool { return submit.Submitted }) {
				return fmt.Errorf("修复会话编译通过但未显式提交（已提醒两次）")
			}
			return nil
		}
		start := time.Now()
		res := r.comp.CompileFull(buildDir, "main.tex")
		LogCompileResult(r.log, 1, "book-fix", res, time.Since(start))
		if res.OK {
			if !r.remindSubmit(sess, 1, "[assemble]", "fix", "submit", func() bool { return submit.Submitted }) {
				return fmt.Errorf("修复会话编译通过但未显式提交（已提醒两次）")
			}
			return nil
		}
		lastErr = res.Err
		r.log.LogWarning(1, "[assemble] 修复第", strconv.Itoa(attempt+1), "轮后仍失败")
	}
	return fmt.Errorf("全书编译在 %d 轮修复内未通过", r.cfg.Latex.Compile.MaxFixRounds)
}

// finalReview runs the book-doctor session on an ALREADY COMPILED book:
// it reads the finished PDF (and the original pages / chapter markdown)
// and does the final consolidation — front matter, TOC, chapter order,
// page numbering, figure placement, layout — then recompiles. Capped by
// latex.compile.max_fix_rounds.
func (r *Runner) finalReview(proj, buildDir string, texs []string, resume bool) error {
	rounds := r.cfg.Latex.Compile.MaxFixRounds
	if rounds <= 0 {
		rounds = 1
	}
	r.log.Log(0, "[final-review] 启动终审会话（上限", strconv.Itoa(rounds), "轮）")
	compile := &CompileTexTool{Comp: r.comp, Root: buildDir, MainFile: "main.tex", Tag: "final-review", Log: r.log, Tid: 1}
	submit := &SubmitDoneTool{Label: "the final review"}
	// T70：final_review_model 独立配模型；空 = 沿用 convert 模型。
	frKey := r.cfg.Latex.StyleFix.FinalReviewModel
	if frKey == "" {
		frKey = r.cfg.Latex.ConvertModel
	}
	// T327：终审有自己的调优块（轮次默认 256），其余字段继承 convert。
	frTuning := r.cfg.LatexSession("final-review")
	sess := session.NewSession(r.clientFor(frKey), r.modelOf(frKey),
		frTuning, renderPrompt(prompts.Must(prompts.FinalReviewSystem), frTuning, r.outputLang()),
		r.bookSessionTools(proj, buildDir, compile, submit), r.log, 1, "final-review")
	// 转录挂到 work/sessions/final_review.jsonl（T39）：终审会话在 WebUI
	// 可见、进成本表。T39 完成态：成功后回写 work/，续跑章节未变整段
	// 跳过。T85 中断态：失败时同样回写（state.partial.sha256），本次
	// 已把半成品编辑恢复进构建树 → 转录续跑（与 convert 同一套
	// LoadTranscriptStats 模式），几十轮终审不再从头重烧；只有全新书
	// 或章节变了才归档旧转录（*_prev）重开一场。
	trPath := filepath.Join(proj, "work", "sessions", "final_review.jsonl")
	resumed := false
	resumeSkip := false
	frStart := time.Now()
	var resumeMsgs []session.ChatMessage
	if resume {
		if msgs, st, err := session.LoadTranscriptStats(trPath); err != nil {
			r.log.LogWarning(0, "[final-review] 转录读取失败（忽略，按全新会话继续）:", err)
		} else if len(msgs) > 0 {
			sess.SetMessages(msgs)
			sess.SeedCounters(st.Rounds, st.Tools)
			resumed, resumeMsgs = true, msgs
			resumeLog(r.log, 1, "final-review", trPath, msgs, st)
			if replaySubmit(r.log, 1, "final-review", submit, st) {
				resumeSkip = true
			}
			frStart = time.Now().Add(-st.Active)
		}
	}
	if !resumed {
		archivePrevTranscript(trPath)
	}
	if tr, terr := session.NewTranscript(trPath); terr == nil {
		sess.SetTranscript(tr)
		defer tr.Close()
	}
	liveHook, liveClose := r.livePhaseRowAt("assemble/final-review", "final-review", frStart)
	sess.SetProgressHook(liveHook)
	defer liveClose()

	var chaps strings.Builder
	for _, f := range texs {
		fmt.Fprintf(&chaps, "- chapters/%s\n", filepath.Base(f))
	}
	pages, _ := pdfPageCount(filepath.Join(buildDir, "main.pdf"))
	first := prompts.Render(prompts.FinalReviewUser, map[string]string{
		"CHAPTERS":   chaps.String(),
		"PAGES_LINE": fmt.Sprintf("Compiled book.pdf: %d page(s).", pages),
	})

	lastErr := ""
	for attempt := 0; attempt < rounds; attempt++ {
		userText := first
		if attempt > 0 {
			userText = "The book still does not compile after your last edits:\n\n" + truncateStr(lastErr, 8000) +
				"\n\nFix it (edit_file / bash), compile {path:\"main.tex\", engine:\"latexmk\"}, verify with view_pdf, then submit."
		}
		if resumed && attempt == 0 && !resumeSkip {
			userText = resumeUserText(resumeMsgs, "The session was interrupted earlier (an API error or a killed process). The build tree has been restored to the exact state your edits left it in (chapters and top-level .tex files are all preserved). Continue from where you left off: re-check with compile {path:\"main.tex\"} and view_pdf, finish the remaining review, then submit.")
		}
		if _, err := sess.Run(session.RunOptions{UserText: userText}); err != nil {
			// T85：失败时把当前的树改动落成中断态——下次运行恢复现场
			// 并从转录续跑。
			if perr := persistFinalReviewPartial(proj, buildDir); perr != nil {
				r.log.LogWarning(0, "[final-review] 回写中断态失败（续跑将从头开始）:", perr)
			}
			return fmt.Errorf("终审会话失败: %w", err)
		}
		start := time.Now()
		res := r.comp.CompileFull(buildDir, "main.tex")
		LogCompileResult(r.log, 1, "final-review", res, time.Since(start))
		if res.OK {
			if !r.remindSubmit(sess, 1, "[final-review]", "final-review", "submit", func() bool { return submit.Submitted }) {
				// 编译通过但模型不提交：回写中断态后判失败，续跑从现场接着要提交。
				if perr := persistFinalReviewPartial(proj, buildDir); perr != nil {
					r.log.LogWarning(0, "[final-review] 回写中断态失败:", perr)
				}
				return fmt.Errorf("终审会话编译通过但未显式提交（已提醒两次）")
			}
			// 终审对构建树的整理（章节修订/frontmatter/main.tex 钩子）
			// 回写 work/：assemble 每次重建构建树，不回写的话续跑只能把
			// 几十轮终审从头再烧一遍（T39 的真实事故：进程死在终审完成
			// 后的收尾路上，下一跑全书重审 72→63 轮）。
			if err := persistFinalReviewState(proj, buildDir); err != nil {
				r.log.LogWarning(0, "[final-review] 回写终审产物失败（不影响交付，但续跑会重审）:", err)
			}
			finalPages, _ := pdfPageCount(filepath.Join(buildDir, "main.pdf"))
			r.log.Log(0, "[final-review] 终审完成，全书页数:", strconv.Itoa(finalPages))
			return nil
		}
		lastErr = res.Err
	}
	return fmt.Errorf("终审 %d 轮后全书仍编译失败: %s", rounds, lastErr)
}

// deliverBook copies the WHOLE build tree into out/ so the delivered
// structure is exactly what the sessions produced (extra front-matter
// folders, renamed or split chapters, added resources) — not a fixed
// file list. LaTeX intermediate files are skipped.
func deliverBook(buildDir, outDir string) error {
	if err := os.RemoveAll(outDir); err != nil {
		return err
	}
	// RemoveAll 连目录本身一起删掉，必须立即重建：Walk 只在"遇到目录项"
	// 时才 MkdirAll，而顶层文件按字典序排在目录前面时（REPORT.md 大写 R
	// < chapters 小写 c），copyFile 会写进一个不存在的 out/ 直接 ENOENT——
	// 整本书在最后一步交付时中止（T33）。
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	skipExt := map[string]bool{
		".aux": true, ".log": true, ".out": true, ".toc": true, ".fls": true,
		".fdb_latexmk": true, ".bbl": true, ".blg": true, ".nav": true,
		".snm": true, ".vrb": true, ".idx": true, ".ilg": true, ".ind": true,
		".synctex": true, ".lof": true, ".lot": true,
	}
	skipName := func(name string) bool {
		low := strings.ToLower(name)
		return strings.HasSuffix(low, ".synctex.gz")
	}
	return filepath.Walk(buildDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(buildDir, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(outDir, rel), 0o755)
		}
		if skipExt[strings.ToLower(filepath.Ext(p))] || skipName(info.Name()) {
			return nil
		}
		return copyFile(p, filepath.Join(outDir, rel))
	})
}

// buildStandaloneTex 把 main.tex（以及它 \input 进来的每一层）摊成一个文件：
// 章节、章节自己 \input 的子章节分片、子子章节、共享的 figures/motif_*.tex 全部
// 内联，剩下的只有图片（PDF/PNG 没法塞进单个 tex）。
//
// 现场教训（T265）：旧实现只认 main.tex 里 \input{chapters/xxx.tex} 这一层，子会话
// 交给父会话的分片（\input{chapters/<章>/children/…}、以及章节用 \input@path 指路
// 的 \input{<子章>/part01.tex}）全部留在外面——那份"单文件版"仍有上百条 \input，
// 离开构建树就编译不了。
//
// 只认构建树里**存在**的目标：找不到的、绝对路径、越界路径（..）原样保留——宁可
// 留一个能看懂的 \input，也不要悄悄吞掉一行。同一份文件可以被内联多次（同一张
// 图在多章出现），只有"文件正在内联中"才算环。
func buildStandaloneTex(mainTexPath string) (string, error) {
	data, err := os.ReadFile(mainTexPath)
	if err != nil {
		return "", err
	}
	in := &standaloneInliner{root: filepath.Dir(mainTexPath), onStack: map[string]bool{}}
	body := in.expand(string(data), in.root, 0)
	header := "% standalone.tex — merged single-file version of the book project\n" +
		"% Generated by docvision latex; compile this file directly if needed.\n" +
		"% 章节与共享 tex 片段已全部内联；图片仍在 figures/ 等目录里（不是二进制内嵌）。\n"
	return header + body, nil
}

// standaloneInputMaxDepth 是内联层数的保险：子章节三层、加上垫片文与前端文件，
// 正常不会超过它；超过就停手，把剩下的 \input 原样留着。
const standaloneInputMaxDepth = 8

var reTexInput = regexp.MustCompile(`\\(?:input|include)\{([^}]+)\}`)

type standaloneInliner struct {
	root    string   // 构建树根（main.tex 所在目录）
	dirs    []string // 文档自己声明的 \input@path 搜索目录（相对构建树根）
	onStack map[string]bool
}

// expand 递归展开 body 里的 \input/\include。LaTeX 解析这类路径有三种来源，这里
// 按同样顺序找：包含它的那个文件的目录、构建树根、文档声明的 \input@path。
func (in *standaloneInliner) expand(body, fromDir string, depth int) string {
	in.collectInputPath(body)
	if depth > standaloneInputMaxDepth {
		return body
	}
	return reTexInput.ReplaceAllStringFunc(body, func(m string) string {
		sub := reTexInput.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		full, ok := in.resolve(strings.TrimSpace(sub[1]), fromDir)
		if !ok || in.onStack[full] {
			return m
		}
		inner, err := os.ReadFile(full)
		if err != nil {
			return m
		}
		in.onStack[full] = true
		inlined := in.expand(string(inner), filepath.Dir(full), depth+1)
		delete(in.onStack, full)
		rel, rerr := filepath.Rel(in.root, full)
		if rerr != nil {
			rel = full
		}
		return "% ==== " + filepath.ToSlash(rel) + " ====\n" + inlined
	})
}

// resolve 把一个 \input 目标落到磁盘上的 .tex 文件；只在构建树内找。
func (in *standaloneInliner) resolve(name, fromDir string) (string, bool) {
	rel := filepath.Clean(filepath.FromSlash(name))
	if rel == "." || filepath.IsAbs(rel) {
		return "", false
	}
	bases := []string{fromDir, in.root}
	for _, d := range in.dirs {
		bases = append(bases, filepath.Join(in.root, filepath.FromSlash(d)))
	}
	for _, base := range bases {
		cand := filepath.Join(base, rel)
		if !withinRoot(in.root, cand) {
			continue
		}
		for _, try := range []string{cand, cand + ".tex"} {
			if info, err := os.Stat(try); err == nil && !info.IsDir() {
				return try, true
			}
		}
	}
	return "", false
}

// collectInputPath 记下文档声明的 \input@path{{a/}{b/}}：章节用它把子章节的分片
// 目录挂进搜索路径，里面的 \input 就是裸的相对名字，靠这张表才找得到。
func (in *standaloneInliner) collectInputPath(body string) {
	const marker = "\\input@path"
	for i := 0; ; {
		j := strings.Index(body[i:], marker)
		if j < 0 {
			return
		}
		j += i + len(marker)
		k := strings.IndexByte(body[j:], '{')
		if k < 0 {
			return
		}
		k += j
		depth, entry := 0, strings.Builder{}
		for p := k; p < len(body); p++ {
			switch body[p] {
			case '{':
				depth++
				if depth > 1 {
					entry.Reset()
				}
			case '}':
				depth--
				if depth == 1 && entry.Len() > 0 {
					in.addDir(entry.String())
				}
				if depth == 0 {
					p = len(body)
				}
			default:
				if depth > 1 {
					entry.WriteByte(body[p])
				}
			}
			if depth == 0 {
				i = p
				break
			}
			i = p
		}
		if i >= len(body) {
			return
		}
	}
}

func (in *standaloneInliner) addDir(d string) {
	d = strings.TrimSpace(d)
	if d == "" || filepath.IsAbs(d) {
		return
	}
	for _, have := range in.dirs {
		if have == d {
			return
		}
	}
	in.dirs = append(in.dirs, d)
}

// withinRoot 挡住 ../ 越界：单文件版只该内联构建树里的东西。
func withinRoot(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// copyDir recursively copies a directory tree.
func copyDir(src, dst string) error {
	_, err := copyDirReport(src, dst)
	return err
}

// copyDirReport 是 copyDir 的"别死在一张图上"版本：断链（软链自身存在、
// 目标不解析）记进 skipped 而不是让整个复制失败。其余 IO 错误照旧上报——
// 真正的磁盘问题必须响，不能悄悄少拷。
func copyDirReport(src, dst string) (skipped []string, err error) {
	err = filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if info.Mode()&os.ModeSymlink != 0 && !pathExists(p) {
			skipped = append(skipped, p)
			return nil
		}
		if cerr := copyFile(p, target); cerr != nil {
			if info.Mode()&os.ModeSymlink != 0 && errors.Is(cerr, fs.ErrNotExist) {
				skipped = append(skipped, p)
				return nil
			}
			return cerr
		}
		return nil
	})
	return skipped, err
}

// ---------- T49：PDF 书签 ----------

// ensurePDFBookmarks 让成品 PDF 可导航：向 build/main.tex 幂等注入
// hyperref（若整个文档还没加载）与逐章 \pdfbookmark（放在每个
// \input{chapters/…} 前面，锚点 bk:<base>）。骨架版与终审持久化版
// main.tex 都过这里——两边都没 hyperref 时都能补上，已有的不重复加。
func ensurePDFBookmarks(proj, buildDir string) error {
	mainPath := filepath.Join(buildDir, "main.tex")
	data, err := os.ReadFile(mainPath)
	if err != nil {
		return err
	}
	main := string(data)
	hasHyperref := strings.Contains(main, "hyperref") || classLoadsHyperref(proj)
	// 终审会话可以自己按书的结构布置书签（提示词已告知此职责）——main.tex
	// 里只要已有任何 \pdfbookmark/\bookmark 行，就视为 AI 已接手，只补
	// hyperref、不再注入基线锚点（避免与 AI 的层级书签重复）。
	aiOwnsBookmarks := strings.Contains(main, "\\pdfbookmark") || strings.Contains(main, "\\bookmark")

	var b strings.Builder
	changed := false
	for _, line := range strings.SplitAfter(main, "\n") {
		trimmed := strings.TrimSpace(line)
		if !hasHyperref && strings.HasPrefix(trimmed, "\\documentclass") {
			b.WriteString(line)
			b.WriteString("\\usepackage[bookmarksnumbered,bookmarksopen,hidelinks]{hyperref}\n")
			hasHyperref = true
			changed = true
			continue
		}
		if base := chapterInputBase(trimmed); base != "" && !aiOwnsBookmarks {
			anchor := "bk:" + base
			if !strings.Contains(main, "{"+anchor+"}") {
				title, level := chapterBookmarkTitle(proj, base)
				fmt.Fprintf(&b, "\\pdfbookmark[%d]{%s}{%s}\n", level, escapeBookmark(title), anchor)
				changed = true
			}
		}
		b.WriteString(line)
	}
	if !changed {
		return nil
	}
	return os.WriteFile(mainPath, []byte(b.String()), 0o644)
}

// chapterInputBase 识别 "\input{chapters/<base>.tex}" 行，返回 base。
func chapterInputBase(line string) string {
	const pre = "\\input{chapters/"
	if !strings.HasPrefix(line, pre) || !strings.HasSuffix(line, "}") {
		return ""
	}
	name := strings.TrimSuffix(strings.TrimPrefix(line, pre), "}")
	if strings.ContainsAny(name, "/\\{}") {
		return ""
	}
	return strings.TrimSuffix(name, ".tex")
}

// chapterBookmarkTitle 取划分阶段的章节 md 首个标题行作书签文字与层级
// （转换单元按 markdown 标题边界拆分，首个标题的 # 数就是它在书里的真实
// 层级——#=0 层、##=1 层，clamp 到 0..3）。找不到时退回 base 名、0 层。
func chapterBookmarkTitle(proj, base string) (string, int) {
	for _, dir := range []string{filepath.Join(proj, "chapters"), filepath.Join(proj, "work", "chapters")} {
		data, err := os.ReadFile(filepath.Join(dir, base+".md"))
		if err != nil {
			continue
		}
		for _, ln := range strings.Split(string(data), "\n") {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "#") {
				hashes := len(ln) - len(strings.TrimLeft(ln, "#"))
				level := hashes - 1
				if level < 0 {
					level = 0
				}
				if level > 3 {
					level = 3
				}
				return strings.TrimSpace(strings.TrimLeft(ln, "#")), level
			}
			if ln != "" {
				break // 首个非空行不是标题就不再找（避免误取正文）
			}
		}
	}
	return base, 0
}

// escapeBookmark 转义 pdfbookmark 参数里的 LaTeX 特殊字符。
func escapeBookmark(s string) string {
	s = strings.ReplaceAll(s, "\\", "/")
	for _, c := range []string{"%", "&", "#", "_"} {
		s = strings.ReplaceAll(s, c, "\\"+c)
	}
	return s
}

// ---------- T44：assemble 资源盘点 ----------

// preflightAssemble 在进入编译前盘点 build 树：cls/figures/images/章节
// 各就位多少文件，以及逐章 .tex 的 \includegraphics 引用能否在树内解析。
// 缺失逐条告警但不中止（缺图不该中止整本书，见 T33 同款理由）。
func (r *Runner) preflightAssemble(buildDir, clsName string) {
	countDir := func(rel string) int {
		n := 0
		root := filepath.Join(buildDir, rel)
		_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
			}
			return nil
		})
		return n
	}
	figures := countDir("figures")
	images := countDir("images")
	texs, _ := filepath.Glob(filepath.Join(buildDir, "chapters", "*.tex"))
	clsOK := fileExists(filepath.Join(buildDir, clsName+".cls"))

	// \includegraphics（可带 [选项]）引用解析检查。
	total, missing := 0, []string{}
	for _, tex := range texs {
		data, err := os.ReadFile(tex)
		if err != nil {
			continue
		}
		for _, m := range includeGraphicsRe.FindAllStringSubmatch(string(data), -1) {
			total++
			rel := m[1]
			// 章节 .tex 在 buildDir/chapters/ 下；graphicspath 声明 figures/，
			// 引用也可能是相对 chapters/ 或树内绝对相对路径（images/…）。
			cands := []string{
				filepath.Join(buildDir, rel),
				filepath.Join(buildDir, "figures", rel),
				filepath.Join(filepath.Dir(tex), rel),
			}
			found := false
			for _, c := range cands {
				if fileExists(c) {
					found = true
					break
				}
			}
			if !found {
				missing = append(missing, filepath.Base(tex)+": "+rel)
			}
		}
	}
	state := "OK"
	if !clsOK || len(missing) > 0 {
		state = "有问题"
	}
	r.log.Log(0, fmt.Sprintf("[assemble] 资源盘点: cls=%v · 章节 %d · figures %d 文件 · images %d 文件 · 插图引用 %d/%d 就位 [%s]",
		clsOK, len(texs), figures, images, total-len(missing), total, state))
	for _, m := range missing {
		r.log.LogWarning(0, "[assemble] 插图引用解析不到:", m)
	}
}

// includeGraphicsRe 抽 \includegraphics[…]{path} 的路径。
var includeGraphicsRe = regexp.MustCompile(`\\includegraphics(?:\[[^\]]*\])?\{([^}]+)\}`)

// inputPathLine 让章节里的 \input{chapter_00X/children/...} 这类"相对 chapters/
// 的路径"在构建树里解析得到（T324）：主文件在构建根，子文件之间按 chapters/ 内的
// 相对路径互相引用；不给 \input@path，全书就只能靠修复会话逐个改路径——每次
// assemble 都要重烧一遍，因为修复只在临时构建树里生效。
const inputPathLine = "\\makeatletter\\def\\input@path{{chapters/}}\\makeatother\n"

// ensureInputPath 幂等地把 \input@path 注进 main.tex（必须在 \begin{document} 前）。
func ensureInputPath(mainPath string) error {
	data, err := os.ReadFile(mainPath)
	if err != nil {
		return err
	}
	main := string(data)
	if strings.Contains(main, "\\input@path") || main == "" {
		return nil
	}
	if i := strings.Index(main, "\n"); i >= 0 {
		main = main[:i+1] + inputPathLine + main[i+1:]
	} else {
		main = inputPathLine + main
	}
	return os.WriteFile(mainPath, []byte(main), 0o644)
}

// classLoadsHyperref 判断样式类是否已经加载 hyperref（T324）：类里有了再往
// main.tex 加一个 \usepackage[选项]{hyperref} 就是 "Option clash for package
// hyperref"，全书根本编不过去。
func classLoadsHyperref(proj string) bool {
	files, _ := filepath.Glob(filepath.Join(proj, "style", "*.cls"))
	for _, f := range files {
		if data, err := os.ReadFile(f); err == nil && strings.Contains(string(data), "hyperref") {
			return true
		}
	}
	return false
}
