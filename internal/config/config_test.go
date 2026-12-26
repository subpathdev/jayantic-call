package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadDefaults(t *testing.T) {
	c, err := Load(env(map[string]string{"CALL_BACKEND_URL": "https://ollama.home.subpath.de"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.Call.MaxCall != 30*time.Minute || c.Call.ResumeWindow != time.Minute || c.TTSRate != 22050 {
		t.Errorf("defaults: %+v", c)
	}
	if c.STTURL != c.LLMURL || c.AuthJWKSURL != "https://id.subpath.de/.well-known/jwks.json" {
		t.Errorf("urls: %q %q", c.STTURL, c.AuthJWKSURL)
	}
	if c.DevKeyFile != "" {
		t.Error("the development validator must be off by default")
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"no backend", map[string]string{}},
		{"bad scheme", map[string]string{"CALL_BACKEND_URL": "ftp://x"}},
		{"bad duration", map[string]string{"CALL_BACKEND_URL": "http://x", "CALL_MAX_DURATION": "soon"}},
		{"bad number", map[string]string{"CALL_BACKEND_URL": "http://x", "CALL_MAX_CALLS": "many"}},
		{"bad subject", map[string]string{"CALL_BACKEND_URL": "http://x", "CALL_ALLOW_SUBJECTS": "a b"}},
		{"bad level", map[string]string{"CALL_BACKEND_URL": "http://x", "CALL_LOG_LEVEL": "loud"}},
		{"zero max duration", map[string]string{"CALL_BACKEND_URL": "http://x", "CALL_MAX_DURATION": "0s"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(env(tt.env)); err == nil {
				t.Error("want an error")
			}
		})
	}
}

func TestLoadOverrides(t *testing.T) {
	c, err := Load(env(map[string]string{
		"CALL_STT_URL": "http://stt:1", "CALL_TTS_URL": "http://tts:2", "CALL_LLM_URL": "http://llm:3",
		"CALL_IDLE_CHECK": "off", "CALL_ALLOW_SUBJECTS": "a, b ,,c", "CALL_DEV_KEY_FILE": "/k", "CALL_MAX_DURATION": "90s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.TTSURL != "http://tts:2" || c.Call.IdleCheck >= 0 || len(c.AllowSubjects) != 3 || c.Call.MaxCall != 90*time.Second || c.DevKeyFile != "/k" {
		t.Errorf("%+v", c)
	}
}

func TestParseToolRules(t *testing.T) {
	rules, err := ParseToolRules("jan=shopping, list_items\n# a comment\n\npartner = list_items,add_items # trailing\nx=*;y=shopping")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rules {
		got[r.Subject.String()] = strings.Join(r.Grants, "+")
	}
	want := map[string]string{"jan": "shopping+list_items", "partner": "list_items+add_items", "x": "*", "y": "shopping"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
	for _, bad := range []string{"jan", "jan=", "=shopping", "a b=shopping", "jan=,,"} {
		if _, err := ParseToolRules(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if rules, err := ParseToolRules(""); err != nil || len(rules) != 0 {
		t.Errorf("empty: %v %v", rules, err)
	}
}

func TestToolsAreOffByDefault(t *testing.T) {
	c, err := Load(env(map[string]string{"CALL_BACKEND_URL": "http://x"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tools.ShoppingURL != "" || len(c.Tools.Allow) != 0 || c.Tools.AllowFile != "" {
		t.Errorf("tools: %+v", c.Tools)
	}
	if c.Call.ToolTimeout != 15*time.Second || c.Call.ConfirmTimeout != 30*time.Second || c.Call.MaxToolRounds != 4 || c.Call.ToolPrompt == "" {
		t.Errorf("tool settings: %+v", c.Call)
	}
}

func TestToolsFromTheEnvironment(t *testing.T) {
	c, err := Load(env(map[string]string{
		"CALL_BACKEND_URL": "http://x", "CALL_TOOLS_SHOPPING_URL": "https://mcp.home.example/shopping/mcp",
		"CALL_TOOLS_SHOPPING_KEY_FILE": "/k", "CALL_TOOLS_ALLOW": "jan=shopping", "CALL_CONFIRM_TIMEOUT": "10s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tools.ShoppingURL == "" || c.Tools.ShoppingKeyFile != "/k" || len(c.Tools.Allow) != 1 || c.Call.ConfirmTimeout != 10*time.Second {
		t.Errorf("%+v %+v", c.Tools, c.Call)
	}
	for _, bad := range []map[string]string{
		{"CALL_TOOLS_SHOPPING_URL": "ftp://x"},
		{"CALL_TOOLS_ALLOW": "jan"},
	} {
		bad["CALL_BACKEND_URL"] = "http://x"
		if _, err := Load(env(bad)); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
