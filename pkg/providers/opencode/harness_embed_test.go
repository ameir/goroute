package opencode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func clearHarnessEnv(t *testing.T) {
	t.Helper()
	t.Setenv("OPENCODE_HARNESS_PROMPT", "")
	t.Setenv("OPENCODE_HARNESS_PROMPT_FILE", "")
	t.Setenv("OPENCODE_HARNESS_TOOLS_FILE", "")
}

func writeHarnessFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func harnessToolNames(tools []interface{}) map[string]bool {
	return toolNames(tools)
}

// TestHarnessEmbeddedFallbackOnMissingConfiguredFiles pins (a): configured
// harness paths pointing at nonexistent files (the stale-VPS-paths incident)
// still yield the embedded harness, rendered against the embedded tool set.
func TestHarnessEmbeddedFallbackOnMissingConfiguredFiles(t *testing.T) {
	clearHarnessEnv(t)
	dir := t.TempDir()
	missingPrompt := filepath.Join(dir, "no-such-prompt.txt")
	missingTools := filepath.Join(dir, "no-such-tools.json")

	prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
		"x-goroute-harness-prompt-file": missingPrompt,
		"x-goroute-harness-tools-file":  missingTools,
	})

	// Reserved headers are stripped after use, as before.
	if v := headerValue(prov.headers, "x-goroute-harness-prompt-file"); v != "" {
		t.Errorf("prompt-file header must be stripped, got %q", v)
	}
	if v := headerValue(prov.headers, "x-goroute-harness-tools-file"); v != "" {
		t.Errorf("tools-file header must be stripped, got %q", v)
	}

	hc := prov.harnessConfig()
	if strings.TrimSpace(hc.prompt) == "" {
		t.Fatal("harness prompt empty with missing configured files, want embedded default")
	}
	// The embedded prompt is the rendered embedded template: guidance expanded
	// for the embedded tool set (shell/write/edit), placeholder consumed.
	wantPrompt := RenderHarnessPrompt(strings.TrimSpace(embeddedHarnessPrompt), hc.tools)
	if hc.prompt != wantPrompt {
		t.Errorf("harness prompt = %q..., want rendered embedded prompt %q...", hc.prompt[:min(len(hc.prompt), 80)], wantPrompt[:min(len(wantPrompt), 80)])
	}
	if strings.Contains(hc.prompt, "${OPENCODE_TOOL_GUIDANCE}") {
		t.Errorf("rendered prompt still contains ${OPENCODE_TOOL_GUIDANCE} placeholder")
	}
	for _, want := range []string{
		"Prefer dedicated tools over shell commands",
		"Use the write tool to create files",
		"Use the edit tool for targeted changes",
	} {
		if !strings.Contains(hc.prompt, want) {
			t.Errorf("rendered embedded prompt missing guidance %q", want)
		}
	}
	if len(hc.tools) == 0 {
		t.Fatal("harness tools empty with missing configured files, want embedded default")
	}
	names := harnessToolNames(hc.tools)
	for _, want := range []string{"shell", "write", "edit"} {
		if !names[want] {
			t.Errorf("embedded tools missing %q (have %v)", want, names)
		}
	}
}

// TestHarnessEmbeddedDefaultsWithoutAnyConfig pins that a bare provider (no
// env, no config files) now carries the embedded harness instead of an empty one.
func TestHarnessEmbeddedDefaultsWithoutAnyConfig(t *testing.T) {
	clearHarnessEnv(t)
	prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", nil)
	hc := prov.harnessConfig()
	if strings.TrimSpace(hc.prompt) == "" {
		t.Fatal("harness prompt empty with no configuration, want embedded default")
	}
	if len(hc.tools) == 0 {
		t.Fatal("harness tools empty with no configuration, want embedded default")
	}
	if hc.prompt != RenderHarnessPrompt(strings.TrimSpace(embeddedHarnessPrompt), hc.tools) {
		t.Errorf("harness prompt is not the rendered embedded prompt")
	}
}

