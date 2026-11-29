package config

import (
	"strings"
	"testing"
)

func TestMineruAPITokensOrderTrimDeduplicate(t *testing.T) {
	got := (MinerUConfig{Token: " legacy ", Tokens: []string{"", "legacy", " next ", "next"}}).APITokens()
	want := []string{"legacy", "next"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("APITokens = %#v, want %#v", got, want)
	}
}

func TestMineruAPITokensTokensOnly(t *testing.T) {
	got := (MinerUConfig{Tokens: []string{" first "}}).APITokens()
	if len(got) != 1 || got[0] != "first" {
		t.Fatalf("APITokens = %#v, want [first]", got)
	}
}

func TestMineruQueueRotateAfterDefaultsAndValidation(t *testing.T) {
	cfg, err := LoadConfigData([]byte("mineru:\n  token: abc\n"), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mineru.QueueRotateAfter != 600 {
		t.Fatalf("default queue_rotate_after = %d, want 600", cfg.Mineru.QueueRotateAfter)
	}
	cfg, err = LoadConfigData([]byte("mineru:\n  token: abc\n  queue_rotate_after: 0\n"), "test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mineru.QueueRotateAfter != 0 {
		t.Fatalf("explicit zero queue_rotate_after = %d, want 0", cfg.Mineru.QueueRotateAfter)
	}
	problems := strings.Join(ValidateData([]byte("config_version: "+itoa(CurrentConfigVersion)+"\nmineru:\n  token: abc\n  queue_rotate_after: -1\n")), "\n")
	if !strings.Contains(problems, "queue_rotate_after 不能为负") {
		t.Fatalf("negative queue_rotate_after not rejected: %s", problems)
	}
}

func TestMineruTokenPoolValidation(t *testing.T) {
	problems := strings.Join(ValidateData([]byte("config_version: "+itoa(CurrentConfigVersion)+"\nmineru:\n  token: '   '\n  tokens: ['  ', 'abc']\n")), "\n")
	if strings.Contains(problems, "至少配置一个有效 token") {
		t.Fatalf("tokens-only config was rejected as empty pool: %s", problems)
	}
	problems = strings.Join(ValidateData([]byte("config_version: "+itoa(CurrentConfigVersion)+"\nmineru:\n  tokens: ['YOUR-MINERU-TOKEN-HERE']\n")), "\n")
	if !strings.Contains(problems, "仍是占位符") {
		t.Fatalf("placeholder token was not rejected: %s", problems)
	}
}
