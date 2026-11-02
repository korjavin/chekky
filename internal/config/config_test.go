package config

import (
	"strings"
	"testing"
	"time"
)

func validEnv() map[string]string {
	return map[string]string{
		"CHEKKY_ALLOWED_GROUP_IDS": "-100123,-456",
		"CHEKKY_DATA_DIR":          "/var/lib/chekky",
		"CHEKKY_PROVIDER":          Provider,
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
		{"CHEKKY_DATA_DIR", ""}, {"CHEKKY_DATA_DIR", "relative/path"},
		{"CHEKKY_PROVIDER", ""}, {"CHEKKY_PROVIDER", "other"},
		{"CHEKKY_MODEL", ""}, {"CHEKKY_MODEL", "other"},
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
