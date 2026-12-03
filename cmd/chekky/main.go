// chekky runs one allowlisted Telegram poller after local capture recovery.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/korjavin/chekky/internal/archive"
	"github.com/korjavin/chekky/internal/config"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/jobs"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func run(ctx context.Context, getenv func(string) string, out io.Writer) error {
	return runWithServices(ctx, getenv, out, productionServices)
}

type services struct {
	api         telegram.API
	extractor   jobs.Extractor
	archiver    jobs.Archiver
	sender      jobs.Sender
	botIdentity func(context.Context) (int64, error)
}

// Construct/validate clients before filesystem or network side effects. Secrets
// are read only from process env and never included in printable config/errors.
func productionServices(getenv func(string) string) (services, error) {
	token, err := config.TelegramToken(getenv)
	if err != nil {
		return services{}, err
	}
	extractor, err := haiku.New(haiku.Options{APIKey: getenv("CHEKKY_ANTHROPIC_API_KEY"), Timeout: 90 * time.Second})
	if err != nil {
		return services{}, errors.New("CHEKKY_ANTHROPIC_API_KEY or Haiku configuration invalid")
	}
	archiver, err := archive.NewR2(archive.Config{Endpoint: getenv("CHEKKY_R2_ENDPOINT"), Bucket: getenv("CHEKKY_R2_BUCKET"), Prefix: getenv("CHEKKY_R2_PREFIX"), AccessKeyID: getenv("CHEKKY_R2_ACCESS_KEY_ID"), SecretAccessKey: getenv("CHEKKY_R2_SECRET_ACCESS_KEY")})
	if err != nil {
		return services{}, errors.New("CHEKKY_R2 configuration invalid")
	}
	client := telegram.NewClient(token)
	return services{api: client, extractor: extractor, archiver: archiver, sender: telegram.NewSender(client), botIdentity: client.BotUserID}, nil
}

// settledAPI is called by the poller only after CapturePending has returned.
// This preserves its recovery sequence without modifying the ingress contract.
type settledAPI struct {
	telegram.API
	settled func(context.Context) error
}

func (a settledAPI) Updates(ctx context.Context, offset int64) ([]telegram.Update, error) {
	if err := a.settled(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, jobs.ErrRuntime
	}
	return a.API.Updates(ctx, offset)
}

func runWithServices(ctx context.Context, getenv func(string) string, out io.Writer, factory func(func(string) string) (services, error)) error {
	return runMode(ctx, getenv, out, factory, 0)
}

type synchronizedWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *synchronizedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

func runMode(ctx context.Context, getenv func(string) string, out io.Writer, factory func(func(string) string) (services, error), recoverID int64) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	clients, err := factory(getenv)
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
	if recoverID > 0 {
		job, err := db.Job(ctx, recoverID)
		if err != nil {
			return errors.New("operator job recovery rejected or unavailable")
		}
		source, err := db.Source(ctx, job.SourceID)
		if err != nil || !cfg.Allows(source.Key.ChatID) {
			return errors.New("operator job recovery outside current authorized scope")
		}
		if err := db.RecoverJob(ctx, recoverID, time.Now().UTC()); err != nil {
			return errors.New("operator job recovery rejected or unavailable")
		}
		_, err = fmt.Fprintf(out, "Operator recovery scheduled: job=%d.\n", recoverID)
		return err
	}
	if clients.botIdentity == nil {
		return telegram.ErrProtocol
	}
	botID, err := clients.botIdentity(ctx)
	if err != nil {
		return err
	}
	if botID <= 0 {
		return telegram.ErrProtocol
	}
	if _, err := fmt.Fprintln(out, "Local storage verified; starting allowlisted Telegram ingestion."); err != nil {
		return fmt.Errorf("write startup status failed")
	}
	sharedOut := &synchronizedWriter{out: out}
	runtime := &jobs.Runtime{Store: db, Blobs: blobs, DataDir: cfg.DataDir, Gate: cfg, Extractor: clients.extractor, Archiver: clients.archiver, Sender: clients.sender, Operator: sharedOut}
	runtime.Interpreter, _ = clients.extractor.(jobs.CorrectionInterpreter)
	if runtime.Interpreter == nil {
		return jobs.ErrRuntime
	}
	rearmed, err := runtime.RearmParked(ctx)
	if err != nil {
		return errors.New("startup re-arm of parked extraction jobs failed")
	}
	if _, err := fmt.Fprintf(sharedOut, "Startup re-arm: %d parked extraction job(s) scheduled.\n", rearmed); err != nil {
		return fmt.Errorf("write startup status failed")
	}
	// All workers wait for original and capture recovery to settle on startup.
	poller := &telegram.Poller{Ingress: &telegram.Ingress{Gate: cfg, Store: db, BotUserID: botID}, Blobs: blobs, API: clients.api, Operator: sharedOut}
	if err = poller.CapturePending(ctx); err == nil {
		err = runtime.CaptureSettled(ctx)
	}
	if err == nil {
		workerCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		captureError := make(chan error, 1)
		poller.API = settledAPI{API: clients.api, settled: func(ctx context.Context) error {
			e := runtime.CaptureSettled(ctx)
			if e != nil {
				captureError <- e
				cancel()
			}
			return e
		}}
		err = runtime.Run(workerCtx, poller.Run)
		select {
		case e := <-captureError:
			if ctx.Err() == nil && e != nil {
				err = jobs.ErrRuntime
			}
		default:
		}
	}
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return nil
	}
	return err
}

func main() {
	recoverID := flag.Int64("recover-job", 0, "explicitly reschedule one parked job, then exit (requires stopped poller)")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *recoverID < 0 {
		fmt.Fprintln(os.Stderr, "recover-job must be a positive job ID")
		os.Exit(1)
	}
	if err := runMode(ctx, os.Getenv, os.Stderr, productionServices, *recoverID); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
