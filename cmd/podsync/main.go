package main

import (
	"context"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/jessevdk/go-flags"
	"github.com/robfig/cron/v3"
	log "github.com/sirupsen/logrus"
	"github.com/yangtfu/podsync/pkg/feed"
	"github.com/yangtfu/podsync/pkg/model"
	"github.com/yangtfu/podsync/services/update"
	"github.com/yangtfu/podsync/services/web"
	"golang.org/x/sync/errgroup"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/yangtfu/podsync/pkg/db"
	"github.com/yangtfu/podsync/pkg/fs"
	"github.com/yangtfu/podsync/pkg/ytdl"
)

type Opts struct {
	ConfigPath string `long:"config" short:"c" default:"config.toml" env:"PODSYNC_CONFIG_PATH"`
	Headless   bool   `long:"headless"`
	Debug      bool   `long:"debug"`
	NoBanner   bool   `long:"no-banner"`
}

const banner = `
 _______  _______  ______   _______           _        _______ 
(  ____ )(  ___  )(  __  \ (  ____ \|\     /|( (    /|(  ____ \
| (    )|| (   ) || (  \  )| (    \/( \   / )|  \  ( || (    \/
| (____)|| |   | || |   ) || (_____  \ (_) / |   \ | || |      
|  _____)| |   | || |   | |(_____  )  \   /  | (\ \) || |      
| (      | |   | || |   ) |      ) |   ) (   | | \   || |      
| )      | (___) || (__/  )/\____) |   | |   | )  \  || (____/\
|/       (_______)(______/ \_______)   \_/   |/    )_)(_______/
`

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
	arch    = ""
)

type updateSpacer struct {
	rng *rand.Rand
}