const sentinelToolsJSON = `[{"type":"function","name":"shell","description":"s","parameters":{"type":"object"}},{"type":"function","name":"customtool","description":"c","parameters":{"type":"object"}}]`

func parseSentinelTools(t *testing.T) []interface{} {
	t.Helper()
	var tools []interface{}
	if err := json.Unmarshal([]byte(sentinelToolsJSON), &tools); err != nil {
		t.Fatalf("parse sentinel tools: %v", err)
	}
	return tools
}

// TestHarnessReadableConfigFilesOverrideEmbedded pins (b): readable configured
// files win over the embedded defaults, per component, and render exactly as
// the pre-embedding code path did (prompt file bytes + tools file, rendered).
func TestHarnessReadableConfigFilesOverrideEmbedded(t *testing.T) {
	t.Run("both readable", func(t *testing.T) {
		clearHarnessEnv(t)
		promptFile := writeHarnessFile(t, "prompt.txt", "SENTINEL_PROMPT ${OPENCODE_TOOL_GUIDANCE}\n")
		toolsFile := writeHarnessFile(t, "tools.json", sentinelToolsJSON)

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": promptFile,
			"x-goroute-harness-tools-file":  toolsFile,
		})
		hc := prov.harnessConfig()

		sentinelTools := parseSentinelTools(t)
		wantPrompt := RenderHarnessPrompt("SENTINEL_PROMPT ${OPENCODE_TOOL_GUIDANCE}", sentinelTools)
		if hc.prompt != wantPrompt {
			t.Errorf("prompt = %q, want %q", hc.prompt, wantPrompt)
		}
		if strings.Contains(hc.prompt, "${OPENCODE_TOOL_GUIDANCE}") {
			t.Errorf("prompt still contains placeholder")
		}
		if !strings.Contains(hc.prompt, "Prefer dedicated tools over shell commands") {
			t.Errorf("prompt missing shell guidance for sentinel tool set: %q", hc.prompt)
		}
		if strings.Contains(hc.prompt, "Use the write tool to create files") {
			t.Errorf("prompt must not carry write guidance when no write tool is configured: %q", hc.prompt)
		}
		gotTools, _ := json.Marshal(hc.tools)
		wantTools, _ := json.Marshal(sentinelTools)
		if string(gotTools) != string(wantTools) {
			t.Errorf("tools = %s, want sentinel %s", gotTools, wantTools)
		}
	})

	t.Run("readable prompt, missing tools", func(t *testing.T) {
		clearHarnessEnv(t)
		promptFile := writeHarnessFile(t, "prompt.txt", "SENTINEL_PROMPT_ONLY")
		missingTools := filepath.Join(t.TempDir(), "missing-tools.json")

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": promptFile,
			"x-goroute-harness-tools-file":  missingTools,
		})
		hc := prov.harnessConfig()
		if hc.prompt != "SENTINEL_PROMPT_ONLY" {
			t.Errorf("prompt = %q, want sentinel prompt", hc.prompt)
		}
		if len(hc.tools) != len(embeddedHarnessTools()) {
			t.Errorf("tools len = %d, want embedded %d", len(hc.tools), len(embeddedHarnessTools()))
		}
		if !harnessToolNames(hc.tools)["edit"] {
			t.Errorf("tools must fall back to embedded independently, got %v", harnessToolNames(hc.tools))
		}
	})

	t.Run("missing prompt, readable tools", func(t *testing.T) {
		clearHarnessEnv(t)
		missingPrompt := filepath.Join(t.TempDir(), "missing-prompt.txt")
		toolsFile := writeHarnessFile(t, "tools.json", sentinelToolsJSON)

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": missingPrompt,
			"x-goroute-harness-tools-file":  toolsFile,
		})
		hc := prov.harnessConfig()
		if strings.Contains(hc.prompt, "SENTINEL") || strings.TrimSpace(hc.prompt) == "" {
			t.Errorf("prompt = %q..., want embedded prompt", hc.prompt[:min(len(hc.prompt), 80)])
		}
		if hc.prompt != RenderHarnessPrompt(strings.TrimSpace(embeddedHarnessPrompt), hc.tools) {
			t.Errorf("prompt is not the rendered embedded prompt")
		}
		names := harnessToolNames(hc.tools)
		if !names["customtool"] || names["edit"] {
			t.Errorf("tools = %v, want sentinel tools only", names)
		}
	})
}

