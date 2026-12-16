package update

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-multierror"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/yangtfu/podsync/pkg/builder"
	"github.com/yangtfu/podsync/pkg/db"
	"github.com/yangtfu/podsync/pkg/feed"
	"github.com/yangtfu/podsync/pkg/fs"
	"github.com/yangtfu/podsync/pkg/model"
	"github.com/yangtfu/podsync/pkg/ytdl"
)

// FieldHighlight flags a log entry for the CLI to render as a whole-line highlight
// (see lineHighlightFormatter in cmd/podsync). The value selects the reason:
// update lines use the provider colour, success is green, warnings are yellow.
const (
	FieldHighlight   = "highlight"
	HighlightUpdate  = "update"
	HighlightSuccess = "success"
	HighlightWarning = "warning"
)

type downloadStats struct {
	downloaded int
	skipped    int
	failed     int
}

type Downloader interface {
	Download(ctx context.Context, feedConfig *feed.Config, episode *model.Episode) (io.ReadCloser, error)
	PlaylistMetadata(ctx context.Context, url string) (metadata ytdl.PlaylistMetadata, err error)
}

type TokenList []string

type Manager struct {
	pins       pinState
	monitor    monitor
	hostname   string
	downloader Downloader
	db         db.Storage
	fs         fs.Storage
	feeds      map[string]*feed.Config
	keys       map[model.Provider]feed.KeyProvider
	// buildOPML 每次 feed 更新都会检查同一个 podsync.opml，并发更新时串行化。
	opmlMu       sync.Mutex
	processing   chan struct{}
	rssDownloads chan struct{}
	backfill     chan struct{}
}

func NewUpdater(
	feeds map[string]*feed.Config,
	keys map[model.Provider]feed.KeyProvider,
	hostname string,
	downloader Downloader,
	db db.Storage,
	fs fs.Storage,
) (*Manager, error) {
	return &Manager{
		hostname:     hostname,
		processing:   make(chan struct{}, 2),
		rssDownloads: make(chan struct{}, 2),
		backfill:     make(chan struct{}, 1),
		downloader:   downloader,
		db:           db,
		fs:           fs,
		feeds:        feeds,
		keys:         keys,
	}, nil
}

func (u *Manager) Update(ctx context.Context, feedConfig *feed.Config) (result error) {
	defer func() {
		if ctx.Err() != nil {
			return
		}
		if result != nil {
			u.monitor.stage(feedConfig.ID, &model.Episode{Title: "抓取未完成，请稍后重试"}, "unavailable")
		} else {
			u.monitor.stage(feedConfig.ID, &model.Episode{Title: "已完成订阅检查"}, "checked")
		}
	}()
	provider, err := feedProvider(feedConfig)
	if err != nil {
		return errors.Wrap(err, "failed to resolve provider")
	}

	logger := log.WithFields(log.Fields{
		"feed_id":  feedConfig.ID,
		"provider": provider,
	})
	logger.Debugf("-> updating %s", feedConfig.URL)

	started := time.Now()

	if err := u.updateFeed(ctx, feedConfig, provider); err != nil {
		return errors.Wrap(err, "update failed")
	}

	// Make fresh upstream URLs available before a potentially long backfill.
	if provider == model.ProviderRSS {
		if err := u.buildXML(ctx, feedConfig); err != nil {
			return err
		}
	}
	// Fetch episodes for download
	episodesToDownload, err := u.fetchEpisodes(ctx, feedConfig)
	if err != nil {
		return errors.Wrap(err, "fetch episodes failed")
	}

	stats, err := u.downloadEpisodes(ctx, feedConfig, provider, episodesToDownload)
	if err != nil {
		return errors.Wrap(err, "download failed")
	}

	if err := u.cleanup(ctx, feedConfig); err != nil {
		log.WithError(err).Error("cleanup failed")
	}

	if err := u.buildXML(ctx, feedConfig); err != nil {
		return errors.Wrap(err, "xml build failed")
	}

	if err := u.buildOPML(ctx); err != nil {
		return errors.Wrap(err, "opml build failed")
	}

	elapsed := time.Since(started)
	logger.Debugf("successfully updated feed in %s", elapsed)

	// One compact status line per feed. Feeds without new episodes stay quiet so a
	// full refresh is not drowned in "nothing to do" messages.
	if stats.downloaded > 0 {
		logger.WithField(FieldHighlight, HighlightUpdate).
			Infof("✓ updated: downloaded %d episode(s) in %s", stats.downloaded, elapsed.Round(time.Second))
	}
	if stats.skipped > 0 {
		logger.WithField(FieldHighlight, HighlightWarning).
			Warnf("skipped %d members-only/charging episode(s)", stats.skipped)
	}
	if stats.failed > 0 {
		logger.WithField(FieldHighlight, HighlightWarning).
			Warnf("%d episode(s) failed, will retry next update", stats.failed)
	}
	return nil
}

