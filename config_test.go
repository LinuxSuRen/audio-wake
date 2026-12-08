package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestConfigUnmarshalMCPServerFormats(t *testing.T) {
	tests := []struct {
		name       string
		json       string
		wantName   string
		wantType   string
		wantURL    string
		wantHeader string
	}{
		{
			name:       "keyed HTTP servers with headers",
			json:       `{"mcpServers":{"pi-panel":{"type":"http","url":"http://127.0.0.1:8090/mcp","headers":{"Authorization":"Bearer test-token"}}}}`,
			wantName:   "pi-panel",
			wantType:   "http",
			wantURL:    "http://127.0.0.1:8090/mcp",
			wantHeader: "Bearer test-token",
		},
		{
			name:     "legacy server array",
			json:     `{"mcpServers":[{"name":"old","url":"http://127.0.0.1:3000/mcp"}]}`,
			wantName: "old",
			wantURL:  "http://127.0.0.1:3000/mcp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig()
			if err := json.Unmarshal([]byte(tt.json), &cfg); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if err := cfg.validate(); err != nil {
				t.Fatalf("validate: %v", err)
			}
			if len(cfg.MCPServers) != 1 {
				t.Fatalf("MCPServers length = %d, want 1", len(cfg.MCPServers))
			}
			server := cfg.MCPServers[0]
			if server.Name != tt.wantName || server.Type != tt.wantType || server.URL != tt.wantURL {
				t.Fatalf("server = %+v", server)
			}
			if got := server.Headers["Authorization"]; got != tt.wantHeader {
				t.Fatalf("Authorization = %q, want %q", got, tt.wantHeader)
			}
		})
	}
}

func TestSaveConfigRestrictsFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are not portable on Windows")
	}

	path := filepath.Join(t.TempDir(), "settings.json")
	if err := saveConfig(path, defaultConfig()); err != nil {
		t.Fatalf("saveConfig: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("settings mode = %04o, want 0600", got)
	}
}

func TestReadyPromptConfigDefaultAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil || !cfg.ReadyPrompt {
		t.Fatalf("legacy config: readyPrompt = %v, err = %v", cfg.ReadyPrompt, err)
	}
	cfg.ReadyPrompt = false
	if err := saveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil || cfg.ReadyPrompt {
		t.Fatalf("saved config: readyPrompt = %v, err = %v", cfg.ReadyPrompt, err)
	}
}

func TestSpeakerAndDialogueConfigMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"llmUrl":"http://127.0.0.1:8080"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil || !cfg.SpeakerEnabled || cfg.LLMMaxSteps != 60 || cfg.LLMContextTokens != 8192 {
		t.Fatalf("migration: speaker=%v, steps=%d, context=%d, err=%v", cfg.SpeakerEnabled, cfg.LLMMaxSteps, cfg.LLMContextTokens, err)
	}
	cfg.SpeakerEnabled, cfg.LLMMaxSteps = false, 80
	if err := saveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil || cfg.SpeakerEnabled || cfg.LLMMaxSteps != 80 {
		t.Fatalf("explicit settings not preserved: %+v, %v", cfg, err)
	}
	cfg.SpeakerNewThreshold = cfg.SpeakerMatchThreshold
	if err := cfg.validate(); err == nil {
		t.Fatal("overlapping new/match thresholds accepted")
	}
}

func TestTTSEngineConfig(t *testing.T) {
	cfg := defaultConfig()
	if cfg.TTSEngine != ttsEngineSherpa {
		t.Fatalf("default TTS engine = %q", cfg.TTSEngine)
	}
	cfg.TTSEngine = ttsEngineEspeak
	if err := cfg.validate(); err != nil {
		t.Fatalf("espeak-ng config: %v", err)
	}
	cfg.TTSEngine = "invalid"
	if err := cfg.validate(); err == nil {
		t.Fatal("invalid TTS engine was accepted")
	}
}

func TestOnlineTTSConfig(t *testing.T) {
	cfg := defaultConfig()
	cfg.TTSEngine = ttsEngineAuto
	if err := cfg.validate(); err != nil {
		t.Fatalf("auto without online settings: %v", err)
	}

	cfg.TTSOnlineModel = "model"
	if err := cfg.validate(); err == nil {
		t.Fatal("partial online settings were accepted")
	}
	cfg.TTSOnlineURL = "https://example.com/v1"
	cfg.TTSOnlineVoice = "voice"
	if err := cfg.validate(); err != nil {
		t.Fatalf("auto with online settings: %v", err)
	}
	cfg.TTSEngine = ttsEngineOnline
	if err := cfg.validate(); err != nil {
		t.Fatalf("online settings: %v", err)
	}
	cfg.TTSOnlineURL = "https://example.com/v1?key=secret"
	if err := cfg.validate(); err == nil {
		t.Fatal("credentials in URL were accepted")
	}
}

func TestOnlineTTSKeyIsMaskedAndPreserved(t *testing.T) {
	cfg := defaultConfig()
	cfg.TTSOnlineAPIKey = "test-private-key"
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	state := app.state()
	if state.Config.TTSOnlineAPIKey != maskedTTSAPIKey {
		t.Fatal("online TTS key was not masked")
	}
	if err := app.UpdateConfig(state.Config); err != nil {
		t.Fatal(err)
	}
	saved, err := loadConfig(app.cfgPath)
	if err != nil || saved.TTSOnlineAPIKey != "test-private-key" {
		t.Fatalf("key not preserved: err=%v", err)
	}
	state = app.state()
	state.Config.TTSOnlineAPIKey = ""
	if err := app.UpdateConfig(state.Config); err != nil {
		t.Fatal(err)
	}
	saved, err = loadConfig(app.cfgPath)
	if err != nil || saved.TTSOnlineAPIKey != "" {
		t.Fatalf("key not cleared: err=%v", err)
	}
}
