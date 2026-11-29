package mineru

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mineru-tools/pkg/util"
)

// SupportedExtensions lists the file extensions that MinerU accepts,
// lower-cased and including the leading dot. It mirrors the Python
// SUPPORTED_EXTENSIONS set exactly.
var SupportedExtensions = map[string]bool{
	".pdf":  true,
	".png":  true,
	".jpg":  true,
	".jpeg": true,
	".jp2":  true,
	".webp": true,
	".gif":  true,
	".bmp":  true,
	".doc":  true,
	".docx": true,
	".ppt":  true,
	".pptx": true,
	".xls":  true,
	".xlsx": true,
	".html": true,
}

// IsSupported reports whether path has a supported extension. The
// comparison is case-insensitive, matching the Python `f.suffix.lower()`.
func IsSupported(path string) bool {
	return SupportedExtensions[strings.ToLower(filepath.Ext(path))]
}

// ProcessSingleFile runs the full lifecycle for one file: resume if a
// previous task exists, otherwise create a new upload task and poll to
// completion. The state file lives in statusDir as "<stem>_task.json".
//
// The returned TaskStatus tells the caller whether the file completed
// now (TaskDone), was already complete on disk (TaskSkip), or failed
// in this run (TaskFail — including poll timeouts).
func ProcessSingleFile(client *MinerUClient, filePath, outputDir, statusDir string) (string, TaskStatus) {
	fileName := filepath.Base(filePath)
	stem := util.BaseNameNoExt(filePath)
	jsonPath := filepath.Join(statusDir, stem+"_task.json")
	if err := os.MkdirAll(statusDir, 0o755); err != nil {
		consolePrintf("[%s] 创建状态目录失败: %v\n", fileName, err)
		return fileName, TaskFail
	}
	if err := client.pool.bindStore(statusDir); err != nil {
		consolePrintf("[%s] 加载 token 池状态失败: %v\n", fileName, err)
		return fileName, TaskFail
	}
	var info TaskInfo
	if raw, err := os.ReadFile(jsonPath); err == nil && json.Unmarshal(raw, &info) == nil {
		if info.Status == "done" && hasCoreOutput(filepath.Join(outputDir, stem)) {
			consolePrintf("[%s] [跳过] 已完成\n", fileName)
			return fileName, TaskSkip
		}
		if info.BatchID != "" && (info.Status == "running" || info.Status == "timeout" || info.Status == "done") {
			bound, err := client.forTask(&info)
			if err != nil {
				info.LastError = err.Error()
				saveTaskState(fileName, jsonPath, &info)
				consolePrintf("[%s] %v\n", fileName, err)
				return fileName, TaskFail
			}
			info.TokenID = bound.tokenID
			info.TokenGeneration = bound.tokenGeneration
			if info.OutputFolder == "" {
				info.OutputFolder = stem
			}
			if !saveTaskState(fileName, jsonPath, &info) {
				return fileName, TaskFail
			}
			consolePrintf("[%s] 恢复任务 %s（%s）...\n", fileName, info.BatchID, client.pool.label(bound.tokenID))
			result, _ := bound.GetBatchResults(info.BatchID)
			// An authentication/network error is not proof that the batch expired.
			// Never resubmit a resumable task under another credential on that basis.
			if result == nil || result.Code != 0 || len(result.Data.ExtractResult) == 0 {
				info.LastError = "查询旧任务失败，保留原批次；请稍后续跑"
				saveTaskState(fileName, jsonPath, &info)
				consolePrintf("[%s] %s\n", fileName, info.LastError)
				return fileName, TaskFail
			}
			item := result.Data.ExtractResult[0]
			if item.State == "done" && item.FullZipURL != "" {
				if err := bound.DownloadAndExtract(fileName, item.FullZipURL, outputDir, info.OutputFolder); err != nil {
					consolePrintf("[%s] 恢复下载失败: %v\n", fileName, err)
					return fileName, TaskFail
				}
				info.Status = "done"
				info.LastError = ""
				info.PendingSince = ""
				if !saveTaskState(fileName, jsonPath, &info) {
					return fileName, TaskFail
				}
				if _, _, err := client.pool.observeQueue(bound.credential(), info.BatchID, false, "", bound.now(), time.Duration(client.cfg.QueueRotateAfter)*time.Second); err != nil {
					return fileName, TaskFail
				}
				return fileName, TaskDone
			}
			if item.State != "failed" {
				previousSince := info.PendingSince
				bound.updateQueueState(&info, item, bound.now())
				if !saveTaskState(fileName, jsonPath, &info) {
					return fileName, TaskFail
				}
				// Register the resume observation, including the original queue start.
				// Normal polling will handle any required migration to the pool's current.
				if _, _, err := client.pool.observeQueue(bound.credential(), info.BatchID, item.State == "pending" && !info.ProcessingStarted, previousSince, bound.now(), time.Duration(client.cfg.QueueRotateAfter)*time.Second); err != nil {
					return fileName, TaskFail
				}
				return fileName, client.runBoundTask(bound, filePath, fileName, &info, jsonPath, outputDir)
			}
			consolePrintf("[%s] 旧任务已失败，重新提交...\n", fileName)
		}
	}
	bound := client.forNewTask()
	batchID, err := bound.CreateUploadTask(filePath)
	if err != nil || batchID == "" {
		return fileName, TaskFail
	}
	info = TaskInfo{File: fileName, BatchID: batchID, CreatedAt: client.now().Format(time.RFC3339Nano), Status: "running", OutputFolder: stem, TokenID: bound.tokenID, TokenGeneration: bound.tokenGeneration}
	if !saveTaskState(fileName, jsonPath, &info) {
		return fileName, TaskFail
	}
	consolePrintf("[%s] 任务已创建: %s（%s）\n", fileName, batchID, client.pool.label(bound.tokenID))
	return fileName, client.runBoundTask(bound, filePath, fileName, &info, jsonPath, outputDir)
}