func feedProvider(feedConfig *feed.Config) (model.Provider, error) {
	if feedConfig.Provider != "" {
		return feedConfig.Provider, nil
	}

	info, err := builder.ParseURL(feedConfig.URL)
	if err != nil {
		return "", errors.Wrapf(err, "failed to parse URL: %s", feedConfig.URL)
	}

	return info.Provider, nil
}

// updateFeed pulls API for new episodes and saves them to database
func (u *Manager) updateFeed(ctx context.Context, feedConfig *feed.Config, provider model.Provider) error {
	logger := log.WithField("feed_id", feedConfig.ID)

	info := model.Info{
		LinkType: model.TypeFeed,
		Provider: provider,
		ItemID:   feedConfig.URL,
	}
	if feedConfig.Provider == "" {
		parsed, err := builder.ParseURL(feedConfig.URL)
		if err != nil {
			return errors.Wrapf(err, "failed to parse URL: %s", feedConfig.URL)
		}
		info = parsed
	}

	key := ""
	if info.Provider != model.ProviderBilibili && info.Provider != model.ProviderRSS {
		keyProvider, ok := u.keys[info.Provider]
		if !ok {
			return errors.Errorf("key provider %q not loaded", info.Provider)
		}
		key = keyProvider.Get()
	}

	// Create an updater for this feed type
	feedBuilder, err := builder.New(ctx, info.Provider, key, u.downloader)
	if err != nil {
		return err
	}

	// Query API to get episodes
	logger.Debug("building feed")
	result, err := feedBuilder.Build(ctx, feedConfig)
	if err != nil {
		return err
	}

	logger.Debugf("received %d episode(s) for %q", len(result.Episodes), result.Title)

	episodeSet := make(map[string]struct{})
	if err := u.db.WalkEpisodes(ctx, feedConfig.ID, func(episode *model.Episode) error {
		if episode.Status != model.EpisodeDownloaded && episode.Status != model.EpisodeCleaned && !u.pins.snapshot()[taskID{feedConfig.ID, episode.ID}] {
			episodeSet[episode.ID] = struct{}{}
		}
		return nil
	}); err != nil {
		return err
	}

	if err := u.db.AddFeed(ctx, feedConfig.ID, result); err != nil {
		return err
	}

	for _, episode := range result.Episodes {
		delete(episodeSet, episode.ID)
	}

	// removing episodes that are no longer available in the feed and not downloaded or cleaned
	for id := range episodeSet {
		logger.Infof("removing episode %q", id)
		err := u.db.DeleteEpisode(feedConfig.ID, id)
		if err != nil {
			return err
		}
	}

	logger.Debug("successfully saved updates to storage")
	return nil
}

func (u *Manager) fetchEpisodes(ctx context.Context, feedConfig *feed.Config) ([]*model.Episode, error) {
	var (
		feedID       = feedConfig.ID
		downloadList []*model.Episode
		pageSize     = feedConfig.PageSize
	)

	log.WithFields(log.Fields{"feed_id": feedID, "page_size": pageSize}).Debug("fetching episodes for download")

	retry, _ := ctx.Value(retryMode{}).(bool)
	pins := u.pins.snapshot()
	// Build the list of files to download
	err := u.db.WalkEpisodes(ctx, feedID, func(episode *model.Episode) error {
		var (
			logger = log.WithFields(log.Fields{"feed_id": feedID, "episode_id": episode.ID})
		)
		if retry && episode.Status != model.EpisodeError {
			return nil
		}
		if episode.Status != model.EpisodeNew && episode.Status != model.EpisodeError &&
			(feedConfig.Provider != model.ProviderRSS || episode.Status != model.EpisodeAvailable) {
			// File already downloaded
			logger.Debugf("skipping due to already downloaded")
			return nil
		}

		if !pins.matches(feedConfig, episode) {
			return nil
		}

		if feedConfig.Provider != model.ProviderRSS && len(downloadList) >= pageSize {
			return nil
		}

		logger.Debugf("adding %s (%q) to queue", episode.ID, episode.Title)
		downloadList = append(downloadList, episode)
		return nil
	})

	if err != nil {
		return nil, errors.Wrapf(err, "failed to build update list")
	}

	// RSS can return the entire archive. Prioritize fresh episodes over retries
	// so broken links cannot block the rest of the backfill.
	if feedConfig.Provider == model.ProviderRSS {
		sort.SliceStable(downloadList, func(i, j int) bool {
			a, b := downloadList[i], downloadList[j]
			if pa, pb := pins[taskID{feedID, a.ID}], pins[taskID{feedID, b.ID}]; pa != pb {
				return pa
			}
			if (a.Status == model.EpisodeError) != (b.Status == model.EpisodeError) {
				return b.Status == model.EpisodeError
			}
			return a.PubDate.After(b.PubDate)
		})
		downloadList = downloadList[:min(len(downloadList), max(0, pageSize))]
	}
	return downloadList, nil
}

