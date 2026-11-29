package mineru

import (
	"time"

	"mineru-tools/pkg/util"
)

type pollOutcome int

const (
	pollFailed pollOutcome = iota
	pollDone
	pollTimedOut
	pollRotate
)

// Once parsing/conversion starts, this task stays with its owning token.
func (c *MinerUClient) updateQueueState(info *TaskInfo, item ExtractResultItem, now time.Time) bool {
	changed := false
	if (item.State == "running" || item.State == "converting" || item.ExtractProgress.ExtractedPages > 0) && !info.ProcessingStarted {
		info.ProcessingStarted = true
		changed = true
	}
	if item.State != "pending" || info.ProcessingStarted || c.cfg.QueueRotateAfter <= 0 || len(c.pool.tokens) < 2 {
		if info.PendingSince != "" {
			info.PendingSince = ""
			changed = true
		}
		return changed
	}
	since, err := time.Parse(time.RFC3339Nano, info.PendingSince)
	if err != nil || since.After(now) {
		info.PendingSince = now.Format(time.RFC3339Nano)
		changed = true
	}
	return changed
}

func saveTaskState(fileName, path string, info *TaskInfo) bool {
	if err := util.AtomicWriteJSON(path, info); err != nil {
		consolePrintf("[%s] 写入任务状态失败: %v\n", fileName, err)
		return false
	}
	return true
}

// One polling deadline spans all cyclic rotations. A switch does not cancel the
// old remote batch; its credential fingerprint remains available in history.
func (c *MinerUClient) runBoundTask(bound *MinerUClient, filePath, fileName string, info *TaskInfo, jsonPath, outputDir string) TaskStatus {
	start := c.now()
	info.TokenID = bound.tokenID
	info.TokenGeneration = bound.tokenGeneration
	if !saveTaskState(fileName, jsonPath, info) {
		return TaskFail
	}
	for {
		switch bound.pollBatchWithDisplay(fileName, info.BatchID, info, jsonPath, outputDir, start) {
		case pollDone:
			return TaskDone
		case pollTimedOut:
			info.Status = "running"
			saveTaskState(fileName, jsonPath, info)
			return TaskFail
		case pollFailed:
			return TaskFail
		case pollRotate:
			next := c.forNewTask()
			consolePrintf("[%s] token 池排队超时，%s → %s，重新创建并上传\n", fileName, c.pool.label(bound.tokenID), c.pool.label(next.tokenID))
			batchID, err := next.CreateUploadTask(filePath)
			if err != nil || batchID == "" {
				info.LastError = "排队轮换时创建或上传失败；保留原批次，下次运行可续跑"
				saveTaskState(fileName, jsonPath, info)
				return TaskFail
			}
			info.PreviousBatches = append(info.PreviousBatches, PreviousBatch{BatchID: info.BatchID, TokenID: info.TokenID, SwitchedAt: c.now().Format(time.RFC3339Nano)})
			info.BatchID = batchID
			info.TokenID = next.tokenID
			info.TokenGeneration = next.tokenGeneration
			info.CreatedAt = c.now().Format(time.RFC3339Nano)
			info.PendingSince = ""
			info.ProcessingStarted = false
			info.Status = "running"
			info.LastError = ""
			if !saveTaskState(fileName, jsonPath, info) {
				return TaskFail
			}
			bound = next
			consolePrintf("[%s] 轮换任务已创建；旧批次未取消，可能继续在后台处理\n", fileName)
		}
	}
}