// TestHarnessEnvOverridesConfigAndEmbedded pins (c): env sources win over
// provider-config files and embedded defaults, per component.
func TestHarnessEnvOverridesConfigAndEmbedded(t *testing.T) {
	configToolsJSON := `[{"type":"function","name":"configtool","description":"c","parameters":{"type":"object"}}]`
	envToolsJSON := `[{"type":"function","name":"envtool","description":"e","parameters":{"type":"object"}}]`

	t.Run("env files win over config files", func(t *testing.T) {
		clearHarnessEnv(t)
		configPrompt := writeHarnessFile(t, "config-prompt.txt", "CONFIG_PROMPT")
		configTools := writeHarnessFile(t, "config-tools.json", configToolsJSON)
		envPrompt := writeHarnessFile(t, "env-prompt.txt", "ENV_PROMPT ${OPENCODE_TOOL_GUIDANCE}")
		envTools := writeHarnessFile(t, "env-tools.json", envToolsJSON)
		t.Setenv("OPENCODE_HARNESS_PROMPT_FILE", envPrompt)
		t.Setenv("OPENCODE_HARNESS_TOOLS_FILE", envTools)

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": configPrompt,
			"x-goroute-harness-tools-file":  configTools,
		})
		hc := prov.harnessConfig()
		if !strings.HasPrefix(hc.prompt, "ENV_PROMPT") {
			t.Errorf("prompt = %q, want env prompt file to win over config", hc.prompt)
		}
		names := harnessToolNames(hc.tools)
		if !names["envtool"] || names["configtool"] {
			t.Errorf("tools = %v, want env tools file to win over config", names)
		}
	})

	t.Run("env inline wins over config prompt, config tools still apply", func(t *testing.T) {
		clearHarnessEnv(t)
		configPrompt := writeHarnessFile(t, "config-prompt.txt", "CONFIG_PROMPT")
		configTools := writeHarnessFile(t, "config-tools.json", configToolsJSON)
		t.Setenv("OPENCODE_HARNESS_PROMPT", "ENV_INLINE_PROMPT")

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": configPrompt,
			"x-goroute-harness-tools-file":  configTools,
		})
		hc := prov.harnessConfig()
		if hc.prompt != "ENV_INLINE_PROMPT" {
			t.Errorf("prompt = %q, want env inline to win over config", hc.prompt)
		}
		if !harnessToolNames(hc.tools)["configtool"] {
			t.Errorf("tools = %v, want config tools when no env tools configured", harnessToolNames(hc.tools))
		}
	})

	t.Run("unreadable env prompt file falls back to env inline", func(t *testing.T) {
		clearHarnessEnv(t)
		configPrompt := writeHarnessFile(t, "config-prompt.txt", "CONFIG_PROMPT")
		configTools := writeHarnessFile(t, "config-tools.json", configToolsJSON)
		t.Setenv("OPENCODE_HARNESS_PROMPT_FILE", filepath.Join(t.TempDir(), "missing-env-prompt.txt"))
		t.Setenv("OPENCODE_HARNESS_PROMPT", "ENV_INLINE_FALLBACK")

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": configPrompt,
			"x-goroute-harness-tools-file":  configTools,
		})
		hc := prov.harnessConfig()
		if hc.prompt != "ENV_INLINE_FALLBACK" {
			t.Errorf("prompt = %q, want env inline fallback", hc.prompt)
		}
		if !harnessToolNames(hc.tools)["configtool"] {
			t.Errorf("tools = %v, want config tools", harnessToolNames(hc.tools))
		}
	})
}

// captureHarnessLog redirects the standard logger for the duration of the
// test and returns a func yielding what was logged.
func captureHarnessLog(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf.String
}

func wantEmbeddedPrompt(hc harnessConfig) string {
	return RenderHarnessPrompt(strings.TrimSpace(embeddedHarnessPrompt), hc.tools)
}