func newUpdateSpacer() *updateSpacer {
	return &updateSpacer{
		rng: rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// 并发更新 feed 的 worker 数：默认 3，可用 PODSYNC_UPDATE_WORKERS 覆盖。
// 一个 worker 卡在 yt-dlp 下载或 B 站风控重试上时，其余 feed 仍能推进。
const defaultUpdateWorkers = 3

func updateWorkerCount() int {
	raw := os.Getenv("PODSYNC_UPDATE_WORKERS")
	if raw == "" {
		return defaultUpdateWorkers
	}

	count, err := strconv.Atoi(raw)
	if err != nil || count < 1 {
		log.Warnf("invalid PODSYNC_UPDATE_WORKERS=%q, falling back to %d workers", raw, defaultUpdateWorkers)
		return defaultUpdateWorkers
	}

	return count
}

func sortedFeeds(feeds map[string]*feed.Config) []*feed.Config {
	ids := make([]string, 0, len(feeds))
	for id := range feeds {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	list := make([]*feed.Config, 0, len(feeds))
	for _, id := range ids {
		list = append(list, feeds[id])
	}

	return list
}

func (s *updateSpacer) Wait(ctx context.Context, feedConfig *feed.Config) error {
	if feedConfig.UpdateDelay <= 0 {
		return nil
	}
	delay := time.Duration(s.rng.Int63n(int64(feedConfig.UpdateDelay)))

	log.WithFields(log.Fields{
		"feed_id": feedConfig.ID,
		"delay":   delay,
	}).Debug("waiting before next feed update")

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func main() {
	log.SetFormatter(&lineHighlightFormatter{
		inner: &log.TextFormatter{
			TimestampFormat: time.RFC3339,
			FullTimestamp:   true,
			// DisableQuote keeps logrus from quoting values, so multi-line messages
			// and the highlight escapes stay readable.
			DisableQuote: true,
		},
	})

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Parse args
	opts := Opts{}
	_, err := flags.Parse(&opts)
	if err != nil {
		log.WithError(err).Fatal("failed to parse command line arguments")
	}

	if opts.Debug {
		log.SetLevel(log.DebugLevel)
	}

	if !opts.NoBanner {
		log.Info(banner)
	}

	log.WithFields(log.Fields{
		"version": version,
		"commit":  commit,
		"date":    date,
		"arch":    arch,
	}).Info("running podsync")

	// Load TOML file
	log.Debugf("loading configuration %q", opts.ConfigPath)
	cfg, err := LoadConfig(opts.ConfigPath)
	// Downloaders and post-processing hooks do not need API credentials.
	_ = os.Unsetenv("PODSYNC_YOUTUBE_API_KEY")
	if err != nil {
		log.WithError(err).Fatal("failed to load configuration file")
	}

	// PODSYNC_FORCE_UPDATE=1 makes the initial run_on_start burst update every feed
	// right away instead of trickling one by one. Later cron updates keep their jitter.
	var forceUpdate bool
	if parsed, err := strconv.ParseBool(os.Getenv("PODSYNC_FORCE_UPDATE")); err == nil {
		forceUpdate = parsed
	}
	if forceUpdate {
		log.Info("PODSYNC_FORCE_UPDATE is set, refreshing all feeds without delay")
	}

	if cfg.Log.Filename != "" {
		log.Infof("Using log file: %s", cfg.Log.Filename)

		log.SetOutput(&lumberjack.Logger{
			Filename:   cfg.Log.Filename,
			MaxSize:    cfg.Log.MaxSize,
			MaxBackups: cfg.Log.MaxBackups,
			MaxAge:     cfg.Log.MaxAge,
			Compress:   cfg.Log.Compress,
		})

		// Optionally enable debug mode from config.toml
		if cfg.Log.Debug {
			log.SetLevel(log.DebugLevel)
		}
	}

	downloader, err := ytdl.New(ctx, cfg.Downloader)
	if err != nil {
		log.WithError(err).Fatal("youtube-dl error")
	}

	database, err := db.NewBadger(&cfg.Database)
	if err != nil {
		log.WithError(err).Fatal("failed to open database")
	}
	defer func() {
		if err := database.Close(); err != nil {
			log.WithError(err).Error("failed to close database")
		}
	}()

	var storage fs.Storage
	switch cfg.Storage.Type {
	case "local":
		storage, err = fs.NewLocal(cfg.Storage.Local.DataDir, cfg.Server.WebUIEnabled)
	case "s3":
		storage, err = fs.NewS3(cfg.Storage.S3) // serving files from S3 is not supported, so no WebUI either
	default:
		log.Fatalf("unknown storage type: %s", cfg.Storage.Type)
	}
	if err != nil {
		log.WithError(err).Fatal("failed to open storage")
	}

	// Run updater thread
	log.Debug("creating key providers")
	keys := map[model.Provider]feed.KeyProvider{}
	for name, list := range cfg.Tokens {
		provider, err := feed.NewKeyProvider(list)
		if err != nil {
			log.WithError(err).Fatalf("failed to create key provider for %q", name)
		}
		keys[name] = provider
	}

	log.Debug("creating update manager")
	if err := applyFeedEnabledOverrides(ctx, database, cfg.Feeds); err != nil {
		log.WithError(err).Fatal("failed to load feed runtime state")
	}

	manager, err := update.NewUpdater(cfg.Feeds, keys, cfg.Server.Hostname, downloader, database, storage)
	if err != nil {
		log.WithError(err).Fatal("failed to create updater")
	}

	// In Headless mode, do one round of feed updates and quit
	if opts.Headless {
		spacer := newUpdateSpacer()
		for _, _feed := range sortedFeeds(cfg.Feeds) {
			if !_feed.IsEnabled() {
				log.WithField("feed_id", _feed.ID).Info("skipping disabled feed")
				continue
			}

			if err := spacer.Wait(ctx, _feed); err != nil {
				log.WithError(err).Errorf("failed to wait before updating feed: %s", _feed.URL)
				continue
			}
			if err := manager.Update(ctx, _feed); err != nil {
				log.WithError(err).WithField("feed_id", _feed.ID).Errorf("failed to update feed: %s", _feed.URL)
			}
		}
		return
	}

	// Queue of feeds to update
	updates := make(chan *feed.Config, len(cfg.Feeds)+16)

	group, ctx := errgroup.WithContext(ctx)
	defer func() {
		if err := group.Wait(); err != nil && (err != context.Canceled && err != http.ErrServerClosed) {
			log.WithError(err).Error("wait error")
		}
		log.Info("gracefully stopped")
	}()

	// Create Cron
	c := cron.New(cron.WithChain(cron.SkipIfStillRunning(cron.DiscardLogger)))
	feedRuntime := newFeedRuntime(database, cfg.Feeds, c, updates, manager.RebuildOPML)

	// At most one pending/running task per feed. Jitter consumes no worker
	// slot. Independent limits keep long RSS downloads off platform workers.
	type request struct {
		cfg   *feed.Config
		retry bool
	}
	manual := make(chan request, len(cfg.Feeds))
	var busy sync.Map
	queue := func(id string, retry bool) bool {
		if _, exists := busy.LoadOrStore(id, true); exists {
			return false
		}
		select {
		case manual <- request{cfg.Feeds[id], retry}:
			return true
		default:
			busy.Delete(id)
			return false
		}
	}
	workers := make(chan struct{}, updateWorkerCount())
	rss := make(chan struct{}, 6)
	bili := make(chan struct{}, 1)
	group.Go(func() error {
		var running sync.WaitGroup
		defer running.Wait()
		for {
			var job request
			select {
			case <-ctx.Done():
				return ctx.Err()
			case job = <-manual:
			case cfg := <-updates:
				running.Add(1)
				go func() {
					defer running.Done()
					if err := newUpdateSpacer().Wait(ctx, cfg); err == nil {
						queue(cfg.ID, false)
					}
				}()
				continue
			}
			running.Add(1)
			go func(job request) {
				defer running.Done()
				cfg := job.cfg
				defer busy.Delete(cfg.ID)
				slots := workers
				if cfg.Provider == model.ProviderRSS {
					slots = rss
				}
				if isBilibiliFeedURL(cfg.URL) {
					select {
					case bili <- struct{}{}:
					case <-ctx.Done():
						return
					}
					defer func() { <-bili }()
				}
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-slots }()
				if !feedRuntime.IsEnabled(cfg.ID) || ctx.Err() != nil {
					return
				}
				run := manager.Update
				if job.retry {
					run = manager.Retry
				}
				if err := run(ctx, cfg); err != nil && ctx.Err() == nil {
					log.WithError(err).WithField("feed_id", cfg.ID).Error("feed update failed")
				}
			}(job)
		}
	})

	if dir := os.Getenv("PODSYNC_PIN_DIR"); dir != "" {
		group.Go(func() error {
			manager.WatchPins(ctx, dir, func(id string) bool { return feedRuntime.IsEnabled(id) && queue(id, false) })
			return nil
		})
	}
	// Run cron scheduler
	group.Go(func() error {
		if err := feedRuntime.RegisterEnabledFeeds(cfg.Server.RunOnStart, forceUpdate); err != nil {
			log.WithError(err).Fatal("can't create cron task")
		}

		c.Start()

		for {
			<-ctx.Done()

			log.Info("shutting down cron")
			c.Stop()

			return ctx.Err()
		}
	})

	if cfg.Storage.Type == "s3" {
		return // S3 content is hosted externally
	}

	// Run web server
	srv := web.New(cfg.Server, storage, database, web.Options{
		ConfigPath:     opts.ConfigPath,
		Feeds:          cfg.Feeds,
		SetFeedEnabled: feedRuntime.SetEnabled,
		Controls: &web.Controls{Manager: manager, DataDir: cfg.Storage.Local.DataDir, Enabled: feedRuntime.IsEnabled, Next: feedRuntime.NextUpdate, Queue: queue,
			Busy: func(id string) bool { _, ok := busy.Load(id); return ok }},
	})

	group.Go(func() error {
		log.Infof("running listener at %s", srv.Addr)
		if cfg.Server.TLS {
			return srv.ListenAndServeTLS(cfg.Server.CertificatePath, cfg.Server.KeyFilePath)
		}
		return srv.ListenAndServe()
	})

	group.Go(func() error {
		// Shutdown web server
		defer func() {
			ctxShutDown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer func() {
				cancel()
			}()
			log.Info("shutting down web server")
			if err := srv.Shutdown(ctxShutDown); err != nil {
				log.WithError(err).Error("server shutdown failed")
			}
		}()

		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-stop:
				cancel()
				return nil
			}
		}
	})
}