func (u *Manager) downloadEpisodes(
	ctx context.Context,
	feedConfig *feed.Config,
	provider model.Provider,
	downloadList []*model.Episode,
) (stats downloadStats, resultErr error) {
	feedID := feedConfig.ID

	if len(downloadList) == 0 {
		log.WithField("feed_id", feedID).Debug("no episodes to download")
		return stats, nil
	}

	// The highlighted "new episode(s)" line is the main signal that a feed changed.
	// The formatter picks the background from the provider field.
	log.WithFields(log.Fields{
		"feed_id":      feedID,
		"provider":     provider,
		FieldHighlight: HighlightUpdate,
	}).Infof("new episode(s): %d", len(downloadList))

	for _, ep := range downloadList {
		u.monitor.stage(feedID, ep, "queued")
	}
	defer func() {
		for _, ep := range downloadList {
			u.monitor.stage(feedID, ep, "")
		}
	}()
	// Pipeline one download ahead of the processing stage. One consumer per
	// feed preserves publication order. CPU work is bounded across feeds.
	local, _ := u.fs.(*fs.Local)
	jobs := make(chan mediaJob, 1)
	done := make(chan downloadStats, 1)
	go func() {
		var processed downloadStats
		for job := range jobs {
			if ctx.Err() != nil {
				continue
			}
			if err := u.publishMedia(ctx, feedConfig, local, job); err != nil {
				log.WithError(err).WithField("feed_id", feedID).Errorf("processing %s failed; will retry", job.name)
				u.monitor.stage(feedID, job.episode, "failed")
				if err := u.db.UpdateEpisode(feedID, job.episode.ID, func(ep *model.Episode) error { ep.Status = model.EpisodeError; return nil }); err != nil {
					log.WithError(err).Error("saving processing failure")
				}
				processed.failed++
				continue
			}
			u.monitor.stage(feedID, job.episode, "done")
			processed.downloaded++
			if provider == model.ProviderRSS {
				if err := u.buildXML(ctx, feedConfig); err != nil {
					log.WithError(err).Warn("intermediate RSS publish failed")
				}
			}
		}
		done <- processed
	}()
	defer func() {
		close(jobs)
		counts := <-done
		stats.downloaded += counts.downloaded
		stats.failed += counts.failed
	}()

	for idx, episode := range downloadList {
		var (
			logger      = log.WithFields(log.Fields{"feed_id": feedID, "provider": provider, "index": idx, "episode_id": episode.ID})
			episodeName = feed.EpisodeName(feedConfig, episode)
		)

		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		name := fmt.Sprintf("%s/%s", feedID, episodeName)
		job := mediaJob{episode: episode, name: name, staged: name}
		if local != nil && len(feedConfig.PostEpisodeDownload) > 0 {
			job.staged = fmt.Sprintf("%s/.pending-%s", feedID, episodeName)
		}
		// Only trust an atomic staged copy. A final file without a database
		// success record may be a partial write from an older version.
		if size, err := u.fs.Size(ctx, job.staged); err == nil && size > 0 && (job.staged != name || local == nil) {
			u.monitor.stage(feedID, episode, "waiting")
			jobs <- job
			continue
		} else if err != nil && !os.IsNotExist(err) {
			return stats, err
		}

		// Download episode to disk
		// We download the episode to a temp directory first to avoid downloading this file by clients
		// while still being processed by youtube-dl (e.g. a file is being downloaded from YT or encoding in progress)

		tempFile, err := u.downloadMedia(ctx, provider, feedConfig, episode)
		if err != nil {
			// YouTube might block host with HTTP Error 429: Too Many Requests
			// We still need to generate XML, so just stop sending download requests and
			// retry next time
			if errors.Is(err, errPaused) {
				u.monitor.stage(feedID, episode, "")
				continue
			}
			u.monitor.stage(feedID, episode, "")
			if err == ytdl.ErrTooManyRequests {
				logger.Warn("server responded with a 'Too Many Requests' error")
				break
			}

			// 进程正在退出（容器重启/收到 SIGTERM）时上下文被取消，yt-dlp 会被直接杀掉。
			// 这不是下载失败：保持 episode 原状态、不刷 ERROR，下次刷新会重新排队。
			if errors.Is(err, ytdl.ErrInterrupted) {
				logger.Info("download interrupted, will retry on the next update")
				break
			}

			// 充电/会员专属视频：重试也不会成功，标记成 skipped 后不再参与后续刷新。
			// 每个 episode 只记 debug，最后统一输出一行黄色汇总。
			if errors.Is(err, ytdl.ErrPremiumOnly) {
				logger.Debugf("episode %q needs a paid membership, skipping", episode.ID)
				if err := u.db.UpdateEpisode(feedID, episode.ID, func(episode *model.Episode) error {
					episode.Status = model.EpisodeSkipped
					return nil
				}); err != nil {
					return stats, err
				}
				stats.skipped++
				continue
			}

			u.monitor.stage(feedID, episode, "failed")
			stats.failed++
			if err := u.db.UpdateEpisode(feedID, episode.ID, func(episode *model.Episode) error {
				episode.Status = model.EpisodeError
				return nil
			}); err != nil {
				return stats, err
			}

			continue
		}

		size, err := u.fs.Create(ctx, job.staged, tempFile)
		tempFile.Close()
		if err != nil {
			return stats, err
		}
		if size <= 0 {
			return stats, errors.New("empty download")
		}
		u.monitor.stage(feedID, episode, "waiting")
		jobs <- job
	}
	return stats, nil
}