// hasAnyFile reports whether dir contains at least one entry. The
// Python reference uses `any(output_folder.iterdir())` which is true
// for any entry, including subdirectories. It is kept for callers that
// only care about the directory being non-empty.
func hasAnyFile(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return len(entries) > 0
}

// coreOutputFile is the relative path of the canonical MinerU result
// document that must exist for an output folder to be considered
// "really done". full.md is the consolidated Markdown produced by
// MinerU; it is always written when the task succeeds. We deliberately
// avoid the "any entry present" heuristic from the Python reference
// because a partially extracted zip can leave stray directories
// (e.g. an empty images/) that would otherwise be mistaken for
// completion.
const coreOutputFile = "full.md"

// hasCoreOutput reports whether dir contains the canonical MinerU
// output file and that file is non-empty.
func hasCoreOutput(dir string) bool {
	path := filepath.Join(dir, coreOutputFile)
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !info.IsDir() && info.Size() > 0
}

// ProcessFilesConcurrent runs ProcessSingleFile across files with at
// most maxConcurrent workers, and returns the count of (done, skip,
// fail). The status directory is created if missing. The function is
// safe to call with an empty slice; in that case it prints the same
// error message as the Python reference and returns (0, 0, 0).
func ProcessFilesConcurrent(
	client *MinerUClient,
	files []string,
	outputDir, statusDir string,
	maxConcurrent int,
) (int, int, int) {
	if len(files) == 0 {
		consolePrintln("[错误] 没有找到需要处理的文件")
		return 0, 0, 0
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}

	consolePrintf("找到 %d 个文件，并发数: %d\n", len(files), maxConcurrent)

	if err := os.MkdirAll(statusDir, 0o755); err != nil {
		consolePrintf("[错误] 创建状态目录失败: %v\n", err)
		return 0, 0, 0
	}

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		doneN int
		skipN int
		failN int
		sem   = make(chan struct{}, maxConcurrent)
	)

	for _, f := range files {
		wg.Add(1)
		sem <- struct{}{}
		go func(filePath string) {
			defer wg.Done()
			defer func() { <-sem }()

			defer func() {
				if r := recover(); r != nil {
					consolePrintf("[%s] 处理异常: %v\n", filepath.Base(filePath), r)
					mu.Lock()
					failN++
					mu.Unlock()
				}
			}()

			_, status := ProcessSingleFile(client, filePath, outputDir, statusDir)
			mu.Lock()
			switch status {
			case TaskDone:
				doneN++
			case TaskSkip:
				skipN++
			default:
				failN++
			}
			mu.Unlock()
		}(f)
	}

	wg.Wait()

	consolePrintln()
	consolePrintln(strings.Repeat("=", 50))
	consolePrintf("处理完成: %d 成功, %d 跳过, %d 失败/超时\n", doneN, skipN, failN)
	consolePrintln(strings.Repeat("=", 50))

	return doneN, skipN, failN
}
