package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func validEnv() map[string]string {
	return map[string]string{
		"CHEKKY_ALLOWED_GROUP_IDS": "-100123,-456",
		"CHEKKY_DATA_DIR":          "/var/lib/chekky",
		"CHEKKY_MODEL":             Model,
	}
}

func TestLoadAndGate(t *testing.T) {
	env := validEnv()
	c, err := Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if !c.Allows(-100123) || !c.Allows(-456) || c.Allows(-789) || c.Allows(123) || (Config{}).Allows(-100123) {
		t.Fatal("allowlist does not fail closed")
	}
	// Embedded timezone data works without host tzdata; boundaries differ at DST.
	winter := time.Date(2026, 1, 1, 0, 0, 0, 0, c.Location)
	summer := time.Date(2026, 7, 1, 0, 0, 0, 0, c.Location)
	_, winterOffset := winter.Zone()
	_, summerOffset := summer.Zone()
	if winterOffset != 3600 || summerOffset != 7200 {
		t.Fatal("wrong Berlin offsets")
	}
}

func TestInvalidConfig(t *testing.T) {
	cases := []struct{ key, value string }{
		{"CHEKKY_ALLOWED_GROUP_IDS", ""}, {"CHEKKY_ALLOWED_GROUP_IDS", "  "},
		{"CHEKKY_ALLOWED_GROUP_IDS", "-100123,"}, {"CHEKKY_ALLOWED_GROUP_IDS", "-100123,secret-invalid-value"},
		{"CHEKKY_ALLOWED_GROUP_IDS", "0"}, {"CHEKKY_ALLOWED_GROUP_IDS", "123"},
		{"CHEKKY_ALLOWED_GROUP_IDS", "-9223372036854775809"}, {"CHEKKY_ALLOWED_GROUP_IDS", "-1.5"},
		{"CHEKKY_DATA_DIR", "relative/path"}, {"CHEKKY_DATA_DIR", "/"},
		{"CHEKKY_MODEL", "other"},
		{"CHEKKY_TIMEZONE", "UTC"}, {"CHEKKY_TIMEZONE", "bad/timezone"},
	}
	for _, tc := range cases {
		t.Run(tc.key+"/"+tc.value, func(t *testing.T) {
			env := validEnv()
			env[tc.key] = tc.value
			_, err := Load(func(k string) string { return env[k] })
			if err == nil {
				t.Fatal("invalid config accepted")
			}
			if strings.Contains(err.Error(), "secret-invalid-value") {
				t.Fatal("config error echoes input")
			}
		})
	}
}

func TestLaunchDefaultsAndNoSerializableCredentials(t *testing.T) {
	env := validEnv()
	delete(env, "CHEKKY_DATA_DIR")
	delete(env, "CHEKKY_MODEL")
	env["CHEKKY_ANTHROPIC_API_KEY"] = "synthetic-private"
	env["CHEKKY_R2_SECRET_ACCESS_KEY"] = "synthetic-private"
	c, err := Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/data" || c.Model != Model || c.Location.String() != "Europe/Berlin" {
		t.Fatal("packaging defaults differ")
	}
	b, err := json.Marshal(c)
	if err != nil || bytes.Contains(b, []byte("synthetic-private")) || strings.Contains(fmt.Sprintf("%#v", c), "synthetic-private") {
		t.Fatal("credential leaked into config")
	}
}

func TestTelegramTokenValidationDoesNotEchoInput(t *testing.T) {
	for _, input := range []string{"", "synthetic-secret", "123:secret/path", "123:secret?query", "123:two:colons", " 123:synthetic", "123:secret\n", ":secret", "123:"} {
		_, err := TelegramToken(func(string) string { return input })
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "synthetic") {
			t.Fatal("invalid token accepted or exposed")
		}
	}
	const synthetic = "12345:Synthetic-token_123"
	if token, err := TelegramToken(func(string) string { return synthetic }); err != nil || token != synthetic {
		t.Fatal("valid token rejected")
	}
}
