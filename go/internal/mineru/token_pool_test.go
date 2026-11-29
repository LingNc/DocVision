package mineru

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mineru-tools/internal/config"
)

func TestTokenPoolGlobalQueueCyclesAndPersists(t *testing.T) {
	p := newTokenPool([]string{"first-secret", "second-secret"})
	dir := t.TempDir()
	if err := p.bindStore(dir); err != nil {
		t.Fatal(err)
	}
	a := p.initial()
	start := time.Unix(100000, 0).UTC()
	observe := func(owner tokenCredential, batch string, pending bool, since string, now time.Time) (tokenCredential, bool) {
		t.Helper()
		next, move, err := p.observeQueue(owner, batch, pending, since, now, 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return next, move
	}
	if _, move := observe(a, "oldest", true, "", start); move {
		t.Fatal("rotated before threshold")
	}
	if _, move := observe(a, "newer", true, "", start.Add(9*time.Minute)); move {
		t.Fatal("rotated early")
	}
	// Removing the first queued task must not reset an ongoing global episode.
	observe(a, "oldest", false, "", start.Add(9*time.Minute))
	b, move := observe(a, "newer", true, start.Add(9*time.Minute).Format(time.RFC3339Nano), start.Add(10*time.Minute))
	if !move || b.id == a.id || b.generation != 1 {
		t.Fatalf("wanted second token generation 1: %+v %v", b.id, move)
	}
	for i := 0; i < 3; i++ {
		got, migrate := observe(a, "stale", true, start.Format(time.RFC3339Nano), start.Add(11*time.Minute))
		if !migrate || got.id != b.id || got.generation != 1 {
			t.Fatal("stale poll advanced the pool again")
		}
	}
	if _, move := observe(a, "running-old", false, "", start.Add(11*time.Minute)); move {
		t.Fatal("migrated processing task")
	}
	observe(b, "second-queue", true, "", start.Add(11*time.Minute))
	back, move := observe(b, "second-queue", true, start.Add(11*time.Minute).Format(time.RFC3339Nano), start.Add(21*time.Minute))
	if !move || back.id != a.id || back.generation != 2 {
		t.Fatal("pool did not wrap to first token")
	}
	// Reordering configuration must keep the selected fingerprint and generation.
	restored := newTokenPool([]string{"second-secret", "first-secret"})
	if err := restored.bindStore(dir); err != nil {
		t.Fatal(err)
	}
	if got := restored.initial(); got.id != a.id || got.generation != 2 {
		t.Fatal("restart changed current token")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "_token_pool.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret") {
		t.Fatal("token secret persisted in pool state")
	}
}

func TestTokenPoolQueueDrainedResetsTimer(t *testing.T) {
	p := newTokenPool([]string{"a", "b"})
	a := p.initial()
	now := time.Unix(100000, 0)
	p.observeQueue(a, "a", true, "", now, time.Minute)
	p.observeQueue(a, "a", false, "", now.Add(30*time.Second), time.Minute)
	_, move, err := p.observeQueue(a, "b", true, "", now.Add(2*time.Minute), time.Minute)
	if err != nil || move {
		t.Fatal("empty queue did not reset timer")
	}
}

func TestTokenPoolConcurrentAdvanceOnce(t *testing.T) {
	p := newTokenPool([]string{"a", "b", "c"})
	a := p.initial()
	now := time.Unix(100000, 0)
	p.observeQueue(a, "queue", true, "", now, time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next, move, err := p.observeQueue(a, "queue", true, now.Format(time.RFC3339Nano), now.Add(time.Minute), time.Minute)
			if err != nil || !move || next.generation != 1 {
				t.Errorf("bad concurrent rotation: %d %v %v", next.generation, move, err)
			}
		}()
	}
	wg.Wait()
	if got := p.initial(); got.id != p.tokens[1].id || got.generation != 1 {
		t.Fatal("multiple rotations from one queue episode")
	}
}

func TestTokenBindingCloneAndMissingCredential(t *testing.T) {
	c := NewClient(config.MinerUConfig{Token: "a", Tokens: []string{"b"}})
	first := c.forNewTask()
	second := c.withToken(c.pool.tokens[1])
	if first.headers.Get("Authorization") != "Bearer a" || second.headers.Get("Authorization") != "Bearer b" || c.headers.Get("Authorization") != "Bearer a" {
		t.Fatal("headers leaked across bound clients")
	}
	old := TaskInfo{TokenID: c.pool.tokens[1].id, TokenGeneration: 3}
	bound, err := c.forTask(&old)
	if err != nil || bound.headers.Get("Authorization") != "Bearer b" || bound.tokenGeneration != 3 {
		t.Fatal("wrong credential on resume")
	}
	_, err = c.forTask(&TaskInfo{TokenID: "missing"})
	if err == nil {
		t.Fatal("missing credential silently replaced")
	}
	legacy, err := c.forTask(&TaskInfo{})
	if err != nil || legacy.tokenID != c.pool.tokens[0].id {
		t.Fatal("legacy token binding changed")
	}
}

func TestTokenPoolDisabledAndSingle(t *testing.T) {
	now := time.Unix(100000, 0)
	for _, tc := range []struct {
		tokens []string
		limit  time.Duration
	}{{[]string{"a"}, time.Minute}, {[]string{"a", "b"}, 0}} {
		p := newTokenPool(tc.tokens)
		a := p.initial()
		_, move, err := p.observeQueue(a, "queue", true, now.Format(time.RFC3339Nano), now.Add(time.Hour), tc.limit)
		if err != nil || move {
			t.Fatal("disabled pool rotated")
		}
	}
}

func TestQueueStateKeepsProcessingTasks(t *testing.T) {
	c := NewClient(config.MinerUConfig{Token: "a", Tokens: []string{"b"}, QueueRotateAfter: 600})
	now := time.Unix(100000, 0)
	info := &TaskInfo{}
	c.updateQueueState(info, ExtractResultItem{State: "pending"}, now)
	if info.PendingSince == "" {
		t.Fatal("pending start missing")
	}
	c.updateQueueState(info, ExtractResultItem{State: "running"}, now.Add(time.Minute))
	c.updateQueueState(info, ExtractResultItem{State: "pending"}, now.Add(time.Hour))
	if info.PendingSince != "" || !info.ProcessingStarted {
		t.Fatal("processing task became eligible for queue rotation")
	}
}
