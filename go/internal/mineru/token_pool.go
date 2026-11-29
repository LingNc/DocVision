package mineru

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"mineru-tools/pkg/util"
)

// Secrets stay in configuration and request headers. State only holds full
// SHA-256 fingerprints, so changing the configured order cannot misbind a batch.
type tokenCredential struct {
	id         string
	secret     string
	generation uint64
}

type tokenPool struct {
	mu          sync.Mutex
	tokens      []tokenCredential
	preferred   int
	generation  uint64
	queueSince  time.Time
	activatedAt time.Time
	pending     map[string]bool
	statePath   string
}

type tokenPoolState struct {
	TokenID     string    `json:"token_id"`
	Generation  uint64    `json:"generation"`
	QueueSince  time.Time `json:"queue_since,omitzero"`
	ActivatedAt time.Time `json:"activated_at,omitzero"`
}

func newTokenPool(tokens []string) *tokenPool {
	p := &tokenPool{pending: make(map[string]bool)}
	for _, secret := range tokens {
		sum := sha256.Sum256([]byte(secret))
		p.tokens = append(p.tokens, tokenCredential{id: hex.EncodeToString(sum[:]), secret: secret})
	}
	return p
}

func (p *tokenPool) currentLocked() tokenCredential {
	if len(p.tokens) == 0 {
		return tokenCredential{}
	}
	token := p.tokens[p.preferred]
	token.generation = p.generation
	return token
}
func (p *tokenPool) initial() tokenCredential {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.currentLocked()
}
func (p *tokenPool) find(id string) (tokenCredential, bool) {
	for _, token := range p.tokens {
		if token.id == id {
			return token, true
		}
	}
	return tokenCredential{}, false
}
func (p *tokenPool) label(id string) string {
	for i, token := range p.tokens {
		if token.id == id {
			return fmt.Sprintf("token %d/%d", i+1, len(p.tokens))
		}
	}
	return "未配置的 token"
}

func (p *tokenPool) saveLocked() error {
	if p.statePath == "" || len(p.tokens) == 0 {
		return nil
	}
	return util.AtomicWriteJSON(p.statePath, tokenPoolState{TokenID: p.currentLocked().id, Generation: p.generation, QueueSince: p.queueSince, ActivatedAt: p.activatedAt})
}

// bindStore is called before processing. Old single-token tasks do not need a
// migration; they are bound to the legacy token (the first configured entry).
func (p *tokenPool) bindStore(statusDir string) error {
	path := filepath.Join(statusDir, "_token_pool.json")
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.statePath == path {
		return nil
	}
	if p.statePath != "" {
		return fmt.Errorf("同一 MinerU client 不能同时使用不同的任务状态目录")
	}
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		var state tokenPoolState
		if err := json.Unmarshal(raw, &state); err != nil {
			return fmt.Errorf("token 池状态损坏，请检查 %s: %w", path, err)
		}
		for i, token := range p.tokens {
			if token.id == state.TokenID {
				p.preferred = i
				p.generation = state.Generation
				p.queueSince = state.QueueSince
				p.activatedAt = state.ActivatedAt
				break
			}
		}
	}
	p.statePath = path
	return p.saveLocked()
}

// observeQueue shares one continuous queue episode across the current token's
// tasks. Adding tasks does not restart its clock. Stale pending tasks follow the
// current generation; a stale poller can never advance the pool a second time.
func (p *tokenPool) observeQueue(owner tokenCredential, batchID string, pending bool, previousSince string, now time.Time, threshold time.Duration) (tokenCredential, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	current := p.currentLocked()
	if len(p.tokens) < 2 || threshold <= 0 {
		return current, false, nil
	}
	if owner.id != current.id || owner.generation != current.generation {
		return current, pending, nil
	}
	if !pending {
		delete(p.pending, batchID)
		if len(p.pending) == 0 && !p.queueSince.IsZero() {
			p.queueSince = time.Time{}
			if err := p.saveLocked(); err != nil {
				return current, false, err
			}
		}
		return current, false, nil
	}
	since, err := time.Parse(time.RFC3339Nano, previousSince)
	if err != nil || since.After(now) {
		since = now
	}
	if since.Before(p.activatedAt) {
		since = p.activatedAt
	}
	oldSince := p.queueSince
	if len(p.pending) == 0 && previousSince == "" {
		p.queueSince = time.Time{}
	}
	if p.queueSince.IsZero() {
		p.queueSince = since
	} else if since.Before(p.queueSince) {
		p.queueSince = since
	}
	p.pending[batchID] = true
	if now.Sub(p.queueSince) < threshold {
		if p.queueSince != oldSince {
			if err := p.saveLocked(); err != nil {
				return current, false, err
			}
		}
		return current, false, nil
	}
	oldPreferred, oldGeneration, oldSince, oldActivated := p.preferred, p.generation, p.queueSince, p.activatedAt
	p.preferred = (p.preferred + 1) % len(p.tokens)
	p.generation++
	p.queueSince = time.Time{}
	p.activatedAt = now
	if err := p.saveLocked(); err != nil {
		p.preferred, p.generation, p.queueSince, p.activatedAt = oldPreferred, oldGeneration, oldSince, oldActivated
		return current, false, err
	}
	p.pending = make(map[string]bool)
	return p.currentLocked(), true, nil
}

func (c *MinerUClient) withToken(token tokenCredential) *MinerUClient {
	bound := *c
	bound.headers = c.headers.Clone()
	bound.headers.Set("Authorization", "Bearer "+token.secret)
	bound.tokenID = token.id
	bound.tokenGeneration = token.generation
	return &bound
}
func (c *MinerUClient) forNewTask() *MinerUClient { return c.withToken(c.pool.initial()) }
func (c *MinerUClient) forTask(info *TaskInfo) (*MinerUClient, error) {
	if info.TokenID == "" {
		if len(c.pool.tokens) == 0 {
			return nil, fmt.Errorf("任务缺少可用的 MinerU token")
		}
		return c.withToken(c.pool.tokens[0]), nil
	}
	token, ok := c.pool.find(info.TokenID)
	if !ok {
		return nil, fmt.Errorf("任务所属的 MinerU token 不在当前配置中；请恢复原 token 后续跑")
	}
	token.generation = info.TokenGeneration
	return c.withToken(token), nil
}
func (c *MinerUClient) credential() tokenCredential {
	return tokenCredential{id: c.tokenID, generation: c.tokenGeneration}
}
