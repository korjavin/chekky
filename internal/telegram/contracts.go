// Package telegram reserves the transport boundary; no active bot exists.
package telegram

// Gate applies before persistence/download/provider work and again before each
// outgoing reply/reaction. Positive private-chat IDs must be denied too.
type Gate interface{ Allows(chatID int64) bool }
