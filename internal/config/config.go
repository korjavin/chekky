// Package config validates runtime settings before any I/O starts.
package config

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

const Model = "claude-haiku-5-5"

// Config deliberately contains no credentials. Later transports read secrets
// from process env; stash is their source and Portainer stack.Env is the approved
// deployment boundary. Portainer persists those values; never serialize files.
type Config struct {
	AllowedGroups map[int64]struct{}
	DataDir       string
	Model         string
	Location      *time.Location
}

// TelegramToken reads only process environment. It is kept separate from Config
// to prevent accidental serialization or formatting of credentials with config.
// Stash is the source; Portainer injects the runtime environment later.
func TelegramToken(getenv func(string) string) (string, error) {
	token := getenv("CHEKKY_TELEGRAM_BOT_TOKEN")
	id, secret, found := strings.Cut(token, ":")
	valid := found && id != "" && secret != ""
	for _, ch := range id {
		valid = valid && ch >= '0' && ch <= '9'
	}
	for _, ch := range secret {
		valid = valid && (ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-')
	}
	if !valid {
		return "", errors.New("CHEKKY_TELEGRAM_BOT_TOKEN must be a valid Bot API token")
	}
	return token, nil
}

func Load(getenv func(string) string) (Config, error) {
	c := Config{AllowedGroups: make(map[int64]struct{})}
	groups := strings.TrimSpace(getenv("CHEKKY_ALLOWED_GROUP_IDS"))
	if groups == "" {
		return Config{}, errors.New("CHEKKY_ALLOWED_GROUP_IDS must contain at least one numeric group ID")
	}
	for _, raw := range strings.Split(groups, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || id >= 0 {
			return Config{}, errors.New("CHEKKY_ALLOWED_GROUP_IDS must contain only negative int64 group IDs")
		}
		c.AllowedGroups[id] = struct{}{}
	}
	c.DataDir = getenv("CHEKKY_DATA_DIR")
	if c.DataDir == "" {
		c.DataDir = "/data"
	}
	if !filepath.IsAbs(c.DataDir) || strings.ContainsRune(c.DataDir, 0) {
		return Config{}, errors.New("CHEKKY_DATA_DIR must be an absolute directory path")
	}
	c.DataDir = filepath.Clean(c.DataDir)
	if c.DataDir == string(filepath.Separator) {
		return Config{}, errors.New("CHEKKY_DATA_DIR must be a dedicated existing directory")
	}
	c.Model = getenv("CHEKKY_MODEL")
	if c.Model == "" {
		c.Model = Model
	}
	if c.Model != Model {
		return Config{}, errors.New("CHEKKY_MODEL must select claude-haiku-5-5")
	}
	zone := getenv("CHEKKY_TIMEZONE")
	if zone == "" {
		zone = "Europe/Berlin"
	}
	if zone != "Europe/Berlin" {
		return Config{}, errors.New("CHEKKY_TIMEZONE must be Europe/Berlin")
	}
	var err error
	c.Location, err = time.LoadLocation(zone)
	if err != nil {
		return Config{}, errors.New("Europe/Berlin timezone unavailable")
	}
	return c, nil
}

// Allows must be checked before ingress work and before every outgoing action.
// A zero Config fails closed too.
func (c Config) Allows(chatID int64) bool {
	_, ok := c.AllowedGroups[chatID]
	return chatID < 0 && ok
}
