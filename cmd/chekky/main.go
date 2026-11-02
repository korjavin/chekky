// chekky runs one allowlisted Telegram poller after local capture recovery.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/korjavin/chekky/internal/config"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func run(ctx context.Context, getenv func(string) string, out io.Writer) error {
	return runWithAPI(ctx, getenv, out, func(token string) telegram.API { return telegram.NewClient(token) })
}

func runWithAPI(ctx context.Context, getenv func(string) string, out io.Writer, newAPI func(string) telegram.API) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	token, err := config.TelegramToken(getenv)
	if err != nil {
		return err
	}
	lock, err := processLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	db, err := storage.Open(ctx, cfg.DataDir)
	if err != nil {
		// Do not emit filesystem paths, stored content or driver error values.
		return fmt.Errorf("initialize local storage failed")
	}
	defer db.Close()
	blobs, err := storage.NewBlobStore(cfg.DataDir, db)
	if err != nil {
		return fmt.Errorf("initialize original storage failed")
	}
	if _, err := blobs.Recover(ctx); err != nil {
		return fmt.Errorf("verify original storage failed; stored acknowledgments blocked")
	}
	if _, err := fmt.Fprintln(out, "Local storage verified; starting allowlisted Telegram ingestion."); err != nil {
		return fmt.Errorf("write startup status failed")
	}
	poller := &telegram.Poller{Ingress: &telegram.Ingress{Gate: cfg, Store: db}, Blobs: blobs, API: newAPI(token), Operator: out}
	err = poller.Run(ctx)
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return nil
	}
	return err
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
