package mineru

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mineru-tools/internal/config"
)

type pollClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *pollClock) now() time.Time        { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *pollClock) sleep(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.at = c.at.Add(d) }
func usePollClock(c *MinerUClient) *pollClock {
	clock := &pollClock{at: time.Unix(100000, 0).UTC()}
	c.now = clock.now
	c.sleep = clock.sleep
	return clock
}
func resultZip(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	f, err := w.Create("full.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte("# completed")); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func testInput(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("sample upload"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
func writeTestJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProcessTokenPoolCyclesAndUsesCurrentForNewFiles(t *testing.T) {
	zipped := resultZip(t)
	var mu sync.Mutex
	owners := map[string]string{}
	counts := map[string]int{}
	var creates []string
	uploads := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		auth := r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/file-urls/batch":
			creates = append(creates, auth)
			batch := fmt.Sprintf("batch-%d", len(creates))
			owners[batch] = auth
			json.NewEncoder(w).Encode(UploadTaskResponse{Data: UploadTaskData{BatchID: batch, FileURLs: []string{server.URL + "/upload/" + batch}}})
		case r.Method == http.MethodPut:
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			uploads++
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/zip":
			w.Write(zipped)
		case r.Method == http.MethodGet:
			batch := filepath.Base(r.URL.Path)
			if auth != owners[batch] {
				t.Errorf("batch %s queried using wrong token", batch)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			counts[batch]++
			state := "pending"
			if batch == "batch-3" {
				if counts[batch] == 1 {
					state = "running"
				} else if counts[batch] >= 4 {
					state = "done"
				}
			}
			if batch == "batch-4" {
				state = "done"
			}
			item := ExtractResultItem{State: state, FullZipURL: server.URL + "/zip"}
			json.NewEncoder(w).Encode(BatchResult{Data: ExtractResultData{ExtractResult: []ExtractResultItem{item}}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	out := filepath.Join(root, "out")
	status := filepath.Join(root, "status")
	c := NewClient(config.MinerUConfig{APIBaseURL: server.URL, Token: "first-secret", Tokens: []string{"second-secret"}, QueueRotateAfter: 600, PollInterval: 300, UploadTimeout: 10})
	usePollClock(c)
	input := testInput(t, root, "book.pdf")
	if _, statusCode := ProcessSingleFile(c, input, out, status); statusCode != TaskDone {
		t.Fatalf("task failed: %v", statusCode)
	}
	var info TaskInfo
	raw, err := os.ReadFile(filepath.Join(status, "book_task.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	if len(info.PreviousBatches) != 2 || info.TokenGeneration != 2 || info.Status != "done" {
		t.Fatalf("bad state/history: %+v", info)
	}
	if strings.Contains(string(raw), "secret") {
		t.Fatal("token secret persisted in task JSON")
	}
	second := testInput(t, root, "next.pdf")
	if _, code := ProcessSingleFile(c, second, out, status); code != TaskDone {
		t.Fatal("next file failed")
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"Bearer first-secret", "Bearer second-secret", "Bearer first-secret", "Bearer first-secret"}
	if fmt.Sprint(creates) != fmt.Sprint(want) || uploads != 4 {
		t.Fatalf("rotation/current token mismatch: %v, uploads=%d", creates, uploads)
	}
}

func TestResumeKeepsOwnerAfterPoolSwitchAndReorder(t *testing.T) {
	zipped := resultZip(t)
	var polls, creates int
	var mu sync.Mutex
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			creates++
			t.Error("resumable task was recreated")
			w.WriteHeader(500)
			return
		}
		if r.URL.Path == "/zip" {
			w.Write(zipped)
			return
		}
		if r.Header.Get("Authorization") != "Bearer owner-secret" {
			t.Error("resume lost original token")
			w.WriteHeader(401)
			return
		}
		polls++
		state := "running"
		if polls > 1 {
			state = "done"
		}
		json.NewEncoder(w).Encode(BatchResult{Data: ExtractResultData{ExtractResult: []ExtractResultItem{{State: state, FullZipURL: server.URL + "/zip"}}}})
	}))
	defer server.Close()
	root := t.TempDir()
	status := filepath.Join(root, "status")
	if err := os.Mkdir(status, 0o700); err != nil {
		t.Fatal(err)
	}
	p := newTokenPool([]string{"owner-secret", "current-secret"})
	writeTestJSON(t, filepath.Join(status, "_token_pool.json"), tokenPoolState{TokenID: p.tokens[1].id, Generation: 1})
	writeTestJSON(t, filepath.Join(status, "book_task.json"), TaskInfo{File: "book.pdf", BatchID: "existing-batch", Status: "running", OutputFolder: "book", TokenID: p.tokens[0].id, PendingSince: time.Unix(1, 0).UTC().Format(time.RFC3339Nano)})
	c := NewClient(config.MinerUConfig{APIBaseURL: server.URL, Token: "current-secret", Tokens: []string{"owner-secret"}, QueueRotateAfter: 600, PollInterval: 300})
	usePollClock(c)
	if _, code := ProcessSingleFile(c, testInput(t, root, "book.pdf"), filepath.Join(root, "out"), status); code != TaskDone {
		t.Fatal("resume failed")
	}
	if creates != 0 || polls != 2 {
		t.Fatalf("unexpected calls: creates=%d polls=%d", creates, polls)
	}
	if c.pool.initial().id != p.tokens[1].id {
		t.Fatal("resuming running task changed the current pool token")
	}
}

func TestResumeMissingTokenDoesNotSendRequest(t *testing.T) {
	root := t.TempDir()
	status := filepath.Join(root, "status")
	if err := os.Mkdir(status, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestJSON(t, filepath.Join(status, "book_task.json"), TaskInfo{File: "book.pdf", BatchID: "existing", Status: "running", TokenID: "removed-token-fingerprint"})
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		t.Error("should not query with another credential")
	}))
	defer server.Close()
	c := NewClient(config.MinerUConfig{APIBaseURL: server.URL, Token: "different-token"})
	if _, code := ProcessSingleFile(c, testInput(t, root, "book.pdf"), filepath.Join(root, "out"), status); code != TaskFail {
		t.Fatal("missing owner was silently replaced")
	}
	if calls != 0 {
		t.Fatal("API was called")
	}
}

func TestPollTimeoutIncludesEmptyResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { json.NewEncoder(w).Encode(BatchResult{Code: -1}) }))
	defer server.Close()
	c := NewClient(config.MinerUConfig{APIBaseURL: server.URL, Token: "test-token", PollInterval: 1, PollTimeout: 2})
	usePollClock(c)
	outcome := c.pollBatchWithDisplay("book.pdf", "batch", &TaskInfo{}, filepath.Join(t.TempDir(), "state.json"), t.TempDir(), c.now())
	if outcome != pollTimedOut {
		t.Fatal("empty/error responses bypassed polling timeout")
	}
}
