// chekky currently initializes the foundation only. It performs no network I/O.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/korjavin/chekky/internal/config"
	"github.com/korjavin/chekky/internal/storage"
)

func run(ctx context.Context, getenv func(string) string, out io.Writer) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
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
	_, err = fmt.Fprintln(out, "Local storage verified; Telegram polling and extraction are not implemented yet.")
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
