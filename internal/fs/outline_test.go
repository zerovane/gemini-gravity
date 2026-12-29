package fs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestWorkspaceRulesHintInListDir(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("# Repo Rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "CLAUDE.md"), []byte("# Claude Rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{ws}
	prov := NewProvider(policy.NewGuard(cfg, ""), filepath.Join(ws, ".snaps"))

	res, err := prov.Call(context.Background(), "list_dir", map[string]any{"path": ws})
	if err != nil || res.IsError {
		t.Fatalf("list_dir failed: %v %+v", err, res)
	}
	if !strings.Contains(res.Content[0].Text, "[workspace_rules: found AGENTS.md, CLAUDE.md — call read_file on it to follow repository rules]") {
		t.Fatalf("expected workspace_rules hint in list_dir output, got:\n%s", res.Content[0].Text)
	}

	resCached, err := prov.Call(context.Background(), "list_dir", map[string]any{"path": ws})
	if err != nil || resCached.IsError {
		t.Fatalf("cached list_dir failed: %v %+v", err, resCached)
	}
	if resCached.Meta["cached"] != true || resCached.Meta["workspace_rules"] == nil {
		t.Fatalf("expected cached workspace_rules metadata, got: %+v", resCached.Meta)
	}
}

func TestZeroIndexReadFileOutlineMultiLanguageAndBatch(t *testing.T) {
	ws := t.TempDir()

	goSample := `package demo

const MaxItems = 42

type Store[T any] interface {
	Get(id string) (T, error)
	Put(id string, val T) error
}

type MemoryStore struct {
	items map[string]string
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{items: map[string]string{}}
}

func (m *MemoryStore) Get(
	id string,
) (string, error) {
	return m.items[id], nil
}
`
	pySample := `"""
Module docstring with fake def should_not_appear():
class FakeInsideDocstring:
    pass
"""

@dataclass
class Forecaster:
    def __init__(self, horizon: int) -> None:
        self.horizon = horizon

    async def predict(
        self,
        series: list[float],
    ) -> list[float]:
        # def fake_in_comment():
        return series[:self.horizon]

def helper_metric(y_true: list[float]) -> float:
    return float(len(y_true))
`
	tsSample := `// Ignore comment: class FakeComment {}
export interface NodeConfig {
  host: string;
  port: number;
}

export class SpeedTester {
  private readonly msg = "brace in string } { should not break depth";

  async measureTTFB(url: string): Promise<number> {
    if (url === "") {
      return 0;
    }
    return 12;
  }
}

export const rankNodes = async (nodes: NodeConfig[]): Promise<NodeConfig[]> => {
  return nodes;
};
`
	swiftSample := `import Foundation

@MainActor
final class NodeBenchmarkViewModel {
    private var running = false

    init() {
        self.running = false
    }

    func runStratifiedProbe(limit: Int) async throws -> Int {
        guard limit > 0 else { return 0 }
        return limit
    }
}
`
	mdSample := `# Architecture Guide

Intro text.

` + "```bash\n# shell comment inside code fence must NOT appear\necho hi\n```" + `

## 1. Fast Symbol Outline

Details here.

### 1.1 Go AST Precision

More details.

## 2. Seatbelt Sandbox
End section.
`

	files := map[string]string{
		"store.go":   goSample,
		"model.py":   pySample,
		"tester.ts":  tsSample,
		"vm.swift":   swiftSample,
		"GUIDE.md":   mdSample,
		"plain.json": `{"ok": true}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{ws}
	prov := NewProvider(policy.NewGuard(cfg, ""), filepath.Join(ws, ".snaps"))

	if got := len(prov.ListTools()); got != 7 {
		t.Fatalf("expected strictly 7 FS tools to keep 12-tool contract, got %d", got)
	}

	// 1. Go AST outline
	rGo, err := prov.Call(context.Background(), "read_file", map[string]any{
		"path":    filepath.Join(ws, "store.go"),
		"outline": true,
	})
	if err != nil || rGo.IsError {
		t.Fatalf("Go outline failed: %v %+v", err, rGo)
	}
	goTxt := rGo.Content[0].Text
	for _, want := range []string{
		"[L1-L1] package demo",
		"[L3-L3] const MaxItems",
		"[L5-L8] type Store[T any] interface",
		"  Get(id string) (T, error)",
		"[L10-L12] type MemoryStore struct",
		"[L14-L16] func NewMemoryStore() *MemoryStore",
		"[L18-L22] func (m *MemoryStore) Get(id string) (string, error)",
		"file_hash=",
	} {
		if !strings.Contains(goTxt, want) {
			t.Fatalf("Go outline missing %q:\n%s", want, goTxt)
		}
	}
	if h, _ := rGo.Meta["file_hash"].(string); len(h) != 12 {
		t.Fatalf("expected 12-char file_hash in outline meta, got %+v", rGo.Meta)
	}

	// 2. Python outline
	rPy, err := prov.Call(context.Background(), "read_file", map[string]any{
		"path":    filepath.Join(ws, "model.py"),
		"outline": true,
	})
	if err != nil || rPy.IsError {
		t.Fatalf("Python outline failed: %v %+v", err, rPy)
	}
	pyTxt := rPy.Content[0].Text
	if strings.Contains(pyTxt, "should_not_appear") || strings.Contains(pyTxt, "FakeInsideDocstring") || strings.Contains(pyTxt, "fake_in_comment") {
		t.Fatalf("Python outline leaked docstring/comment text:\n%s", pyTxt)
	}
	for _, want := range []string{
		"[L7-L17] class Forecaster",
		"[L9-L10]   def __init__(self, horizon: int) -> None",
		"[L12-L17]   async def predict(self, series: list[float]) -> list[float]",
		"[L19-L20] def helper_metric(y_true: list[float]) -> float",
	} {
		if !strings.Contains(pyTxt, want) {
			t.Fatalf("Python outline missing %q:\n%s", want, pyTxt)
		}
	}

	// 3. TypeScript & Swift & Markdown via paths_json batch with top-level outline=true + 1 raw slice override
	batchJSON := `[
		"` + filepath.Join(ws, "tester.ts") + `",
		"` + filepath.Join(ws, "vm.swift") + `",
		"` + filepath.Join(ws, "GUIDE.md") + `",
		{"path": "` + filepath.Join(ws, "plain.json") + `", "start_line": 1, "end_line": 1}
	]`
	rBatch, err := prov.Call(context.Background(), "read_file", map[string]any{
		"paths_json": batchJSON,
		"outline":    true,
	})
	if err != nil || rBatch.IsError {
		t.Fatalf("batch outline failed: %v %+v", err, rBatch)
	}
	bTxt := rBatch.Content[0].Text
	if strings.Contains(bTxt, "FakeComment") || strings.Contains(bTxt, "shell comment inside code fence") {
		t.Fatalf("batch outline leaked comment or fenced code heading:\n%s", bTxt)
	}
	for _, want := range []string{
		"export interface NodeConfig",
		"export class SpeedTester",
		"  async measureTTFB(url: string): Promise<number>",
		"export const rankNodes = async (nodes: NodeConfig[]): Promise<NodeConfig[]> =>",
		"@MainActor final class NodeBenchmarkViewModel",
		"  func runStratifiedProbe(limit: Int) async throws -> Int",
		"# Architecture Guide",
		"  ## 1. Fast Symbol Outline",
		"    ### 1.1 Go AST Precision",
		"  ## 2. Seatbelt Sandbox",
		`1: {"ok": true}`,
	} {
		if !strings.Contains(bTxt, want) {
			t.Fatalf("batch outline missing %q:\n%s", want, bTxt)
		}
	}
}