func assertEmbeddedTools(t *testing.T, hc harnessConfig) {
	t.Helper()
	embedded := embeddedHarnessTools()
	if len(hc.tools) != len(embedded) {
		t.Fatalf("tools len = %d, want embedded %d", len(hc.tools), len(embedded))
	}
	names := harnessToolNames(hc.tools)
	for _, want := range []string{"shell", "write", "edit"} {
		if !names[want] {
			t.Errorf("tools must be the embedded set (missing %q): %v", want, names)
		}
	}
}

// TestHarnessEmptyAndMalformedConfiguredFilesFallBackToEmbedded pins that
// empty prompt files and empty/malformed tools JSON (not just missing
// files) fall back per-component to the embedded defaults.
func TestHarnessEmptyAndMalformedConfiguredFilesFallBackToEmbedded(t *testing.T) {
	t.Run("empty prompt file falls back to embedded prompt", func(t *testing.T) {
		clearHarnessEnv(t)
		promptFile := writeHarnessFile(t, "prompt.txt", "")
		toolsFile := writeHarnessFile(t, "tools.json", sentinelToolsJSON)

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": promptFile,
			"x-goroute-harness-tools-file":  toolsFile,
		})
		hc := prov.harnessConfig()
		if hc.prompt != wantEmbeddedPrompt(hc) {
			t.Errorf("prompt = %q..., want embedded prompt", hc.prompt[:min(len(hc.prompt), 80)])
		}
		if !harnessToolNames(hc.tools)["customtool"] {
			t.Errorf("readable tools must be preserved, got %v", harnessToolNames(hc.tools))
		}
	})

	t.Run("whitespace-only prompt file falls back to embedded prompt", func(t *testing.T) {
		clearHarnessEnv(t)
		promptFile := writeHarnessFile(t, "prompt.txt", "  \n\t\n")

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": promptFile,
		})
		hc := prov.harnessConfig()
		if hc.prompt != wantEmbeddedPrompt(hc) {
			t.Errorf("prompt = %q..., want embedded prompt", hc.prompt[:min(len(hc.prompt), 80)])
		}
		assertEmbeddedTools(t, hc)
	})

	t.Run("empty tools file falls back to embedded tools", func(t *testing.T) {
		clearHarnessEnv(t)
		promptFile := writeHarnessFile(t, "prompt.txt", "SENTINEL_PROMPT_ONLY")
		toolsFile := writeHarnessFile(t, "tools.json", "")

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": promptFile,
			"x-goroute-harness-tools-file":  toolsFile,
		})
		hc := prov.harnessConfig()
		if hc.prompt != "SENTINEL_PROMPT_ONLY" {
			t.Errorf("prompt = %q, want sentinel prompt preserved", hc.prompt)
		}
		assertEmbeddedTools(t, hc)
	})

	t.Run("malformed tools JSON falls back to embedded tools", func(t *testing.T) {
		clearHarnessEnv(t)
		toolsFile := writeHarnessFile(t, "tools.json", "{not json")

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-tools-file": toolsFile,
		})
		hc := prov.harnessConfig()
		assertEmbeddedTools(t, hc)
	})

	t.Run("empty-array tools JSON falls back to embedded tools", func(t *testing.T) {
		clearHarnessEnv(t)
		toolsFile := writeHarnessFile(t, "tools.json", "[]")

		prov := NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-tools-file": toolsFile,
		})
		hc := prov.harnessConfig()
		assertEmbeddedTools(t, hc)
	})
}

