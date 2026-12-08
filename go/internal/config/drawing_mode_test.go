package config

import (
	"os"
	"strings"
	"testing"
)

// drawing_mode（compare-figure 0.3.1 四策略回迁的配置面）：
// 空/未写默认 luadraw；宽容规范化（去空格、小写）；非法值在 validatePaths
// 报错而不是静默回退。
func TestDrawingModeDefault(t *testing.T) {
	cfg := &Config{}
	setDefaults(cfg)
	if cfg.Latex.DrawingMode != "luadraw" {
		t.Fatalf("未写 drawing_mode 应默认 luadraw，实际 %q", cfg.Latex.DrawingMode)
	}
}

func TestDrawingModeNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"  LuaDraw  ": "luadraw",
		"Mixed":       "mixed",
		" LaTeX":      "latex",
		"ASYMPTOTE":   "asymptote",
	} {
		cfg := &Config{}
		cfg.Latex.DrawingMode = in
		setDefaults(cfg)
		if cfg.Latex.DrawingMode != want {
			t.Fatalf("drawing_mode %q 应规范化为 %q，实际 %q", in, want, cfg.Latex.DrawingMode)
		}
	}
}

func TestDrawingModeValidValues(t *testing.T) {
	for _, mode := range []string{"luadraw", "mixed", "latex", "asymptote"} {
		cfg := &Config{}
		cfg.Latex.DrawingMode = mode
		setDefaults(cfg)
		if err := validatePaths(cfg); err != nil {
			t.Fatalf("drawing_mode=%q 应通过校验，实际报错：%v", mode, err)
		}
	}
}

func TestDrawingModeInvalidValue(t *testing.T) {
	cfg := &Config{}
	cfg.Latex.DrawingMode = "tikz"
	setDefaults(cfg)
	err := validatePaths(cfg)
	if err == nil {
		t.Fatal("drawing_mode=tikz 应被 validatePaths 拒绝")
	}
	if !strings.Contains(err.Error(), "luadraw/mixed/latex/asymptote") || !strings.Contains(err.Error(), `"tikz"`) {
		t.Fatalf("报错应点名合法取值与当前值，实际：%v", err)
	}
}

// LoadConfigData 端到端：未写键默认、显式值透传、非法值整次加载失败。
func TestDrawingModeLoadConfigData(t *testing.T) {
	base := "config_version: 26\nmineru:\n  api_base_url: \"http://x\"\n  token: \"t\"\npaths:\n  input_dir: \"in\"\n  output_dir: \"out\"\nmodels:\n  text:\n    base_url: \"http://x\"\n    api_key: \"k\"\n    model: \"m\"\n"
	cfg, err := LoadConfigData([]byte(base), "test.yaml")
	if err != nil {
		t.Fatalf("最小配置应能加载：%v", err)
	}
	if cfg.Latex.DrawingMode != "luadraw" {
		t.Fatalf("端到端默认应为 luadraw，实际 %q", cfg.Latex.DrawingMode)
	}
	cfg, err = LoadConfigData([]byte(base+"latex:\n  drawing_mode: Asymptote\n"), "test.yaml")
	if err != nil {
		t.Fatalf("合法值应能加载：%v", err)
	}
	if cfg.Latex.DrawingMode != "asymptote" {
		t.Fatalf("显式值应规范化透传，实际 %q", cfg.Latex.DrawingMode)
	}
	if _, err := LoadConfigData([]byte(base+"latex:\n  drawing_mode: tikz\n"), "test.yaml"); err == nil {
		t.Fatal("非法值应让整次加载失败")
	}
}

// 两份模板都必须显式声明该键（值可以不同，键面不许漂）。
func TestDrawingModeInBothTemplates(t *testing.T) {
	for _, path := range []string{"default.yaml", "../../../config.example.yaml"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读模板 %s: %v", path, err)
		}
		if !strings.Contains(string(data), "drawing_mode:") {
			t.Fatalf("模板 %s 缺 drawing_mode 键", path)
		}
	}
}