var errPaused = errors.New("backfill paused")

// Acquire the backfill slot first so a backlog never reserves both
// download slots. Recent releases can proceed while old episodes wait.
func (u *Manager) downloadMedia(ctx context.Context, provider model.Provider, cfg *feed.Config, episode *model.Episode) (io.ReadCloser, error) {
	if provider == model.ProviderRSS {
		if time.Since(episode.PubDate) > 48*time.Hour && !u.pins.snapshot()[taskID{cfg.ID, episode.ID}] {
			select {
			case u.backfill <- struct{}{}:
			case <-ctx.Done():
				return nil, ytdl.ErrInterrupted
			}
			defer func() { <-u.backfill }()
			if retry, _ := ctx.Value(retryMode{}).(bool); !retry && u.monitor.paused.Load() {
				return nil, errPaused
			}
		}
		select {
		case u.rssDownloads <- struct{}{}:
		case <-ctx.Done():
			return nil, ytdl.ErrInterrupted
		}
		defer func() { <-u.rssDownloads }()
	}
	log.WithFields(log.Fields{"feed_id": cfg.ID, "episode_id": episode.ID, "provider": provider}).Info("downloading")
	u.monitor.stage(cfg.ID, episode, "download")
	ctx = ytdl.WithProgress(ctx, func(n, total int64) { u.monitor.progress(cfg.ID, episode, n, total) })
	return u.downloader.Download(ctx, cfg, episode)
}

type mediaJob struct {
	episode      *model.Episode
	name, staged string
}