// TestHarnessFallbackLogNamesOnlyEmbeddedComponents pins that the
// construction log line names only the components that actually fell back
// to the embedded defaults.
func TestHarnessFallbackLogNamesOnlyEmbeddedComponents(t *testing.T) {
	t.Run("missing prompt only names prompt", func(t *testing.T) {
		clearHarnessEnv(t)
		logged := captureHarnessLog(t)
		toolsFile := writeHarnessFile(t, "tools.json", sentinelToolsJSON)

		_ = NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": filepath.Join(t.TempDir(), "missing-prompt.txt"),
			"x-goroute-harness-tools-file":  toolsFile,
		})
		out := logged()
		if !strings.Contains(out, "embedded defaults in use for: prompt") {
			t.Errorf("log = %q, want embedded fallback named for prompt", out)
		}
		if strings.Contains(out, "for: tools") || strings.Contains(out, "prompt, tools") {
			t.Errorf("log = %q, must not name tools as embedded fallback", out)
		}
	})

	t.Run("missing tools only names tools", func(t *testing.T) {
		clearHarnessEnv(t)
		logged := captureHarnessLog(t)
		promptFile := writeHarnessFile(t, "prompt.txt", "SENTINEL_PROMPT_ONLY")

		_ = NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": promptFile,
			"x-goroute-harness-tools-file":  filepath.Join(t.TempDir(), "missing-tools.json"),
		})
		out := logged()
		if !strings.Contains(out, "embedded defaults in use for: tools") {
			t.Errorf("log = %q, want embedded fallback named for tools", out)
		}
		if strings.Contains(out, "for: prompt") {
			t.Errorf("log = %q, must not name prompt as embedded fallback", out)
		}
	})

	t.Run("both missing names both", func(t *testing.T) {
		clearHarnessEnv(t)
		logged := captureHarnessLog(t)

		_ = NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-prompt-file": filepath.Join(t.TempDir(), "missing-prompt.txt"),
			"x-goroute-harness-tools-file":  filepath.Join(t.TempDir(), "missing-tools.json"),
		})
		out := logged()
		if !strings.Contains(out, "embedded defaults in use for: prompt, tools") {
			t.Errorf("log = %q, want embedded fallback named for prompt, tools", out)
		}
	})

	t.Run("recovered prompt is not named as embedded", func(t *testing.T) {
		clearHarnessEnv(t)
		logged := captureHarnessLog(t)
		t.Setenv("OPENCODE_HARNESS_PROMPT_FILE", filepath.Join(t.TempDir(), "missing-env-prompt.txt"))
		t.Setenv("OPENCODE_HARNESS_PROMPT", "ENV_INLINE_FALLBACK")
		toolsFile := writeHarnessFile(t, "tools.json", sentinelToolsJSON)

		_ = NewProvider("opencode", "https://opencode.ai/inference/openai/v1", "", map[string]string{
			"x-goroute-harness-tools-file": toolsFile,
		})
		out := logged()
		if strings.Contains(out, "embedded defaults") {
			t.Errorf("log = %q, must not claim embedded fallback for a recovered component", out)
		}
		if !strings.Contains(out, "next configured harness source") {
			t.Errorf("log = %q, want next-source recovery named", out)
		}
	})
}

// TestEmbeddedHarnessHashPin pins the embedded harness copies by content
// hash so silent hand-edits fail tests. To refresh deliberately (re-copy
// the operator files ~/.goroute/opencode-harness-prompt.txt /
// opencode-harness-tools.json over harness_prompt.txt /
// harness_tools.json), recompute sha256sum of both files and update these
// constants in the same commit.
func TestEmbeddedHarnessHashPin(t *testing.T) {
	const wantPromptSHA256 = "2699e9d5ce23a9ef55117385d77e8497189a2f74b4ed032474a6fd79b7171580"
	const wantToolsSHA256 = "04ee5bc122b26aa3b007dd126110c32cdc92325ef76cf8024b03d0535c4902bf"

	promptSum := sha256.Sum256([]byte(embeddedHarnessPrompt))
	if got := hex.EncodeToString(promptSum[:]); got != wantPromptSHA256 {
		t.Errorf("embedded harness prompt sha256 = %s, want pinned %s (refreshing embedded copies requires updating this pin)", got, wantPromptSHA256)
	}
	toolsSum := sha256.Sum256(embeddedHarnessToolsJSON)
	if got := hex.EncodeToString(toolsSum[:]); got != wantToolsSHA256 {
		t.Errorf("embedded harness tools sha256 = %s, want pinned %s (refreshing embedded copies requires updating this pin)", got, wantToolsSHA256)
	}
}