func (u *Manager) publishMedia(ctx context.Context, cfg *feed.Config, local *fs.Local, job mediaJob) error {
	if len(cfg.PostEpisodeDownload) > 0 {
		select {
		case u.processing <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		defer func() { <-u.processing }()
		u.monitor.stage(cfg.ID, job.episode, "normalize")
		env := []string{"EPISODE_FILE=" + job.staged, "FEED_NAME=" + cfg.ID, "EPISODE_TITLE=" + job.episode.Title}
		for _, hook := range cfg.PostEpisodeDownload {
			if err := hook.Invoke(env); err != nil {
				return err
			}
		}
	}
	size, err := u.fs.Size(ctx, job.staged)
	if err != nil {
		return err
	}
	if size <= 0 {
		return errors.New("empty processed media")
	}
	if job.staged != job.name {
		if err := local.Publish(job.staged, job.name); err != nil {
			return err
		}
	}
	if err := u.db.UpdateEpisode(cfg.ID, job.episode.ID, func(ep *model.Episode) error {
		ep.Size = size
		ep.Status = model.EpisodeDownloaded
		return nil
	}); err != nil {
		return err
	}
	log.WithFields(log.Fields{"feed_id": cfg.ID, "episode_id": job.episode.ID, FieldHighlight: HighlightSuccess}).Info("✓ downloaded")
	return nil
}

func (u *Manager) buildXML(ctx context.Context, feedConfig *feed.Config) error {
	logger := log.WithField("feed_id", feedConfig.ID)

	f, err := u.db.GetFeed(ctx, feedConfig.ID)
	if err != nil {
		return err
	}

	// Build iTunes XML feed with data received from builder
	logger.Debug("building iTunes podcast feed")
	podcast, err := feed.Build(ctx, f, feedConfig, u.hostname)
	if err != nil {
		return err
	}

	name := feedConfig.ID + ".xml"
	doc := podcast.String()
	if local, ok := u.fs.(*fs.Local); ok && unchangedDocument(local, name, doc, f.PubDate.IsZero()) {
		return nil
	}
	if _, err := u.fs.Create(ctx, name, strings.NewReader(doc)); err != nil {
		return errors.Wrap(err, "failed to upload new XML feed")
	}

	return nil
}

// OPML requires channel metadata only, never episode bodies.
type channelIndex map[string]*model.Feed

func (m channelIndex) GetFeed(_ context.Context, id string) (*model.Feed, error) {
	if f := m[id]; f != nil {
		return f, nil
	}
	return nil, model.ErrNotFound
}

func (u *Manager) buildOPML(ctx context.Context) error {
	u.opmlMu.Lock()
	defer u.opmlMu.Unlock()

	// Build OPML with data received from builder
	log.Debug("building podcast OPML")
	channels := channelIndex{}
	if err := u.db.WalkFeeds(ctx, func(f *model.Feed) error { channels[f.ID] = f; return nil }); err != nil {
		return err
	}
	opml, err := feed.BuildOPML(ctx, u.feeds, channels, u.hostname)
	if err != nil {
		return err
	}

	const name = "podsync.opml"
	if local, ok := u.fs.(*fs.Local); ok && unchangedDocument(local, name, opml, false) {
		return nil
	}
	if _, err := u.fs.Create(ctx, name, strings.NewReader(opml)); err != nil {
		return errors.Wrap(err, "failed to upload OPML")
	}

	return nil
}

func (u *Manager) RebuildOPML(ctx context.Context) error {
	return u.buildOPML(ctx)
}

func (u *Manager) cleanup(ctx context.Context, feedConfig *feed.Config) error {
	var (
		feedID = feedConfig.ID
		logger = log.WithField("feed_id", feedID)
		list   []*model.Episode
		result *multierror.Error
	)

	if feedConfig.Clean == nil {
		logger.Debug("no cleanup policy configured")
		return nil
	}

	count := feedConfig.Clean.KeepLast
	if count < 1 {
		logger.Info("nothing to clean")
		return nil
	}

	logger.WithField("count", count).Info("running cleaner")
	if err := u.db.WalkEpisodes(ctx, feedConfig.ID, func(episode *model.Episode) error {
		if episode.Status == model.EpisodeDownloaded {
			list = append(list, episode)
		}
		return nil
	}); err != nil {
		return err
	}

	if count > len(list) {
		return nil
	}

	sort.Slice(list, func(i, j int) bool {
		return list[i].PubDate.After(list[j].PubDate)
	})

	for _, episode := range list[count:] {
		if u.pins.snapshot()[taskID{feedID, episode.ID}] {
			continue
		}
		logger.WithField("episode_id", episode.ID).Infof("deleting %q", episode.Title)

		var (
			episodeName = feed.EpisodeName(feedConfig, episode)
			path        = fmt.Sprintf("%s/%s", feedConfig.ID, episodeName)
		)

		err := u.fs.Delete(ctx, path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				logger.WithError(err).Errorf("failed to delete episode file: %s", episode.ID)
				result = multierror.Append(result, errors.Wrapf(err, "failed to delete episode: %s", episode.ID))
				continue
			}

			logger.WithField("episode_id", episode.ID).Info("episode was not found - file does not exist")
		}

		if err := u.db.UpdateEpisode(feedID, episode.ID, func(episode *model.Episode) error {
			episode.Status = model.EpisodeCleaned
			episode.Title = ""
			episode.Description = ""
			return nil
		}); err != nil {
			result = multierror.Append(result, errors.Wrapf(err, "failed to set state for cleaned episode: %s", episode.ID))
			continue
		}
	}

	return result.ErrorOrNil()
}
